package sip

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/livekit/roomrpc/siprpc"
	"github.com/livekit/protocol/logger"
	"github.com/livekit/sipgo/sip"
	"github.com/stretchr/testify/require"
)

// infoTestDirections maps a call direction to a setup that establishes a call
// and returns the fake peer's dialog and the service-side CallInterface.
func infoTestDirections() map[string]func(t *testing.T, st *serviceTest) (*sipUADialogTest, CallInterface) {
	return map[string]func(t *testing.T, st *serviceTest) (*sipUADialogTest, CallInterface){
		"inbound": func(t *testing.T, st *serviceTest) (*sipUADialogTest, CallInterface) {
			call, ic := st.CreateInboundCall(t)
			return call, ic
		},
		"outbound": func(t *testing.T, st *serviceTest) (*sipUADialogTest, CallInterface) {
			call, oc, _ := st.CreateOutboundCall(t)
			return call, oc
		},
	}
}

type infoRPCResult struct {
	resp *siprpc.SendInfoV1Response
	err  error
}

// startSendInfo invokes the lk.sip.SendInfo handler in a goroutine, since it
// blocks until the peer answers the INFO transaction.
func startSendInfo(t *testing.T, lkCall CallInterface, r *siprpc.SendInfoV1Request) <-chan infoRPCResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	t.Cleanup(cancel)
	done := make(chan infoRPCResult, 1)
	go func() {
		resp, err := rpcSendInfo(ctx, lkCall, r)
		done <- infoRPCResult{resp: resp, err: err}
	}()
	return done
}

// waitInfoRequest waits for the INFO the service sends to the fake peer and
// answers it with status. It asserts the request carries the dialog's To tag,
// an INFO CSeq, the content type, body and extra headers of the RPC request.
func waitInfoRequest(t *testing.T, infoChan <-chan *sipUARequest, call *sipUADialogTest, r *siprpc.SendInfoV1Request, status int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	select {
	case <-ctx.Done():
		require.Fail(t, "timeout waiting for the INFO request")
	case msg := <-infoChan:
		require.NotNil(t, msg)
		require.Equal(t, sip.INFO, msg.req.Method)
		require.Equal(t, call.localTag, msg.req.To().Params.GetOr("tag", ""))
		cseq := msg.req.CSeq()
		require.NotNil(t, cseq)
		require.Equal(t, sip.INFO, cseq.MethodName)
		ct := msg.req.ContentType()
		require.NotNil(t, ct, "INFO should carry a Content-Type")
		require.Equal(t, r.ContentType, string(*ct))
		require.Equal(t, r.Body, msg.req.Body())
		for name, value := range r.Headers {
			hdrs := msg.req.GetHeaders(name)
			require.NotEmpty(t, hdrs, "INFO should carry the %s header", name)
			found := false
			for _, h := range hdrs {
				if h.Value() == value {
					found = true
					break
				}
			}
			require.True(t, found, "INFO header %s should be %q, got %v", name, value, hdrs)
		}
		var body []byte
		if status == 200 {
			body = []byte("pong")
		}
		require.NoError(t, msg.tx.Respond(sip.NewResponseFromRequest(msg.req, status, sipStatus(status), body)))
	}
}

func TestSendInfo(t *testing.T) {
	st := NewServiceTest(t, nil)

	for direction, setup := range infoTestDirections() {
		t.Run(direction, func(t *testing.T) {
			t.Parallel()

			t.Run("accepted", func(t *testing.T) {
				call, lkCall := setup(t, st)
				infoChan := call.RegisterRequestChannel(string(sip.INFO))
				t.Cleanup(func() { call.UnregisterRequestChannel(string(sip.INFO)) })

				r := &siprpc.SendInfoV1Request{
					ContentType: "application/json",
					Body:        []byte(`{"event":"ping"}`),
					Headers:     map[string]string{"X-Test": "1"},
				}
				done := startSendInfo(t, lkCall, r)
				waitInfoRequest(t, infoChan, call, r, 200)

				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				select {
				case <-ctx.Done():
					require.Fail(t, "timeout waiting for the lk.sip.SendInfo result")
				case res := <-done:
					require.NoError(t, res.err)
					require.Equal(t, livekit.SIPStatusCode(sip.StatusOK), res.resp.StatusCode)
					require.Equal(t, "OK", res.resp.Reason)
					require.Equal(t, []byte("pong"), res.resp.Body)
				}
			})

			t.Run("rejected by peer", func(t *testing.T) {
				call, lkCall := setup(t, st)
				infoChan := call.RegisterRequestChannel(string(sip.INFO))
				t.Cleanup(func() { call.UnregisterRequestChannel(string(sip.INFO)) })

				r := &siprpc.SendInfoV1Request{ContentType: "application/dtmf-relay"}
				done := startSendInfo(t, lkCall, r)
				waitInfoRequest(t, infoChan, call, r, int(sip.StatusNotFound))

				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				select {
				case <-ctx.Done():
					require.Fail(t, "timeout waiting for the lk.sip.SendInfo result")
				case res := <-done:
					// A non-2xx is the peer's answer, reported in the response.
					require.NoError(t, res.err)
					require.Equal(t, livekit.SIPStatusCode(sip.StatusNotFound), res.resp.StatusCode)
					require.Empty(t, res.resp.Body)
				}
			})
		})
	}
}

