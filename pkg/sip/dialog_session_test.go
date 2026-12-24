// Copyright 2026 LiveKit, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// 	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package sip

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
	"github.com/livekit/sipgo/sip"
)

const dialogTestTimeout = 2 * time.Second

func testDialog() *Dialog {
	return &Dialog{
		Version:       7,
		State:         DialogConfirmed,
		Direction:     livekit.SIPCallDirection_SCD_OUTBOUND,
		CallID:        "call-1",
		LocalTag:      "local-tag",
		RemoteTag:     "remote-tag",
		LocalURI:      "sip:+15550111@sip.example.com",
		RemoteURI:     "sip:+15550100@carrier.example.com",
		RemoteTarget:  "sip:callee@203.0.113.9:5070",
		RouteSet:      []string{"sip:10.0.0.1:5060;lr", "sip:far-proxy.example.com;lr"},
		NextLocalCSeq: 3,
		RemoteCSeq:    10,
		LocalSDP:      []byte("local-sdp"),
		RemoteSDP:     []byte("remote-sdp"),
	}
}

func newTestDialogSession(t *testing.T, d *Dialog, opts DialogSessionOptions) (*testSIPHarness, *DialogSession) {
	t.Helper()
	h := NewTestSIP(t, TestSIPConfig{})
	s, err := NewDialogSession(h.Client, d, opts)
	require.NoError(t, err)
	return h, s
}

// sessionRequest makes the session send a BYE and returns the request.
func sessionRequest(t *testing.T, h *testSIPHarness, s *DialogSession) *sip.Request {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = s.Bye(ctx, nil)
	}()
	// Bye writes to the test log, so it must return before the test ends.
	t.Cleanup(func() {
		cancel()
		<-done
	})
	return h.WaitTransaction(t, dialogTestTimeout, "local-tag", "").req
}

// remoteRequest builds a request of the remote side within the test dialog.
func remoteRequest(method sip.RequestMethod, cseq uint32) *sip.Request {
	req := sip.NewRequest(method, sip.Uri{User: "+15550111", Host: "192.0.2.1", Port: 5060})
	from := &sip.FromHeader{Address: sip.Uri{User: "+15550100", Host: "carrier.example.com"}, Params: sip.NewParams()}
	from.Params.Add("tag", "remote-tag")
	to := &sip.ToHeader{Address: sip.Uri{User: "+15550111", Host: "sip.example.com"}, Params: sip.NewParams()}
	to.Params.Add("tag", "local-tag")
	callID := sip.CallIDHeader("call-1")
	via := &sip.ViaHeader{ProtocolName: "SIP", ProtocolVersion: "2.0", Transport: "UDP", Host: "203.0.113.9", Port: 5070, Params: sip.NewParams()}
	via.Params.Add("branch", sip.GenerateBranchN(16))
	req.AppendHeader(via)
	req.AppendHeader(from)
	req.AppendHeader(to)
	req.AppendHeader(&callID)
	req.AppendHeader(&sip.CSeqHeader{SeqNo: cseq, MethodName: method})
	req.SetSource(testSIPSource)
	req.SetDestination(testSIPSource)
	return req
}

func newTestServerTx(h *testSIPHarness, req *sip.Request) *testSIPServerTransaction {
	return &testSIPServerTransaction{
		log:       h.log,
		req:       req,
		responses: make(chan *sip.Response, testSIPTxBuffer),
		acks:      make(chan *sip.Request, testSIPTxBuffer),
		cancels:   make(chan *sip.Request, testSIPTxBuffer),
		done:      make(chan struct{}),
		err:       make(chan error, 1),
	}
}

