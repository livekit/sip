// Copyright 2026 LiveKit, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package sip

import (
	"context"
	"fmt"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	esip "github.com/emiago/sipgo/sip"
	"github.com/livekit/media-sdk/dtmf"
	"github.com/livekit/media-sdk/sdp"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/rpc"
	"github.com/livekit/psrpc"
	"github.com/livekit/sipgo/sip"
	"github.com/stretchr/testify/require"
)

const testRequireSecureFlag = "test.require_secure"

// requireSecureHandler sets up st's handler to require secure calls when
// testRequireSecureFlag is set, and to dispatch inbound calls with the given
// media encryption and that flag.
func requireSecureHandler(st *serviceTest, enc livekit.SIPMediaEncryption) {
	h := st.Handler.(*TestHandler)
	h.RequireSecureFunc = func(flags map[string]string) bool {
		return flags[testRequireSecureFlag] == "true"
	}
	// The test client sends over UDP; report TLS, as a proxy in front would.
	h.IsSecureFunc = func(sip.Message) bool { return true }
	h.DispatchCallFunc = func(ctx context.Context, info *CallInfo) CallDispatch {
		disp := TestHandler{}.DispatchCall(ctx, info)
		disp.FeatureFlags = map[string]string{testRequireSecureFlag: "true"}
		disp.MediaConfig = &livekit.SIPMediaConfig{Encryption: &enc}
		return disp
	}
}

// requireNoInboundCalls waits until every inbound call is deregistered.
func requireNoInboundCalls(t *testing.T, st *serviceTest) {
	t.Helper()
	require.Eventually(t, func() bool {
		st.Manager.cmu.RLock()
		defer st.Manager.cmu.RUnlock()
		return len(st.Manager.byLocalTag) == 0
	}, 5*time.Second, 10*time.Millisecond, "rejected call should be deregistered")
}

// A secure inbound call is rejected if its trunk doesn't require media
// encryption, before any media is negotiated.
func TestInboundRequireSecureRejectsInsecureMediaConfig(t *testing.T) {
	for _, enc := range []livekit.SIPMediaEncryption{
		livekit.SIPMediaEncryption_SIP_MEDIA_ENCRYPT_DISABLE,
		livekit.SIPMediaEncryption_SIP_MEDIA_ENCRYPT_ALLOW,
	} {
		t.Run(enc.String(), func(t *testing.T) {
			st := NewServiceTest(t, nil)
			requireSecureHandler(st, enc)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()

			res := getFinalResponseOrFail(t, ctx, sendInvite(t, st))
			require.Equal(t, sip.StatusForbidden, res.StatusCode)
			require.Equal(t, "Secure Media Required", res.Reason)
			require.Empty(t, res.Body(), "the rejection must not carry an answer")
			requireNoInboundCalls(t, st)
		})
	}
}

// A secure inbound call whose trunk requires media encryption gets as far as
// negotiation, where an offer without SRTP is rejected.
func TestInboundRequireSecureRejectsPlainOffer(t *testing.T) {
	st := NewServiceTest(t, nil)
	requireSecureHandler(st, livekit.SIPMediaEncryption_SIP_MEDIA_ENCRYPT_REQUIRE)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	res := getFinalResponseOrFail(t, ctx, sendInvite(t, st)) // the test offer has no SRTP
	require.Equal(t, sip.StatusNotAcceptableHere, res.StatusCode)
	require.Equal(t, "No Acceptable Encryption Profile", res.Reason)
	requireNoInboundCalls(t, st)
}

// Without the flag, a call with the same trunk settings is answered and not
// marked secure.
func TestInboundRequireSecureNotSet(t *testing.T) {
	st := NewServiceTest(t, nil)
	requireSecureHandler(st, livekit.SIPMediaEncryption_SIP_MEDIA_ENCRYPT_DISABLE)
	st.Handler.(*TestHandler).RequireSecureFunc = nil

	call, ic := st.CreateInboundCall(t)
	require.Eventually(t, ic.started.IsBroken, 5*time.Second, 10*time.Millisecond)
	require.False(t, ic.requireSecure.Load())
	st.TestUA.TransactionRequest(t, call.NewRequest(sip.BYE), true)
}