// sendPeerInfo sends an INFO from the fake peer on the established dialog and
// returns the service's response.
func sendPeerInfo(t *testing.T, call *sipUADialogTest, contentType string, body []byte, headers map[string]string) *sip.Response {
	t.Helper()
	req := call.NewRequest(sip.INFO)
	if contentType != "" {
		req.AppendHeader(sip.NewHeader("Content-Type", contentType))
	}
	for name, value := range headers {
		req.AppendHeader(sip.NewHeader(name, value))
	}
	req.SetBody(body)
	return call.TransactionRequest(t, req)
}

func TestInboundInfo(t *testing.T) {
	st := NewServiceTest(t, nil)

	for direction, setup := range infoTestDirections() {
		t.Run(direction, func(t *testing.T) {
			t.Parallel()

			t.Run("forwarded to room", func(t *testing.T) {
				call, _ := setup(t, st)
				room, _ := lookupCall(t, st, call)
				tr, ok := room.(*testRoom)
				require.True(t, ok, "the test harness should provide a *testRoom")

				body := []byte("Signal=5\r\nDuration=160")
				resp := sendPeerInfo(t, call, "application/dtmf-relay", body, map[string]string{"X-Custom": "abc"})
				require.Equal(t, sip.StatusCode(200), resp.StatusCode, "INFO should be answered 200 OK")

				require.Eventually(t, func() bool {
					for _, p := range tr.sentDataPackets() {
						info, ok := p.(*livekit.SipInfo)
						if !ok {
							continue
						}
						if info.ContentType != "application/dtmf-relay" || string(info.Body) != string(body) {
							continue
						}
						require.Equal(t, "abc", info.Headers["X-Custom"], "custom headers should pass through")
						for _, name := range []string{"Via", "To", "From", "Call-ID", "CSeq", "Content-Type", "Content-Length"} {
							require.NotContains(t, info.Headers, name, "dialog and content headers should not be forwarded")
						}
						return true
					}
					return false
				}, 5*time.Second, 10*time.Millisecond, "the room should receive a SipInfo packet")
			})

			t.Run("unknown dialog", func(t *testing.T) {
				call, _ := setup(t, st)

				req := call.NewRequest(sip.INFO)
				req.AppendHeader(sip.NewHeader("Content-Type", "application/json"))
				// Point the request at a dialog the service does not have.
				req.To().Params.Add("tag", fmt.Sprintf("bogus-%s", call.localTag))
				req.SetBody([]byte(`{"event":"ping"}`))
				resp := call.TransactionRequest(t, req)
				require.Equal(t, sip.StatusCallTransactionDoesNotExists, resp.StatusCode, "INFO outside a dialog should get 481")
			})
		})
	}
}

// captureInfoTx captures the response handleInboundInfo sends.
type captureInfoTx struct {
	resp *sip.Response
}

var _ sip.ServerTransaction = (*captureInfoTx)(nil)

func (t *captureInfoTx) Terminate()                   {}
func (t *captureInfoTx) Done() <-chan struct{}        { return nil }
func (t *captureInfoTx) Err() error                   { return nil }
func (t *captureInfoTx) Acks() <-chan *sip.Request    { return nil }
func (t *captureInfoTx) Cancels() <-chan *sip.Request { return nil }
func (t *captureInfoTx) Respond(res *sip.Response) error {
	t.resp = res
	return nil
}

func newTestInfoRequest(contentType string, body []byte) *sip.Request {
	req := sip.NewRequest(sip.INFO, sip.Uri{User: "alice", Host: "127.0.0.1"})
	if contentType != "" {
		ct := sip.ContentTypeHeader(contentType)
		req.AppendHeader(&ct)
	}
	req.SetBody(body)
	return req
}

// An oversized body is rejected with 413 without going through a transport:
// a 64 KiB UDP datagram cannot carry it, which is itself a reason to keep the
// cap.
func TestHandleInboundInfoBodyTooLarge(t *testing.T) {
	t.Parallel()
	tx := &captureInfoTx{}
	req := newTestInfoRequest("application/octet-stream", make([]byte, maxInfoBodySize+1))
	handleInboundInfo(logger.GetLogger(), nil, req, tx)
	require.NotNil(t, tx.resp)
	require.Equal(t, sip.StatusRequestEntityTooLarge, tx.resp.StatusCode)
}

// INFO that arrives before the participant exists (no room yet) is still
// answered 200; there is just nowhere to forward it.
func TestHandleInboundInfoWithoutRoom(t *testing.T) {
	t.Parallel()
	tx := &captureInfoTx{}
	req := newTestInfoRequest("application/json", []byte(`{"a":1}`))
	handleInboundInfo(logger.GetLogger(), nil, req, tx)
	require.NotNil(t, tx.resp)
	require.Equal(t, sip.StatusOK, tx.resp.StatusCode)
}