func TestNewDialogSessionValidates(t *testing.T) {
	h := NewTestSIP(t, TestSIPConfig{})
	opts := DialogSessionOptions{}
	for name, change := range map[string]func(d *Dialog){
		"no state":       func(d *Dialog) { d.State = "" },
		"no call id":     func(d *Dialog) { d.CallID = "" },
		"no remote tag":  func(d *Dialog) { d.RemoteTag = "" },
		"bad target":     func(d *Dialog) { d.RemoteTarget = "" },
		"tel target":     func(d *Dialog) { d.RemoteTarget = "tel:+15550100" },
		"bad local uri":  func(d *Dialog) { d.LocalURI = "not a uri" },
		"bad remote uri": func(d *Dialog) { d.RemoteURI = "" },
		"no local host":  func(d *Dialog) { d.LocalURI = "sip:alice@" },
		"no remote host": func(d *Dialog) { d.RemoteURI = "sips:alice@" },
		"bad route":      func(d *Dialog) { d.RouteSet = []string{""} },
	} {
		t.Run(name, func(t *testing.T) {
			d := testDialog()
			change(d)
			_, err := NewDialogSession(h.Client, d, opts)
			require.Error(t, err)
		})
	}
	_, err := NewDialogSession(nil, testDialog(), opts)
	require.Error(t, err)
	_, err = NewDialogSession(h.Client, nil, opts)
	require.Error(t, err)
	_, err = NewDialogSession(h.Client, testDialog(), opts)
	require.NoError(t, err)
}

// A BYE is built from the dialog and ends the session.
func TestDialogSessionBye(t *testing.T) {
	h, s := newTestDialogSession(t, testDialog(), DialogSessionOptions{})
	done := make(chan error, 1)
	go func() { done <- s.Bye(context.Background(), map[string]string{"X-Test": "1"}) }()

	tr := h.WaitTransaction(t, dialogTestTimeout, "local-tag", "")
	req := tr.req
	require.Equal(t, sip.BYE, req.Method)
	require.Equal(t, "sip:callee@203.0.113.9:5070", req.Recipient.String())
	routes := req.GetHeaders("Route")
	require.Len(t, routes, 2)
	require.Equal(t, "<sip:10.0.0.1:5060;lr>", routes[0].Value())
	require.Equal(t, "<sip:far-proxy.example.com;lr>", routes[1].Value())
	require.Equal(t, "10.0.0.1:5060", req.Destination(), "the request goes to the first route")
	require.Equal(t, "call-1", req.CallID().Value())
	require.Equal(t, "sip:+15550111@sip.example.com", req.From().Address.String())
	require.Equal(t, "local-tag", req.From().Params.GetOr("tag", ""))
	require.Equal(t, "sip:+15550100@carrier.example.com", req.To().Address.String())
	require.Equal(t, "remote-tag", req.To().Params.GetOr("tag", ""))
	require.Equal(t, uint32(3), req.CSeq().SeqNo)
	require.Equal(t, "1", req.GetHeader("X-Test").Value())
	require.Nil(t, req.Contact())
	require.NoError(t, tr.transaction.SendResponse(sip.NewResponseFromRequest(req, sip.StatusOK, "OK", nil)))

	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(dialogTestTimeout):
		t.Fatal("Bye did not return")
	}
	<-s.Ended()
	_, sent := s.RemoteBye()
	require.False(t, sent)
	require.ErrorIs(t, s.Bye(context.Background(), nil), ErrDialogEnded)
}

// A tel: URI in From or To names a party and needs no host. The request
// goes to the remote target.
func TestDialogSessionTelIdentity(t *testing.T) {
	d := testDialog()
	d.LocalURI = "tel:+15550111"
	d.RemoteURI = "tel:+15550100"
	d.RouteSet = nil
	h, s := newTestDialogSession(t, d, DialogSessionOptions{})
	req := sessionRequest(t, h, s)
	require.Equal(t, "tel:+15550111", req.From().Address.String())
	require.Equal(t, "tel:+15550100", req.To().Address.String())
	require.Equal(t, "sip:callee@203.0.113.9:5070", req.Recipient.String())
	// The headers go on the wire as they are in the snapshot.
	require.Contains(t, req.String(), "From: <tel:+15550111>;tag=local-tag\r\n")
	require.Contains(t, req.String(), "To: <tel:+15550100>;tag=remote-tag\r\n")
}

