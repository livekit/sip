package sip

import (
	"context"
	"errors"
	"testing"

	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/livekit/roomrpc/siprpc"
	"github.com/livekit/sipgo/sip"
	"github.com/stretchr/testify/require"
)

// recordingCall is a CallInterface fake that records SendInfo options and
// returns the prepared result.
type recordingCall struct {
	infoOpts []SendInfoOptions
	infoResp *sip.Response
	infoErr  error
}

var _ CallInterface = (*recordingCall)(nil)

func (c *recordingCall) EndCall(ctx context.Context, headers map[string]string) error {
	return nil
}

func (c *recordingCall) SendInfo(ctx context.Context, opts SendInfoOptions) (*sip.Response, error) {
	c.infoOpts = append(c.infoOpts, opts)
	return c.infoResp, c.infoErr
}

func infoResponse(code sip.StatusCode, reason string, body []byte) *sip.Response {
	resp := sip.NewResponse(int(code), reason)
	resp.SetBody(body)
	return resp
}

func TestRpcSendInfoValidation(t *testing.T) {
	t.Parallel()

	okResp := infoResponse(sip.StatusOK, "OK", []byte("pong"))

	for _, tc := range []struct {
		name     string
		req      *siprpc.SendInfoV1Request
		resp     *sip.Response
		err      error
		wantErr  string // substring of the error; empty expects success
		wantSent bool   // SendInfo is expected to be called despite wantErr
	}{
		{
			name:    "content type required",
			req:     &siprpc.SendInfoV1Request{Body: []byte("x")},
			wantErr: "content_type is required",
		},
		{
			name:    "content type control characters",
			req:     &siprpc.SendInfoV1Request{ContentType: "application/json\r\nX-Injected: 1"},
			wantErr: "control characters",
		},
		{
			name: "body too large",
			req: &siprpc.SendInfoV1Request{
				ContentType: "application/octet-stream",
				Body:        make([]byte, maxInfoBodySize+1),
			},
			wantErr: "must not exceed",
		},
		{
			name: "reserved header",
			req: &siprpc.SendInfoV1Request{
				ContentType: "application/json",
				Headers:     map[string]string{"CSeq": "99 INVITE"},
			},
			wantErr: "managed by the service",
		},
		{
			name: "reserved header case-insensitive",
			req: &siprpc.SendInfoV1Request{
				ContentType: "application/json",
				Headers:     map[string]string{"Content-Length": "0"},
			},
			wantErr: "managed by the service",
		},
		{
			name:     "call error propagates",
			req:      &siprpc.SendInfoV1Request{ContentType: "application/json"},
			err:      errors.New("boom"),
			wantErr:  "boom",
			wantSent: true,
		},
		{
			name: "accepted",
			req: &siprpc.SendInfoV1Request{
				ContentType: "application/json",
				Body:        []byte(`{"event":"ping"}`),
				Headers:     map[string]string{"X-Test": "1"},
			},
			resp: okResp,
		},
		{
			name: "non-2xx is a response, not an error",
			req:  &siprpc.SendInfoV1Request{ContentType: "application/dtmf-relay"},
			resp: infoResponse(sip.StatusBusyHere, "Busy Here", nil),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			call := &recordingCall{infoResp: tc.resp, infoErr: tc.err}
			resp, err := rpcSendInfo(t.Context(), call, tc.req)
			if tc.wantErr != "" {
				require.Error(t, err)
				require.Contains(t, err.Error(), tc.wantErr)
				if !tc.wantSent {
					require.Empty(t, call.infoOpts, "SendInfo must not be called for an invalid request")
				}
				return
			}
			require.NoError(t, err)
			require.Len(t, call.infoOpts, 1)
			opts := call.infoOpts[0]
			require.Equal(t, tc.req.ContentType, opts.ContentType)
			require.Equal(t, tc.req.Body, opts.Body)
			require.Equal(t, tc.req.Headers, opts.Headers)
			require.Equal(t, tc.resp.StatusCode, sip.StatusCode(resp.StatusCode))
			require.Equal(t, tc.resp.Reason, resp.Reason)
			require.Equal(t, tc.resp.Body(), resp.Body)
		})
	}
}

func TestRpcSendInfoTruncatesLargeResponseBody(t *testing.T) {
	t.Parallel()
	call := &recordingCall{infoResp: infoResponse(sip.StatusOK, "OK", make([]byte, maxInfoBodySize+100))}
	resp, err := rpcSendInfo(t.Context(), call, &siprpc.SendInfoV1Request{ContentType: "application/json"})
	require.NoError(t, err)
	// The room RPC's JSON encoding caps payloads at 15 KiB, so the body is
	// truncated to the RPC cap — well below the SIP-level cap — which keeps
	// the peer's status and reason deliverable to the agent.
	require.Len(t, resp.Body, maxInfoRPCBodySize)
	require.Equal(t, livekit.SIPStatusCode(sip.StatusOK), resp.StatusCode, "the peer status must survive truncation")
	require.Equal(t, "OK", resp.Reason)
}

func TestMaxInfoBodySize(t *testing.T) {
	t.Parallel()
	// The cap documented in the proto and livekit/sip#740 is 64 KiB.
	require.Equal(t, 64<<10, maxInfoBodySize)
}
