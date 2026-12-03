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
	"strings"
	"testing"
	"time"

	"github.com/livekit/media-sdk/dtmf"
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