// The session is ended after each result of a BYE. A 481 is no error: the
// remote side ended the dialog first.
func TestDialogSessionByeResults(t *testing.T) {
	for name, c := range map[string]struct {
		status  sip.StatusCode // 0: no response
		wantErr bool
	}{
		"481":         {sip.StatusCallTransactionDoesNotExists, false},
		"500":         {sip.StatusInternalServerError, true},
		"no response": {0, true},
	} {
		t.Run(name, func(t *testing.T) {
			h, s := newTestDialogSession(t, testDialog(), DialogSessionOptions{})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- s.Bye(ctx, nil) }()

			tr := h.WaitTransaction(t, dialogTestTimeout, "local-tag", "")
			if c.status != 0 {
				require.NoError(t, tr.transaction.SendResponse(sip.NewResponseFromRequest(tr.req, c.status, "", nil)))
			} else {
				cancel()
			}
			select {
			case err := <-done:
				require.Equal(t, c.wantErr, err != nil, "error: %v", err)
			case <-time.After(dialogTestTimeout):
				t.Fatal("Bye did not return")
			}
			require.ErrorIs(t, s.Bye(context.Background(), nil), ErrDialogEnded)
		})
	}
}

// A request fails when the client is not started.
func TestDialogSessionClientNotStarted(t *testing.T) {
	s, err := NewDialogSession(&Client{log: logger.NewTestLogger(t)}, testDialog(), DialogSessionOptions{})
	require.NoError(t, err)
	require.ErrorContains(t, s.Bye(context.Background(), nil), "not started")
}

// The URI of the first route selects the transport of the request.
func TestDialogSessionRouteTransport(t *testing.T) {
	d := testDialog()
	d.RouteSet = []string{"sip:10.0.0.1:5060;transport=tcp;lr", "sip:10.0.0.2:5060;transport=udp;lr"}
	h, s := newTestDialogSession(t, d, DialogSessionOptions{})
	require.Equal(t, "TCP", sessionRequest(t, h, s).Transport())
}

func TestDialogSessionTransportOption(t *testing.T) {
	h, s := newTestDialogSession(t, testDialog(), DialogSessionOptions{Transport: TransportTCP})
	require.Equal(t, "TCP", sessionRequest(t, h, s).Transport())
}

// A sips next hop gets TLS when its URI has no transport parameter: a loose
// route, or the remote target when there is no route.
func TestDialogSessionSecureNextHop(t *testing.T) {
	for name, c := range map[string]struct {
		target string
		routes []string
		option Transport
		want   string
	}{
		"loose route":     {"sip:callee@203.0.113.9:5070", []string{"sips:10.0.0.1:5061;lr"}, "", "TLS"},
		"loose route tcp": {"sip:callee@203.0.113.9:5070", []string{"sips:10.0.0.1:5061;transport=tcp;lr"}, "", "TLS"},
		"target":          {"sips:callee@203.0.113.9:5061", nil, "", "TLS"},
		"sip target":      {"sip:callee@203.0.113.9:5070", nil, "", "UDP"},
		"sip route":       {"sips:callee@203.0.113.9:5061", []string{"sip:10.0.0.1:5060;lr"}, "", "UDP"},
		"option":          {"sip:callee@203.0.113.9:5070", []string{"sips:10.0.0.1:5061;lr"}, TransportTCP, "TCP"},
	} {
		t.Run(name, func(t *testing.T) {
			d := testDialog()
			d.RemoteTarget, d.RouteSet = c.target, c.routes
			h, s := newTestDialogSession(t, d, DialogSessionOptions{Transport: c.option})
			req := sessionRequest(t, h, s)
			require.Equal(t, c.want, req.Transport())
		})
	}
}