func newRequireSecureTestSIP(t *testing.T) *testSIPHarness {
	return newRequireSecureTestSIPWith(t, func(sip.Message) bool { return true })
}

func newRequireSecureTestSIPWith(t *testing.T, isSecure func(sip.Message) bool) *testSIPHarness {
	return NewTestSIP(t, TestSIPConfig{Handler: &TestHandler{
		RequireSecureFunc: func(flags map[string]string) bool {
			return flags[testRequireSecureFlag] == "true"
		},
		IsSecureFunc: isSecure,
	}})
}

func secureOutboundRequest() *rpc.InternalCreateSIPParticipantRequest {
	req := MinimalCreateSIPParticipantRequest()
	req.FeatureFlags = map[string]string{testRequireSecureFlag: "true"}
	req.Transport = livekit.SIPTransport_SIP_TRANSPORT_TLS
	enc := livekit.SIPMediaEncryption_SIP_MEDIA_ENCRYPT_REQUIRE
	req.Media = &livekit.SIPMediaConfig{Encryption: &enc}
	return req
}

func requireFailedPrecondition(t *testing.T, err error) {
	t.Helper()
	require.Error(t, err)
	code, _ := psrpc.GetErrorCode(err)
	require.Equal(t, psrpc.FailedPrecondition, code, "unexpected error: %v", err)
}

// A secure outbound call is rejected before it is dialed unless its first hop
// asks for TLS and is a hostname.
func TestOutboundRequireSecureFirstHop(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		modify func(req *rpc.InternalCreateSIPParticipantRequest)
		ok     bool
	}{
		{name: "tls hostname", modify: func(*rpc.InternalCreateSIPParticipantRequest) {}, ok: true},
		{name: "udp", modify: func(req *rpc.InternalCreateSIPParticipantRequest) {
			req.Transport = livekit.SIPTransport_SIP_TRANSPORT_UDP
		}},
		{name: "auto", modify: func(req *rpc.InternalCreateSIPParticipantRequest) {
			req.Transport = livekit.SIPTransport_SIP_TRANSPORT_AUTO
		}},
		{name: "auto with tls uri", modify: func(req *rpc.InternalCreateSIPParticipantRequest) {
			req.Transport = livekit.SIPTransport_SIP_TRANSPORT_AUTO
			req.SipRequestUri = &livekit.SIPRequestDest{Uri: &livekit.SIPRequestDest_Raw{Raw: "sip:+15550100@pbx.example.com;transport=tls"}}
		}, ok: true},
		{name: "ip address", modify: func(req *rpc.InternalCreateSIPParticipantRequest) {
			req.Address = "203.0.113.10"
		}},
		{name: "routes tls hostname", modify: func(req *rpc.InternalCreateSIPParticipantRequest) {
			req.Headers = map[string]string{"Route": "<sip:proxy.example.com;transport=tls;lr>, <sips:other.example.com;transport=tls;lr>"}
		}, ok: true},
		{name: "later route udp", modify: func(req *rpc.InternalCreateSIPParticipantRequest) {
			req.Headers = map[string]string{"Route": "<sip:proxy.example.com;transport=tls;lr>, <sip:other.example.com;lr>"}
		}},
		{name: "route udp", modify: func(req *rpc.InternalCreateSIPParticipantRequest) {
			req.Headers = map[string]string{"route": "<sip:proxy.example.com;transport=udp;lr>"}
		}},
		{name: "route ip address", modify: func(req *rpc.InternalCreateSIPParticipantRequest) {
			req.Headers = map[string]string{"Route": "<sip:203.0.113.10;transport=tls;lr>"}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newRequireSecureTestSIP(t)
			req := secureOutboundRequest()
			tc.modify(req)
			if !tc.ok {
				_, err := h.manager.CreateSIPParticipant(t.Context(), req)
				requireFailedPrecondition(t, err)
				_, err = h.client.WaitTransactionTimeout(200*time.Millisecond, req.SipCallId, "")
				require.Error(t, err, "the call must not be dialed")
				return
			}
			go func() { _, _ = h.manager.CreateSIPParticipant(t.Context(), req) }()
			tr := h.WaitTransaction(t, time.Second, req.SipCallId, "")
			require.Equal(t, sip.INVITE, tr.req.Method)
			// The peer may send in-dialog requests to our Contact: it must ask for TLS too.
			contact := tr.req.Contact()
			require.NotNil(t, contact)
			ctr, _ := contact.Address.UriParams.Get("transport")
			require.Equal(t, "tls", strings.ToLower(ctr), "contact: %s", contact.Address.String())
			require.NoError(t, tr.transaction.SendResponse(sip.NewResponseFromRequest(tr.req, sip.StatusServiceUnavailable, "Service Unavailable", nil)))
		})
	}
}

