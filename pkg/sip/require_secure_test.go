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
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/livekit/media-sdk/dtmf"
	"github.com/livekit/media-sdk/sdp"
	"github.com/livekit/protocol/livekit"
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
	return NewTestSIP(t, TestSIPConfig{Handler: &TestHandler{
		RequireSecureFunc: func(flags map[string]string) bool {
			return flags[testRequireSecureFlag] == "true"
		},
	}})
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
	req := MinimalCreateSIPParticipantRequest()
	req.FeatureFlags = map[string]string{testRequireSecureFlag: "true"}
	enc := livekit.SIPMediaEncryption_SIP_MEDIA_ENCRYPT_REQUIRE
	req.Media = &livekit.SIPMediaConfig{Encryption: &enc}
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