// A first route without the lr parameter is a strict router: it is the
// Request-URI, and the remote target is the last route.
func TestDialogSessionStrictRoute(t *testing.T) {
	d := testDialog()
	d.RouteSet = []string{"sip:10.0.0.1:5060", "sip:far-proxy.example.com;lr"}
	h, s := newTestDialogSession(t, d, DialogSessionOptions{})
	req := sessionRequest(t, h, s)
	require.Equal(t, "sip:10.0.0.1:5060", req.Recipient.String())
	routes := req.GetHeaders("Route")
	require.Len(t, routes, 2)
	require.Equal(t, "<sip:far-proxy.example.com;lr>", routes[0].Value())
	require.Equal(t, "<sip:callee@203.0.113.9:5070>", routes[1].Value())
	require.Equal(t, "10.0.0.1:5060", req.Destination(), "the request goes to the strict router")
}

// The transport to a strict router comes from its own URI, not from the
// route after it.
func TestDialogSessionStrictRouteTransport(t *testing.T) {
	for name, c := range map[string]struct {
		router string
		option Transport
		want   string
		dest   string
	}{
		"default":          {"sip:10.0.0.1:5060", "", "UDP", "10.0.0.1:5060"},
		"parameter":        {"sip:10.0.0.1:5060;transport=tcp", "", "TCP", "10.0.0.1:5060"},
		"sips":             {"sips:10.0.0.1:5061", "", "TLS", "10.0.0.1:5061"},
		"no port":          {"sip:10.0.0.1", "", "UDP", "10.0.0.1:5060"},
		"sips no port":     {"sips:10.0.0.1", "", "TLS", "10.0.0.1:5061"},
		"sips tcp no port": {"sips:10.0.0.1;transport=tcp", "", "TLS", "10.0.0.1:5061"},
		"sips other port":  {"sips:10.0.0.1:5070", "", "TLS", "10.0.0.1:5070"},
		"option tls":       {"sip:10.0.0.1", TransportTLS, "TLS", "10.0.0.1:5061"},
		"option tcp":       {"sips:10.0.0.1", TransportTCP, "TCP", "10.0.0.1:5060"},
		"option with port": {"sip:10.0.0.1:5070", TransportTLS, "TLS", "10.0.0.1:5070"},
		"option uppercase": {"sip:10.0.0.1", "TLS", "TLS", "10.0.0.1:5061"},
	} {
		t.Run(name, func(t *testing.T) {
			d := testDialog()
			d.RouteSet = []string{c.router, "sip:far-proxy.example.com;lr;transport=ws"}
			h, s := newTestDialogSession(t, d, DialogSessionOptions{Transport: c.option})
			req := sessionRequest(t, h, s)
			require.Equal(t, c.want, req.Transport())
			require.Equal(t, c.dest, req.Destination())
		})
	}
}

func TestDialogSessionMatches(t *testing.T) {
	_, s := newTestDialogSession(t, testDialog(), DialogSessionOptions{})
	require.True(t, s.Matches(remoteRequest(sip.BYE, 11)))

	other := remoteRequest(sip.BYE, 11)
	other.To().Params.Add("tag", "another-tag")
	require.False(t, s.Matches(other))

	other = remoteRequest(sip.BYE, 11)
	other.From().Params.Add("tag", "another-tag")
	require.False(t, s.Matches(other))

	other = remoteRequest(sip.BYE, 11)
	other.RemoveHeader("Call-ID")
	callID := sip.CallIDHeader("call-2")
	other.AppendHeader(&callID)
	require.False(t, s.Matches(other))
}

func TestDialogSessionHandleBye(t *testing.T) {
	h, s := newTestDialogSession(t, testDialog(), DialogSessionOptions{})
	req := remoteRequest(sip.BYE, 11)
	req.AppendHeader(sip.NewHeader("Reason", `Q.850;cause=16;text="Normal call clearing"`))
	tx := newTestServerTx(h, req)
	s.HandleBye(req, tx)
	require.Equal(t, sip.StatusOK, tx.WaitResponseTimeout(t, dialogTestTimeout).StatusCode)
	select {
	case <-s.Ended():
	default:
		t.Fatal("the session did not end")
	}
	reason, ok := s.RemoteBye()
	require.True(t, ok)
	require.Equal(t, 16, reason.Cause)
	require.True(t, reason.IsNormal())
}