func TestCheckSecureHops(t *testing.T) {
	const tlsURI = "sip:+15550100@pbx.example.com;transport=tls"
	for _, tc := range []struct {
		name    string
		uri     string
		headers map[string]string
		ok      bool
	}{
		{name: "tls", uri: tlsURI, ok: true},
		{name: "sips with tls", uri: "sips:+15550100@pbx.example.com;transport=tls", ok: true},
		// sipgo sends a sips: URI without a transport over UDP.
		{name: "sips without transport", uri: "sips:+15550100@pbx.example.com"},
		{name: "sips over tcp", uri: "sips:+15550100@pbx.example.com;transport=tcp"},
		{name: "no transport", uri: "sip:+15550100@pbx.example.com"},
		{name: "tcp", uri: "sip:+15550100@pbx.example.com;transport=tcp"},
		{name: "ip address", uri: "sip:+15550100@203.0.113.10;transport=tls"},
		{name: "ipv6 address", uri: "sip:+15550100@[2001:db8::1];transport=tls"},
		{name: "tls uri, udp route", uri: tlsURI, headers: map[string]string{"Route": "<sip:proxy.example.com;lr>"}},
		{name: "tls routes", uri: tlsURI, headers: map[string]string{"Route": "<sips:a.example.com;transport=tls;lr>,<sip:b.example.com;transport=tls;lr>"}, ok: true},
		{name: "second route udp", uri: tlsURI, headers: map[string]string{"route": "<sips:a.example.com;transport=tls;lr>, <sip:b.example.com;lr>"}},
		{name: "route ip address", uri: tlsURI, headers: map[string]string{"Route": "<sips:203.0.113.10;transport=tls;lr>"}},
		// Without brackets, ;transport is a header parameter, not a URI one.
		{name: "route without brackets, transport param", uri: tlsURI, headers: map[string]string{"Route": "sip:a.example.com;transport=tls;lr"}},
		{name: "route without brackets, sips", uri: tlsURI, headers: map[string]string{"Route": "sips:a.example.com;lr"}},
		{name: "route sips without transport", uri: tlsURI, headers: map[string]string{"Route": "<sips:a.example.com;lr>"}},
		// sipgo fails to parse a bare entry after ", ", so sipfe would too.
		{name: "route bare entry after another", uri: tlsURI, headers: map[string]string{"Route": "<sips:a.example.com;lr>, sips:b.example.com"}},
		{name: "route display name with comma", uri: tlsURI, headers: map[string]string{"Route": `"Proxy, Inc" <sips:a.example.com;transport=tls;lr>`}, ok: true},
		// sipgo, and so sipfe, ignores text after an entry's URI: b isn't a hop.
		{name: "route text between entries", uri: tlsURI, headers: map[string]string{"Route": "<sips:a.example.com;transport=tls;lr> sip:b.example.com;transport=udp, <sips:c.example.com;transport=tls;lr>"}, ok: true},
		{name: "route empty entry", uri: tlsURI, headers: map[string]string{"Route": "<sips:a.example.com;lr>,"}},
		{name: "route empty", uri: tlsURI, headers: map[string]string{"Route": ""}},
		{name: "route invalid", uri: tlsURI, headers: map[string]string{"Route": "garbage"}},
		{name: "tls uri, udp route under another key", uri: tlsURI, headers: map[string]string{"Route": "<sips:a.example.com;transport=tls;lr>", "ROUTE": "<sip:b.example.com;lr>"}},
		{name: "other headers ignored", uri: tlsURI, headers: map[string]string{"X-Foo": "<sip:b.example.com>"}, ok: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			uri := &sip.Uri{}
			require.NoError(t, esip.ParseUri(tc.uri, uri))
			err := verifySecureURIs(uri, tc.headers)
			if tc.ok {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}

// A secure outbound call is hung up when the handler reports its 200 OK
// as insecure, and continues otherwise.
func TestOutboundRequireSecureChecksAnswer(t *testing.T) {
	for _, tc := range []struct {
		name string
		ok   bool
	}{
		{name: "secure", ok: true},
		{name: "insecure"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var checked atomic.Bool
			h := newRequireSecureTestSIPWith(t, func(msg sip.Message) bool {
				// Called from the outbound call's goroutine: record, don't fail.
				resp, isResp := msg.(*sip.Response)
				checked.Store(isResp && resp.StatusCode == sip.StatusOK)
				return tc.ok
			})
			req := secureOutboundRequest()
			req.WaitUntilAnswered = true
			errc := make(chan error, 1)
			go func() {
				_, err := h.manager.CreateSIPParticipant(t.Context(), req)
				errc <- err
			}()

			tr := h.WaitTransaction(t, time.Second, req.SipCallId, "")
			require.Equal(t, sip.INVITE, tr.req.Method)
			resp := sip.NewSDPResponseFromRequest(tr.req, srtpAnswer(t, tr.req.Body()))
			require.NoError(t, tr.transaction.SendResponse(resp))

			ack := h.WaitRequest(t, time.Second, req.SipCallId, "")
			require.Equal(t, sip.ACK, ack.req.Method)
			require.True(t, checked.Load(), "the 200 OK must be checked")
			if tc.ok {
				_, err := h.client.WaitTransactionTimeout(300*time.Millisecond, req.SipCallId, "")
				require.Error(t, err, "the call must not be hung up")
				return
			}
			answerBYE(t, h, time.Second, req.SipCallId)
			select {
			case err := <-errc:
				requireFailedPrecondition(t, err)
				require.ErrorAs(t, err, new(insecureSignalingError))
			case <-time.After(5 * time.Second):
				t.Fatal("CreateSIPParticipant did not return")
			}
		})
	}
}

// A re-INVITE on a secure outbound call is rejected when the handler reports
// it as insecure, and the call stays up either way.
func TestOutboundRequireSecureReinvite(t *testing.T) {
	for _, tc := range []struct {
		name string
		ok   bool
	}{
		{name: "secure", ok: true},
		{name: "insecure"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := NewServiceTest(t, nil)
			// Set before the call starts: the call's goroutines read the handler.
			st.Handler.(*TestHandler).IsSecureFunc = func(msg sip.Message) bool {
				req, isReq := msg.(*sip.Request)
				return isReq && req.Method == sip.INVITE && tc.ok
			}
			call, oc, _ := st.CreateOutboundCall(t)
			// The test call isn't dialed over TLS; mark it secure once it is up.
			// cmu orders this before the re-INVITE handler reads it.
			st.Manager.cmu.Lock()
			oc.sipConf.requireSecure = true
			st.Manager.cmu.Unlock()

			req, _, err := call.Invite(call.localSDP)
			require.NoError(t, err)
			resp := st.TestUA.TransactionRequest(t, req, false)
			if tc.ok {
				require.Equal(t, sip.StatusOK, resp.StatusCode)
			} else {
				require.Equal(t, sip.StatusForbidden, resp.StatusCode)
				require.Equal(t, "Secure Transport Required", resp.Reason)
			}
			require.False(t, oc.stopped.IsBroken(), "the call must stay up")
		})
	}
}

// A secure outbound call is rejected before it is dialed if its media
// encryption isn't required.
func TestOutboundRequireSecureRejectsInsecureMediaConfig(t *testing.T) {
	for _, enc := range []livekit.SIPMediaEncryption{
		livekit.SIPMediaEncryption_SIP_MEDIA_ENCRYPT_DISABLE,
		livekit.SIPMediaEncryption_SIP_MEDIA_ENCRYPT_ALLOW,
	} {
		t.Run(enc.String(), func(t *testing.T) {
			h := newRequireSecureTestSIP(t)
			req := MinimalCreateSIPParticipantRequest()
			req.FeatureFlags = map[string]string{testRequireSecureFlag: "true"}
			req.Media = &livekit.SIPMediaConfig{Encryption: &enc}

			_, err := h.manager.CreateSIPParticipant(t.Context(), req)
			var perr psrpc.Error
			require.ErrorAs(t, err, &perr)
			require.Equal(t, psrpc.FailedPrecondition, perr.Code(), "unexpected error: %v", err)

			_, err = h.client.WaitTransactionTimeout(200*time.Millisecond, req.SipCallId, "")
			require.Error(t, err, "the call must not be dialed")
		})
	}
}

// A secure outbound call with required media encryption is dialed with an
// SRTP-only offer.
func TestOutboundRequireSecureOffersSRTP(t *testing.T) {
	h := newRequireSecureTestSIP(t)
	req := secureOutboundRequest()
	go func() { _, _ = h.manager.CreateSIPParticipant(t.Context(), req) }()

	tr := h.WaitTransaction(t, time.Second, req.SipCallId, "")
	require.Equal(t, sip.INVITE, tr.req.Method)
	body := string(tr.req.Body())
	require.Contains(t, body, "RTP/SAVP", "the offer should require SRTP")
	require.Contains(t, body, "a=crypto:", "the offer should carry SRTP keys")
	require.False(t, strings.Contains(body, " RTP/AVP "), "the offer should not allow plain RTP")
	require.NoError(t, tr.transaction.SendResponse(sip.NewResponseFromRequest(tr.req, sip.StatusServiceUnavailable, "Service Unavailable", nil)))
}

func sendPin(ic *inboundCall, pin string) {
	for _, d := range []byte(pin + "#") {
		ic.dtmf <- dtmf.Event{Digit: d}
	}
}

// pinDispatch dispatches an inbound call to a PIN prompt, then accepts it.
func pinDispatch(st *serviceTest, enc livekit.SIPMediaEncryption, first bool) {
	h := st.Handler.(*TestHandler)
	h.RequireSecureFunc = func(flags map[string]string) bool {
		return flags[testRequireSecureFlag] == "true"
	}
	h.IsSecureFunc = func(sip.Message) bool { return true }
	secure := map[string]string{testRequireSecureFlag: "true"}
	h.DispatchCallFunc = func(ctx context.Context, info *CallInfo) CallDispatch {
		if info.Pin == "" {
			disp := CallDispatch{Result: DispatchRequestPin, MediaConfig: &livekit.SIPMediaConfig{Encryption: &enc}}
			if first {
				disp.FeatureFlags = secure
			}
			return disp
		}
		disp := TestHandler{}.DispatchCall(ctx, info)
		disp.FeatureFlags = secure
		disp.MediaConfig = &livekit.SIPMediaConfig{Encryption: &enc}
		return disp
	}
}

// A secure PIN call is checked before it is answered for the PIN prompt.
func TestInboundRequireSecurePinRejectsInsecureMediaConfig(t *testing.T) {
	st := NewServiceTest(t, nil)
	pinDispatch(st, livekit.SIPMediaEncryption_SIP_MEDIA_ENCRYPT_DISABLE, true)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	res := getFinalResponseOrFail(t, ctx, sendInvite(t, st))
	require.Equal(t, sip.StatusForbidden, res.StatusCode)
	require.Equal(t, "Secure Media Required", res.Reason)
	requireNoInboundCalls(t, st)
}

// If only the dispatch that accepts the PIN requires a secure call, the call
// was answered unchecked: it ends instead of joining the room.
func TestInboundRequireSecureOnlyAfterPin(t *testing.T) {
	t.Parallel()
	st := NewServiceTest(t, nil)
	pinDispatch(st, livekit.SIPMediaEncryption_SIP_MEDIA_ENCRYPT_DISABLE, false)

	call, ic := st.CreateInboundCall(t) // the 200 OK comes before the PIN prompt
	require.False(t, ic.requireSecure.Load())
	byes := call.RegisterRequestChannel("BYE")
	sendPin(ic, "12")
	expectBye(t, byes, 200, "OK")
	requireNoInboundCalls(t, st)
	require.False(t, ic.started.IsBroken(), "the call must not join the room")
}

func setupIsSecure(st *serviceTest) *atomic.Bool {
	var secure atomic.Bool
	st.Handler.(*TestHandler).IsSecureFunc = func(sip.Message) bool { return secure.Load() }
	return &secure
}

// srtpOffer returns an SDP offer that requires SRTP.
func srtpOffer(t *testing.T, st *serviceTest) []byte {
	t.Helper()
	offer, err := sdp.NewOfferWith(defaultCodecs, st.TestUA.localAddr.Addr(), 0xB0B, sdp.EncryptionRequire)
	require.NoError(t, err)
	data, err := offer.SDP.Marshal()
	require.NoError(t, err)
	return data
}

func srtpAnswer(t *testing.T, offer []byte) []byte {
	t.Helper()
	o, err := sdp.ParseOfferWith(defaultCodecs, offer)
	require.NoError(t, err)
	answer, _, err := o.Answer(netip.MustParseAddr("4.3.2.1"), 0xB00, sdp.EncryptionRequire)
	require.NoError(t, err)
	body, err := answer.SDP.Marshal()
	require.NoError(t, err)
	return body
}

// A secure inbound call is rejected if its INVITE isn't secure.
func TestInboundRequireSecureRejectsInsecureTransport(t *testing.T) {
	st := NewServiceTest(t, nil)
	requireSecureHandler(st, livekit.SIPMediaEncryption_SIP_MEDIA_ENCRYPT_REQUIRE)
	setupIsSecure(st)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	res := getFinalResponseOrFail(t, ctx, sendInvite(t, st))
	require.Equal(t, sip.StatusForbidden, res.StatusCode)
	require.Equal(t, "Secure Transport Required", res.Reason)
	require.Empty(t, res.Body(), "the rejection must not carry an answer")
	requireNoInboundCalls(t, st)
}

// A re-INVITE that isn't seucre  is rejected, and the secure call stays up.
func TestInboundRequireSecureRejectsInsecureReinvite(t *testing.T) {
	st := NewServiceTest(t, nil)
	requireSecureHandler(st, livekit.SIPMediaEncryption_SIP_MEDIA_ENCRYPT_REQUIRE)
	secure := setupIsSecure(st)
	secure.Store(true)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	offer := srtpOffer(t, st)
	call := newTestCall(st.TestUA, false)
	req, _, err := call.Invite(offer)
	require.NoError(t, err)
	call.SetLocalSDP(offer)
	res := st.TestUA.TransactionRequest(t, req, true)
	require.Equal(t, sip.StatusOK, res.StatusCode, "a secure call over TLS with SRTP should be answered")
	remoteTag, ok := res.To().Params.Get("tag")
	require.True(t, ok)
	call.SetRemoteTag(LocalTag(remoteTag))
	call.SetRemoteSDP(res.Body())
	call.SetRouteSet(res, true)
	st.Manager.cmu.RLock()
	ic := st.Manager.byLocalTag[call.remoteTag]
	st.Manager.cmu.RUnlock()
	require.NotNil(t, ic)
	require.True(t, ic.requireSecure.Load())
	t.Cleanup(func() { closeAndExpectBye(t, call, ic) })

	secure.Store(false)
	reinvite, _, err := call.Invite(offer)
	require.NoError(t, err)
	tx, err := st.TestUA.Client.TransactionRequest(reinvite)
	require.NoError(t, err)
	t.Cleanup(tx.Terminate)
	res = getFinalResponseOrFail(t, ctx, tx)
	require.Equal(t, sip.StatusForbidden, res.StatusCode)
	require.Equal(t, "Secure Transport Required", res.Reason)
	require.False(t, ic.done.Load(), "the call should stay up")
}

// With late offer, the answer comes in the ACK. A secure call ends if that ACK
// isn't secure.
func TestInboundRequireSecureLateOfferAck(t *testing.T) {
	for _, tlsAck := range []bool{true, false} {
		t.Run(map[bool]string{true: "TLS", false: "plain"}[tlsAck], func(t *testing.T) {
			st := NewServiceTest(t, nil)
			requireSecureHandler(st, livekit.SIPMediaEncryption_SIP_MEDIA_ENCRYPT_REQUIRE)
			h := st.Handler.(*TestHandler)
			dispatch := h.DispatchCallFunc
			h.DispatchCallFunc = func(ctx context.Context, info *CallInfo) CallDispatch {
				disp := dispatch(ctx, info)
				disp.FeatureFlags[lateOfferFeatureFlag] = "true"
				return disp
			}
			secure := setupIsSecure(st)
			secure.Store(true)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()

			c := inviteWithoutOffer(t, st)
			c.expectOffer(t, ctx)
			require.True(t, c.ic.requireSecure.Load())
			callerRTP := netip.MustParseAddrPort("127.0.0.1:2827")
			ans, _, err := c.offer.Answer(callerRTP.Addr(), int(callerRTP.Port()), sdp.EncryptionRequire)
			require.NoError(t, err)
			body, err := ans.SDP.Marshal()
			require.NoError(t, err)

			secure.Store(tlsAck)
			c.ack(t, body)
			if tlsAck {
				c.expectActive(t, callerRTP)
				c.hangup(t)
				return
			}
			c.expectBye(t, ctx)
			c.expectClosedWithoutMedia(t)
		})
	}
}

// onSessionEndIDs records the CallIdentifier of each call that ends.
func onSessionEndIDs(st *serviceTest) <-chan *CallIdentifier {
	ch := make(chan *CallIdentifier, 4)
	st.Handler.(*TestHandler).OnSessionEndFunc = func(_ context.Context, id *CallIdentifier, _ *CallState, _ string) {
		ch <- id
	}
	return ch
}

func requireSessionEnd(t *testing.T, ch <-chan *CallIdentifier) *CallIdentifier {
	t.Helper()
	select {
	case id := <-ch:
		return id
	case <-time.After(5 * time.Second):
		t.Fatal("OnSessionEnd was not called")
		return nil
	}
}

// OnSessionEnd tells the handler that a call was required to be secure, even
// when the call was rejected for not being secure.
func TestInboundRequireSecureOnSessionEnd(t *testing.T) {
	st := NewServiceTest(t, nil)
	requireSecureHandler(st, livekit.SIPMediaEncryption_SIP_MEDIA_ENCRYPT_DISABLE)
	ends := onSessionEndIDs(st)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	res := getFinalResponseOrFail(t, ctx, sendInvite(t, st))
	require.Equal(t, sip.StatusForbidden, res.StatusCode)
	require.True(t, requireSessionEnd(t, ends).RequireSecure)
}

func TestInboundRequireSecureNotSetOnSessionEnd(t *testing.T) {
	st := NewServiceTest(t, nil)
	requireSecureHandler(st, livekit.SIPMediaEncryption_SIP_MEDIA_ENCRYPT_DISABLE)
	st.Handler.(*TestHandler).RequireSecureFunc = nil
	ends := onSessionEndIDs(st)

	call, ic := st.CreateInboundCall(t)
	require.Eventually(t, ic.started.IsBroken, 5*time.Second, 10*time.Millisecond)
	st.TestUA.TransactionRequest(t, call.NewRequest(sip.BYE), true)
	require.False(t, requireSessionEnd(t, ends).RequireSecure)
}

// OnSessionEnd tells the handler whether an outbound call was required to be
// secure.
func TestOutboundRequireSecureOnSessionEnd(t *testing.T) {
	for _, secure := range []bool{true, false} {
		t.Run(fmt.Sprintf("secure=%v", secure), func(t *testing.T) {
			ends := make(chan *CallIdentifier, 4)
			h := NewTestSIP(t, TestSIPConfig{Handler: &TestHandler{
				RequireSecureFunc: func(flags map[string]string) bool {
					return flags[testRequireSecureFlag] == "true"
				},
				IsSecureFunc: func(sip.Message) bool { return true },
				OnSessionEndFunc: func(_ context.Context, id *CallIdentifier, _ *CallState, _ string) {
					ends <- id
				},
			}})
			req := secureOutboundRequest()
			if !secure {
				req.FeatureFlags = nil
			}
			go func() { _, _ = h.manager.CreateSIPParticipant(t.Context(), req) }()

			tr := h.WaitTransaction(t, time.Second, req.SipCallId, "")
			require.Equal(t, sip.INVITE, tr.req.Method)
			require.NoError(t, tr.transaction.SendResponse(sip.NewResponseFromRequest(tr.req, sip.StatusServiceUnavailable, "Service Unavailable", nil)))
			id := requireSessionEnd(t, ends)
			require.Equal(t, req.SipCallId, id.CallID)
			require.Equal(t, secure, id.RequireSecure)
		})
	}
}
