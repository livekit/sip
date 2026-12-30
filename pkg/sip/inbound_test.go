// Copyright 2024 LiveKit, Inc.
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
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	"github.com/stretchr/testify/require"

	"github.com/livekit/media-sdk/dtmf"
	"github.com/livekit/media-sdk/sdp"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
	"github.com/livekit/protocol/rpc"
	"github.com/livekit/sip/pkg/stats"
	"github.com/livekit/sipgo/sip"
)

// An offer is found when its Content-Type has another case or a parameter.
func TestSDPBodyFromRequest(t *testing.T) {
	for value, want := range map[string]string{
		"application/sdp":                "offer",
		"application/SDP":                "offer",
		"application/sdp; charset=utf-8": "offer",
		"text/plain":                     "",
	} {
		req := sip.NewRequest(sip.INVITE, sip.Uri{User: "+15550111", Host: "sip.example.com"})
		req.AppendHeader(sip.NewHeader("Content-Type", value))
		req.SetBody([]byte("offer"))
		require.Equal(t, want, string(sdpBodyFromRequest(req)), value)
	}
	// Without a Content-Type, the body counts as the offer.
	req := sip.NewRequest(sip.INVITE, sip.Uri{User: "+15550111", Host: "sip.example.com"})
	req.SetBody([]byte("offer"))
	require.Equal(t, "offer", string(sdpBodyFromRequest(req)))
}

// The parser quotes a malformed a=crypto value in its error. The log of a
// rejected re-INVITE must not have the key.
func TestRejectReinviteRedactsKey(t *testing.T) {
	const key = "WVNfX19zZW1jdGwgKCkgewkyMjA7fQp9CnVubGVz"
	parseErr := fmt.Errorf("cannot parse crypto key %q: invalid lifetime", "inline:"+key+"|2^x")
	for name, tc := range map[string]struct {
		err  error
		want string
	}{
		"sdp error":   {err: SDPError{Err: parseErr}, want: "invalid SDP crypto attribute"},
		"other error": {err: parseErr, want: "inline:REDACTED"},
	} {
		t.Run(name, func(t *testing.T) {
			var logged strings.Builder
			log := logger.LogRLogger(funcr.New(func(_, args string) { logged.WriteString(args) }, funcr.Options{}))
			(&sipInbound{}).RejectReinvite(log, "failed to update call SDP", tc.err)
			require.Contains(t, logged.String(), tc.want)
			require.NotContains(t, logged.String(), key)
		})
	}
}

func TestProviderLabel(t *testing.T) {
	cases := []struct {
		name string
		info *livekit.ProviderInfo
		exp  string
	}{
		{
			name: "nil",
			info: nil,
			exp:  stats.ProviderUnknown,
		},
		{
			name: "internal",
			info: &livekit.ProviderInfo{Name: "someCarrier", Type: livekit.ProviderType_PROVIDER_TYPE_INTERNAL},
			exp:  "internal/somecarrier",
		},
		{
			name: "internal without a name",
			info: &livekit.ProviderInfo{Type: livekit.ProviderType_PROVIDER_TYPE_INTERNAL},
			exp:  "internal/unknown",
		},
		{
			name: "external",
			info: &livekit.ProviderInfo{
				Id:   "ST_customerTrunk",
				Name: "Some Customer's Twilio Trunk",
				Type: livekit.ProviderType_PROVIDER_TYPE_EXTERNAL,
			},
			exp: "external",
		},
		{
			name: "external without a name",
			info: &livekit.ProviderInfo{Type: livekit.ProviderType_PROVIDER_TYPE_EXTERNAL},
			exp:  "external",
		},
		{
			name: "unknown type",
			info: &livekit.ProviderInfo{Name: "someCarrier"},
			exp:  stats.ProviderUnknown,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			require.Equal(t, c.exp, providerLabel(c.info))
		})
	}
}

// lateOfferCall is an inbound call started with an offerless INVITE (RFC 3261 §13.2.1, "late offer").
type lateOfferCall struct {
	st     *serviceTest
	call   *sipUADialogTest
	invite *sip.Request
	tx     sip.ClientTransaction
	byes   <-chan *sipUARequest // BYE requests sent by the server for this dialog

	// Set by expectOffer.
	ok    *sip.Response // first 200 OK received
	offer *sdp.Offer    // SDP offer carried by the 200 OK
	ic    *inboundCall
}

// inviteWithoutOffer sends an INVITE with no body.
func inviteWithoutOffer(t *testing.T, st *serviceTest) *lateOfferCall {
	t.Helper()

	call := newTestCall(st.TestUA, false)
	byes := call.RegisterRequestChannel(string(sip.BYE))
	t.Cleanup(func() { call.UnregisterRequestChannel(string(sip.BYE)) })

	req := call.NewRequest(sip.INVITE) // no body, no Content-Type
	tx, err := st.TestUA.Client.TransactionRequest(req)
	require.NoError(t, err)
	t.Cleanup(tx.Terminate)

	return &lateOfferCall{
		st:     st,
		call:   call,
		invite: req,
		tx:     tx,
		byes:   byes,
	}
}

// requireOffer asserts that resp is a 200 OK carrying an SDP offer, and returns the parsed offer.
func requireOffer(t *testing.T, resp *sip.Response) *sdp.Offer {
	t.Helper()
	require.Equal(t, sip.StatusCode(200), resp.StatusCode, "offerless INVITE should get 200 OK")
	ct := resp.ContentType()
	require.NotNil(t, ct, "200 OK for an offerless INVITE must declare a Content-Type")
	require.Equal(t, contentTypeSDP, ct.Value())
	require.NotEmpty(t, resp.Body(), "200 OK for an offerless INVITE must carry an SDP offer")
	offer, err := sdp.ParseOfferWith(defaultCodecs, resp.Body())
	require.NoError(t, err, "200 OK body should be a parsable SDP offer")
	return offer
}

// expectOffer waits for the final response to the INVITE and asserts it is a 200 OK with an SDP offer.
func (c *lateOfferCall) expectOffer(t *testing.T, ctx context.Context) {
	t.Helper()

	resp := getFinalResponseOrFail(t, ctx, c.tx)
	c.ok = resp
	c.offer = requireOffer(t, resp)

	remoteTag, ok := resp.To().Params.Get("tag")
	require.True(t, ok, "remote tag should be present")
	c.call.SetRemoteTag(LocalTag(remoteTag))
	c.call.SetRemoteSDP(resp.Body())
	c.call.SetRouteSet(resp, true)

	c.st.Manager.cmu.RLock()
	c.ic, ok = c.st.Manager.byLocalTag[c.call.remoteTag]
	c.st.Manager.cmu.RUnlock()
	require.True(t, ok, "call should be registered")
}

// requireRetransmit asserts that resp is a retransmission of the 200 OK recorded by expectOffer.
func (c *lateOfferCall) requireRetransmit(t *testing.T, resp *sip.Response) {
	t.Helper()
	require.Equal(t, sip.StatusCode(200), resp.StatusCode, "retransmission should be a 200 OK")
	require.Equal(t, c.ok.To().Params.GetOr("tag", ""), resp.To().Params.GetOr("tag", ""), "retransmission should belong to the same dialog")
	require.Equal(t, c.ok.Body(), resp.Body(), "retransmission should carry the same offer")
}

// media returns the call's media port.
func (c *lateOfferCall) media() MediaPort {
	c.ic.mmu.Lock()
	defer c.ic.mmu.Unlock()
	return c.ic.media
}

// answer builds an SDP answer for the offer received in the 200 OK.
func (c *lateOfferCall) answer(t *testing.T, addr netip.AddrPort) []byte {
	t.Helper()
	ans, _, err := c.offer.Answer(addr.Addr(), int(addr.Port()), sdp.EncryptionNone)
	require.NoError(t, err)
	data, err := ans.SDP.Marshal()
	require.NoError(t, err)
	return data
}

func (c *lateOfferCall) ack(t *testing.T, body []byte) {
	t.Helper()
	ack := sip.NewAckRequest(c.invite, c.ok, body)
	if body != nil {
		ack.AppendHeader(sip.NewHeader("Content-Type", contentTypeSDP))
	}
	require.NoError(t, c.st.TestUA.Client.WriteRequest(ack))
}

// nextResponse waits for another response on the INVITE transaction, i.e. a retransmitted 200 OK.
func (c *lateOfferCall) nextResponse(t *testing.T, ctx context.Context) *sip.Response {
	t.Helper()
	select {
	case <-ctx.Done():
		t.Fatalf("timed out waiting for a retransmitted response: %v", ctx.Err())
	case <-c.tx.Done():
		t.Fatal("INVITE transaction terminated while waiting for a retransmitted response")
	case resp := <-c.tx.Responses():
		return resp
	}
	return nil
}

// expectBye waits for the server to send a BYE for this dialog and answers it with 200 OK.
func (c *lateOfferCall) expectBye(t *testing.T, ctx context.Context) {
	t.Helper()
	select {
	case <-ctx.Done():
		t.Fatalf("timed out waiting for BYE from server: %v", ctx.Err())
	case msg := <-c.byes:
		c.answerBye(t, msg)
	}
}

// answerBye asserts that msg is a BYE for this dialog and answers it with 200 OK.
func (c *lateOfferCall) answerBye(t *testing.T, msg *sipUARequest) {
	t.Helper()
	require.NotNil(t, msg)
	require.Equal(t, sip.BYE, msg.req.Method)
	require.Equal(t, string(c.call.localTag), msg.req.To().Params.GetOr("tag", ""))
	require.NoError(t, msg.tx.Respond(sip.NewResponseFromRequest(msg.req, 200, "OK", nil)))
}

// expectActive asserts that the server has negotiated media.
func (c *lateOfferCall) expectActive(t *testing.T, remote netip.AddrPort) {
	t.Helper()
	require.Eventually(t, func() bool {
		return c.media().NegotiatedAudio() != nil
	}, 5*time.Second, 10*time.Millisecond, "media should be negotiated")
	require.Equal(t, remote, getMediaPortRemoteAddr(t, c.media()), "RTP destination should come from the answer in the ACK")
	require.True(t, c.ic.cc.GotACK(), "server should have recorded the ACK")
	require.Eventually(t, c.ic.started.IsBroken, 5*time.Second, 10*time.Millisecond, "call should become active")
	require.False(t, c.ic.done.Load(), "call should still be up")
}

// expectClosedWithoutMedia asserts the server tore the call down without ever
// having negotiated media.
func (c *lateOfferCall) expectClosedWithoutMedia(t *testing.T) {
	t.Helper()
	require.Eventually(t, c.ic.done.Load, 5*time.Second, 10*time.Millisecond, "call should be closed")
	require.Nil(t, c.media().NegotiatedAudio(), "media must not be negotiated without a valid answer")
}

// reinvite sends an in-dialog INVITE with a fresh offer from the caller and returns the final response.
// sipgo ACKs non-2xx responses itself; a 2xx is ACKed here.
func (c *lateOfferCall) reinvite(t *testing.T, ctx context.Context) *sip.Response {
	t.Helper()
	req, _, err := c.call.Invite(nil)
	require.NoError(t, err)
	tx, err := c.st.TestUA.Client.TransactionRequest(req)
	require.NoError(t, err)
	t.Cleanup(tx.Terminate)
	resp := getFinalResponseOrFail(t, ctx, tx)
	if resp.StatusCode < 300 {
		require.NoError(t, c.st.TestUA.Client.WriteRequest(sip.NewAckRequest(req, resp, nil)))
	}
	return resp
}

// hangup ends an established call from the caller side.
func (c *lateOfferCall) hangup(t *testing.T) {
	t.Helper()
	resp := c.call.TransactionRequest(t, c.call.NewRequest(sip.BYE))
	require.Equal(t, sip.StatusCode(200), resp.StatusCode, "BYE should get 200 OK")
}

func TestInboundLateOfferDisabled(t *testing.T) {
	// No feature flags: late offer is off for the project.
	st := NewServiceTest(t, nil)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	c := inviteWithoutOffer(t, st)
	resp := getFinalResponseOrFail(t, ctx, c.tx)
	// Same rejection as before late offer support: negotiating an empty offer fails.
	require.Equal(t, sip.StatusNotAcceptableHere, resp.StatusCode, "offerless INVITE should be rejected when late offer is disabled")
	require.Empty(t, resp.Body(), "rejection must not carry an offer")

	// The response is sent before the call is deregistered.
	require.Eventually(t, func() bool {
		st.Manager.cmu.RLock()
		defer st.Manager.cmu.RUnlock()
		return len(st.Manager.byLocalTag) == 0
	}, 5*time.Second, 10*time.Millisecond, "rejected call should be deregistered")
}

func TestInboundLateOffer(t *testing.T) {
	t.Parallel()
	st := NewServiceTest(t, nil)
	// Enable late offer at the project level.
	st.Manager.SetHandler(&TestHandler{FeatureFlags: map[string]string{lateOfferFeatureFlag: "true"}})
	callerRTP := netip.MustParseAddrPort("127.0.0.1:2827")

	t.Run("success", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()

		c := inviteWithoutOffer(t, st)
		c.expectOffer(t, ctx)

		// The offer must point at the media port allocated for this call.
		require.Equal(t, getMediaPort(t, c.media()).Port(), int(c.offer.Addr.Port()), "offer should advertise the call's RTP port")
		// Nothing can be negotiated until the answer arrives.
		require.Nil(t, c.media().NegotiatedAudio(), "media must not be negotiated before the ACK")

		c.ack(t, c.answer(t, callerRTP))
		c.expectActive(t, callerRTP)
		t.Cleanup(func() { c.hangup(t) })

		// Once ACKed, the 200 OK must not be retransmitted.
		expectNoResponse(t, c.tx)
	})

	t.Run("delayed_ack", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()

		c := inviteWithoutOffer(t, st)
		c.expectOffer(t, ctx)

		// Withhold the ACK: the UAS must retransmit the 200 OK, with the same offer.
		c.requireRetransmit(t, c.nextResponse(t, ctx))
		require.Nil(t, c.media().NegotiatedAudio(), "media must not be negotiated before the ACK")

		c.ack(t, c.answer(t, callerRTP))
		c.expectActive(t, callerRTP)
		t.Cleanup(func() { c.hangup(t) })

		expectNoResponse(t, c.tx)
	})

	t.Run("ack_never_arrives", func(t *testing.T) {
		t.Parallel()
		// UDP retries back off from 250ms to 3s; giving up takes ~10s.
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()

		c := inviteWithoutOffer(t, st)
		c.expectOffer(t, ctx)

		// Count 200 OK retransmissions until the server gives up and sends BYE.
		retransmits := 0
	loop:
		for {
			select {
			case <-ctx.Done():
				t.Fatalf("timed out waiting for the server to give up on the ACK: %v", ctx.Err())
			case resp := <-c.tx.Responses():
				c.requireRetransmit(t, resp)
				retransmits++
			case msg := <-c.byes:
				c.answerBye(t, msg)
				break loop
			}
		}
		require.GreaterOrEqual(t, retransmits, 2, "200 OK should be retransmitted while waiting for the ACK")
		require.False(t, c.ic.cc.GotACK(), "server received unexpected ACK")
		c.expectClosedWithoutMedia(t)
	})

	t.Run("ack_without_answer", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()

		c := inviteWithoutOffer(t, st)
		c.expectOffer(t, ctx)
		c.ack(t, nil)

		c.expectBye(t, ctx)
		c.expectClosedWithoutMedia(t)
	})

	t.Run("ack_with_invalid_answer", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()

		c := inviteWithoutOffer(t, st)
		c.expectOffer(t, ctx)
		c.ack(t, []byte("invalid SDP answer"))

		c.expectBye(t, ctx)
		c.expectClosedWithoutMedia(t)
	})

	t.Run("reinvite_before_ack", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()

		c := inviteWithoutOffer(t, st)
		c.expectOffer(t, ctx)

		// Our offer is still unanswered: a re-INVITE cannot be negotiated yet.
		resp := c.reinvite(t, ctx)
		require.Equal(t, statusRequestPending, resp.StatusCode, "re-INVITE before the late answer should get 491")
		require.Nil(t, c.media().NegotiatedAudio(), "rejected re-INVITE must not negotiate media")

		// The pending exchange still completes normally.
		c.ack(t, c.answer(t, callerRTP))
		c.expectActive(t, callerRTP)
		t.Cleanup(func() { c.hangup(t) })

		// With the exchange complete, re-INVITEs are accepted again, and the reply must be the
		// negotiated SDP rather than the multi-codec offer we sent in the original 200 OK.
		resp = c.reinvite(t, ctx)
		require.Equal(t, sip.StatusCode(200), resp.StatusCode, "re-INVITE after the late answer should get 200 OK")
		localSDP, err := c.media().GetLocalSDP()
		require.NoError(t, err)
		require.Equal(t, localSDP, resp.Body(), "re-INVITE reply should carry the negotiated local SDP")
		require.NotEqual(t, c.ok.Body(), resp.Body(), "re-INVITE reply must not echo the original offer")
	})
}

// TestInboundRoomIDReportedBeforeAnswer covers TEL-1048: the room identity must
// be recorded on the call state as soon as the room is joined, not only once the
// call goes active. A caller that hangs up while the call is still ringing would
// otherwise be reported with an empty RoomId, leaving the call record
// unattributable to the room it had already joined.
func TestInboundRoomIDReportedBeforeAnswer(t *testing.T) {
	states := &recordingStateHandler{}
	// ringForever keeps the call in the ringing state: the room never reports a
	// track subscription, so the server never answers the INVITE.
	st := NewServiceTest(t, &serviceTestConfig{
		GetRoom:         newTestRoomConfig(&testRoomConfig{ringForever: true}),
		GetStateHandler: states.GetStateHandler(),
	})

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	call := newTestCall(st.TestUA, false)
	req, localSDP, err := call.Invite(nil)
	require.NoError(t, err)
	call.SetLocalSDP(localSDP)

	inviteTx, err := st.TestUA.Client.TransactionRequest(req)
	require.NoError(t, err)
	defer inviteTx.Terminate()

	res100 := getResponseOrFailTimeout(t, ctx, inviteTx)
	require.Equal(t, sip.StatusCode(100), res100.StatusCode, "should receive 100 Trying")
	res180 := getResponseOrFailTimeout(t, ctx, inviteTx)
	require.Equal(t, sip.StatusCode(180), res180.StatusCode, "should receive 180 Ringing")
	remoteTag, ok := res180.To().Params.Get("tag")
	require.True(t, ok, "remote tag should be present")
	call.SetRemoteTag(LocalTag(remoteTag))

	// The room is joined before the call is answered, so its identity must be
	// reported upstream while the call is still ringing.
	require.Eventually(t, func() bool {
		last := states.Last()
		return last != nil && last.RoomId != ""
	}, 5*time.Second, 10*time.Millisecond, "room SID should be reported while the call is still ringing")

	ringing := states.Last()
	require.Equal(t, testRoomSID, ringing.RoomId)
	require.Equal(t, testRoomName, ringing.RoomName)
	require.Zero(t, ringing.StartedAtNs, "call must not have gone active yet")

	// The caller hangs up before the call is ever answered.
	require.NoError(t, inviteTx.Cancel(), "should be able to send CANCEL")
	res := getFinalResponseOrFail(t, ctx, inviteTx)
	require.Equal(t, sip.StatusCode(487), res.StatusCode, "CANCEL should terminate the INVITE")

	// The room identity must survive on the final record of the abandoned call.
	require.Eventually(t, func() bool {
		last := states.Last()
		return last != nil && last.EndedAtNs != 0
	}, 5*time.Second, 10*time.Millisecond, "the ended call should be reported")

	ended := states.Last()
	require.Equal(t, testRoomSID, ended.RoomId, "room SID must be retained on the ended call")
	require.Equal(t, testRoomName, ended.RoomName, "room name must be retained on the ended call")
	require.Zero(t, ended.StartedAtNs, "call was never answered")
	require.NotNil(t, ended.CallStatusCode, "CallStatusCode must be set")
	require.EqualValues(t, res.StatusCode, ended.CallStatusCode.Code, "the recorded status must be the one sent to the caller")
}

// TestInboundRoomIDReportedOnAnsweredCall is the companion to
// TestInboundRoomIDReportedBeforeAnswer: reporting the room identity early must
// not disturb the identity reported for a call that is answered normally, and
// once reported it must never be dropped from a later update.
func TestInboundRoomIDReportedOnAnsweredCall(t *testing.T) {
	states := &recordingStateHandler{}
	st := NewServiceTest(t, &serviceTestConfig{GetStateHandler: states.GetStateHandler()})

	_, ic := st.CreateInboundCall(t)
	require.Eventually(t, ic.started.IsBroken, 5*time.Second, 10*time.Millisecond, "call should become active")

	require.Eventually(t, func() bool {
		last := states.Last()
		return last != nil && last.CallStatus == livekit.SIPCallStatus_SCS_ACTIVE
	}, 5*time.Second, 10*time.Millisecond, "active call should be reported")

	active := states.Last()
	require.Equal(t, testRoomSID, active.RoomId)
	require.Equal(t, testRoomName, active.RoomName)

	// The identity is reported from the join onwards, and never regresses.
	joined := false
	for i, u := range states.Updates() {
		if u.RoomId == "" {
			require.False(t, joined, "update %d dropped the room identity after it was reported", i)
			continue
		}
		joined = true
		require.Equal(t, testRoomSID, u.RoomId, "update %d reported an unexpected room SID", i)
		require.Equal(t, testRoomName, u.RoomName, "update %d reported an unexpected room name", i)
	}
	require.True(t, joined, "room identity should have been reported at least once")
}

// TestInboundCallStatusCode checks the value of info.CallStatusCode for various call outcomes
func TestInboundCallStatusCode(t *testing.T) {
	type statusCodeTest struct {
		*serviceTest
		roomFunc GetRoomFunc
		states   *recordingStateHandler
	}

	newStatusCodeTest := func(t *testing.T) (*statusCodeTest, *recordingStateHandler, func(t *testing.T, roomFunc GetRoomFunc)) {
		sct := &statusCodeTest{
			states: &recordingStateHandler{},
		}

		defaultRoomFunc := newTestRoomConfig(nil)
		st := NewServiceTest(t, &serviceTestConfig{
			GetRoom: func(log logger.Logger, st *RoomStats) RoomInterface {
				if sct.roomFunc == nil {
					return defaultRoomFunc(log, st)
				}
				return sct.roomFunc(log, st)
			},
			GetStateHandler: sct.states.GetStateHandler(),
		})

		sct.serviceTest = st

		initTest := func(t *testing.T, roomFunc GetRoomFunc) {
			sct.roomFunc = roomFunc

			t.Cleanup(func() {
				sct.states.Reset()
				sct.roomFunc = nil
				handler := &TestHandler{}
				sct.serviceTest.Handler = handler
				sct.serviceTest.Manager.handler = handler
			})
		}

		return sct, sct.states, initTest
	}

	st, states, initTest := newStatusCodeTest(t)

	t.Run("NormalHangup", func(t *testing.T) {
		initTest(t, nil)

		call, ic := st.CreateInboundCall(t)
		require.Eventually(t, ic.started.IsBroken, 5*time.Second, 10*time.Millisecond, "call should become active")

		// The caller hangs up an established call.
		resp := st.TestUA.TransactionRequest(t, call.NewRequest(sip.BYE), true)
		require.Equal(t, sip.StatusCode(200), resp.StatusCode, "BYE should be accepted")

		require.Eventually(t, func() bool {
			last := states.Last()
			return last != nil && last.EndedAtNs != 0
		}, 5*time.Second, 10*time.Millisecond, "the ended call should be reported")

		ended := states.Last()
		require.Equal(t, livekit.SIPCallStatus_SCS_DISCONNECTED, ended.CallStatus)
		require.NotZero(t, ended.StartedAtNs, "call was answered")
		require.NotNil(t, ended.CallStatusCode, "CallStatusCode must be set")
		require.Equal(t, livekit.SIPStatusCode_SIP_STATUS_OK, ended.CallStatusCode.Code, "sip status code must be recorded")
	})

	t.Run("RoomClosed", func(t *testing.T) {
		initTest(t, nil)

		call, ic := st.CreateInboundCall(t)
		require.Eventually(t, ic.started.IsBroken, 5*time.Second, 10*time.Millisecond, "call should become active")

		byeSink := st.TestUA.RegisterSink(call.localTag, "BYE")
		defer st.TestUA.UnregisterSink(call.localTag, "BYE")

		// The room goes away under an otherwise healthy call.
		ic.lkRoom.(*testRoom).simulateRoomClosed(livekit.DisconnectReason_ROOM_CLOSED)

		// The SIP leg is torn down from our side, so the caller gets a BYE.
		select {
		case msg := <-byeSink:
			require.NotNil(t, msg)
			require.Equal(t, sip.BYE, msg.req.Method)
			require.NoError(t, msg.tx.Respond(sip.NewResponseFromRequest(msg.req, 200, "OK", nil)))
		case <-time.After(5 * time.Second):
			require.Fail(t, "timeout waiting for BYE")
		}

		require.Eventually(t, func() bool {
			last := states.Last()
			return last != nil && last.EndedAtNs != 0
		}, 5*time.Second, 10*time.Millisecond, "the ended call should be reported")

		ended := states.Last()
		require.Equal(t, livekit.SIPCallStatus_SCS_DISCONNECTED, ended.CallStatus)
		require.NotZero(t, ended.StartedAtNs, "call was answered")
		require.Equal(t, livekit.DisconnectReason_ROOM_CLOSED, ended.DisconnectReason, "the room close must be reported as the disconnect reason")
		require.NotNil(t, ended.CallStatusCode, "CallStatusCode must be set")
		require.Equal(t, livekit.SIPStatusCode_SIP_STATUS_OK, ended.CallStatusCode.Code, "sip status code must be recorded")
	})

	t.Run("DispatchDrop", func(t *testing.T) {
		initTest(t, nil)
		st.serviceTest.Handler.(*TestHandler).DispatchCallFunc = func(ctx context.Context, info *CallInfo) CallDispatch {
			return CallDispatch{Result: DispatchNoRuleDrop}
		}

		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()

		call := newTestCall(st.TestUA, false)
		req, localSDP, err := call.Invite(nil)
		require.NoError(t, err)
		call.SetLocalSDP(localSDP)

		tx, err := st.TestUA.Client.TransactionRequest(req)
		require.NoError(t, err)
		defer tx.Terminate()

		// Dispatch is evaluated after ringing starts, so the caller sees the
		// provisional responses and then silence: a dropped call gets no final
		// response.
		res100 := getResponseOrFailTimeout(t, ctx, tx)
		require.Equal(t, sip.StatusCode(100), res100.StatusCode, "should receive 100 Trying")
		res180 := getResponseOrFailTimeout(t, ctx, tx)
		require.Equal(t, sip.StatusCode(180), res180.StatusCode, "should receive 180 Ringing")
		expectNoResponse(t, tx)

		require.Eventually(t, func() bool {
			last := states.Last()
			return last != nil && last.EndedAtNs != 0
		}, 5*time.Second, 10*time.Millisecond, "the dropped call should be reported")

		ended := states.Last()
		require.Equal(t, livekit.SIPCallStatus_SCS_ERROR, ended.CallStatus)
		require.Zero(t, ended.StartedAtNs, "call was never answered")
		require.Nil(t, ended.CallStatusCode, "CallStatusCode must not be set")
	})

	t.Run("DispatchReject", func(t *testing.T) {
		initTest(t, nil)
		st.serviceTest.Handler.(*TestHandler).DispatchCallFunc = func(ctx context.Context, info *CallInfo) CallDispatch {
			return CallDispatch{Result: DispatchNoRuleReject}
		}

		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()

		call := newTestCall(st.TestUA, false)
		req, localSDP, err := call.Invite(nil)
		require.NoError(t, err)
		call.SetLocalSDP(localSDP)

		tx, err := st.TestUA.Client.TransactionRequest(req)
		require.NoError(t, err)
		defer tx.Terminate()

		res := getFinalResponseOrFail(t, ctx, tx)
		require.Equal(t, sip.StatusCode(404), res.StatusCode, "a call matching no dispatch rule should be rejected with 404")

		require.Eventually(t, func() bool {
			last := states.Last()
			return last != nil && last.EndedAtNs != 0
		}, 5*time.Second, 10*time.Millisecond, "the rejected call should be reported")

		ended := states.Last()
		require.Equal(t, livekit.SIPCallStatus_SCS_ERROR, ended.CallStatus)
		require.Zero(t, ended.StartedAtNs, "call was never answered")
		require.NotNil(t, ended.CallStatusCode, "CallStatusCode must be set")
		require.EqualValues(t, res.StatusCode, ended.CallStatusCode.Code, "the recorded status must be the one sent to the caller")
	})

	t.Run("DispatchUnavailable", func(t *testing.T) {
		initTest(t, nil)
		st.serviceTest.Handler.(*TestHandler).DispatchCallFunc = func(ctx context.Context, info *CallInfo) CallDispatch {
			return CallDispatch{Result: DispatchServiceUnavailable}
		}

		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()

		call := newTestCall(st.TestUA, false)
		req, localSDP, err := call.Invite(nil)
		require.NoError(t, err)
		call.SetLocalSDP(localSDP)

		tx, err := st.TestUA.Client.TransactionRequest(req)
		require.NoError(t, err)
		defer tx.Terminate()

		res := getFinalResponseOrFail(t, ctx, tx)
		require.Equal(t, sip.StatusCode(503), res.StatusCode, "a call whose dispatch evaluation failed should be rejected with 503")

		require.Eventually(t, func() bool {
			last := states.Last()
			return last != nil && last.EndedAtNs != 0
		}, 5*time.Second, 10*time.Millisecond, "the rejected call should be reported")

		ended := states.Last()
		require.Equal(t, livekit.SIPCallStatus_SCS_ERROR, ended.CallStatus)
		require.Zero(t, ended.StartedAtNs, "call was never answered")
		require.NotNil(t, ended.CallStatusCode, "CallStatusCode must be set")
		require.EqualValues(t, res.StatusCode, ended.CallStatusCode.Code, "the recorded status must be the one sent to the caller")
	})

	t.Run("UnexpectedDispatch", func(t *testing.T) {
		initTest(t, nil)
		st.serviceTest.Handler.(*TestHandler).DispatchCallFunc = func(ctx context.Context, info *CallInfo) CallDispatch {
			return CallDispatch{Result: DispatchResult(1337)}
		}

		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()

		call := newTestCall(st.TestUA, false)
		req, localSDP, err := call.Invite(nil)
		require.NoError(t, err)
		call.SetLocalSDP(localSDP)

		tx, err := st.TestUA.Client.TransactionRequest(req)
		require.NoError(t, err)
		defer tx.Terminate()

		res := getFinalResponseOrFail(t, ctx, tx)
		require.Equal(t, sip.StatusCode(501), res.StatusCode, "unknown dispatch result should result in 501")

		require.Eventually(t, func() bool {
			last := states.Last()
			return last != nil && last.EndedAtNs != 0
		}, 5*time.Second, 10*time.Millisecond, "the rejected call should be reported")

		ended := states.Last()
		require.Equal(t, livekit.SIPCallStatus_SCS_ERROR, ended.CallStatus)
		require.Zero(t, ended.StartedAtNs, "call was never answered")
		require.NotNil(t, ended.CallStatusCode, "CallStatusCode must be set")
		require.EqualValues(t, res.StatusCode, ended.CallStatusCode.Code, "the recorded status must be the one sent to the caller")
	})

	t.Run("LateOfferDisabled", func(t *testing.T) {
		initTest(t, nil)

		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()

		c := inviteWithoutOffer(t, st.serviceTest)
		res := getFinalResponseOrFail(t, ctx, c.tx)
		require.Equal(t, sip.StatusNotAcceptableHere, res.StatusCode, "offerless INVITE should be rejected when late offer is disabled")

		require.Eventually(t, func() bool {
			last := states.Last()
			return last != nil && last.EndedAtNs != 0
		}, 5*time.Second, 10*time.Millisecond, "the rejected call should be reported")

		ended := states.Last()
		require.Equal(t, livekit.SIPCallStatus_SCS_ERROR, ended.CallStatus)
		require.Zero(t, ended.StartedAtNs, "call was never answered")
		require.NotNil(t, ended.CallStatusCode, "CallStatusCode must be set")
		require.EqualValues(t, res.StatusCode, ended.CallStatusCode.Code, "the recorded status must be the one sent to the caller")
	})

	t.Run("MediaConfigError", func(t *testing.T) {
		initTest(t, nil)
		st.serviceTest.Handler.(*TestHandler).DispatchCallFunc = func(ctx context.Context, info *CallInfo) CallDispatch {
			return CallDispatch{
				Result: DispatchAccept,
				Room:   RoomConfig{RoomName: testRoomName},
				// newMediaConfig rejects this: no codecs are listed to select from.
				MediaConfig: &livekit.SIPMediaConfig{OnlyListedCodecs: true},
			}
		}

		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()

		call := newTestCall(st.TestUA, false)
		req, localSDP, err := call.Invite(nil)
		require.NoError(t, err)
		call.SetLocalSDP(localSDP)

		tx, err := st.TestUA.Client.TransactionRequest(req)
		require.NoError(t, err)
		defer tx.Terminate()

		res := getFinalResponseOrFail(t, ctx, tx)
		require.Equal(t, sip.StatusInternalServerError, res.StatusCode, "a call we cannot build a media config for should be rejected with 500")

		require.Eventually(t, func() bool {
			last := states.Last()
			return last != nil && last.EndedAtNs != 0
		}, 5*time.Second, 10*time.Millisecond, "the rejected call should be reported")

		ended := states.Last()
		require.Equal(t, livekit.SIPCallStatus_SCS_ERROR, ended.CallStatus)
		require.Zero(t, ended.StartedAtNs, "call was never answered")
		require.Equal(t, "no codecs specified", ended.Error, "the config error must be reported")
		require.NotNil(t, ended.CallStatusCode, "CallStatusCode must be set")
		require.EqualValues(t, res.StatusCode, ended.CallStatusCode.Code, "the recorded status must be the one sent to the caller")
	})

	t.Run("PublishTrackError", func(t *testing.T) {
		// errTestPublishFailed stands in for whatever makes publishing our track fail:
		// the room handle being gone, or the LiveKit publish itself erroring.
		var errTestPublishFailed = errors.New("test: cannot publish track")

		initTest(t, newTestRoomConfig(&testRoomConfig{inboundAudioErr: errTestPublishFailed}))

		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()

		call := newTestCall(st.TestUA, false)
		req, localSDP, err := call.Invite(nil)
		require.NoError(t, err)
		call.SetLocalSDP(localSDP)

		tx, err := st.TestUA.Client.TransactionRequest(req)
		require.NoError(t, err)
		defer tx.Terminate()

		// The INVITE was never answered, so the call is torn down with a final
		// response rather than a BYE.
		res := getFinalResponseOrFail(t, ctx, tx)
		require.Equal(t, sip.StatusBusyHere, res.StatusCode, "a call whose track could not be published should be rejected")

		require.Eventually(t, func() bool {
			last := states.Last()
			return last != nil && last.EndedAtNs != 0
		}, 5*time.Second, 10*time.Millisecond, "the failed call should be reported")

		ended := states.Last()
		require.Equal(t, livekit.SIPCallStatus_SCS_ERROR, ended.CallStatus)
		require.Zero(t, ended.StartedAtNs, "call was never answered")
		require.Contains(t, ended.Error, errTestPublishFailed.Error(), "the publish failure must be reported")
		require.NotNil(t, ended.CallStatusCode, "CallStatusCode must be set")
		require.EqualValues(t, res.StatusCode, ended.CallStatusCode.Code, "the recorded status must be the one sent to the caller")
	})

	// The room can close while the call joins it. Then the publish fails, and the
	// close reason decides the result: a removal of the room is a normal end, and
	// any other reason is a failed setup.
	for _, tc := range []struct {
		name       string
		reason     livekit.DisconnectReason
		wantStatus livekit.SIPCallStatus
		wantResult stats.TerminationResult
		wantTerm   string
	}{
		{"PublishTrackErrorRoomDeleted", livekit.DisconnectReason_ROOM_DELETED, livekit.SIPCallStatus_SCS_DISCONNECTED, stats.ResultSuccess, "removed"},
		{"PublishTrackErrorServerShutdown", livekit.DisconnectReason_SERVER_SHUTDOWN, livekit.SIPCallStatus_SCS_ERROR, stats.ResultServerError, "server-shutdown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var errTestPublishFailed = errors.New("test: connection closed")

			initTest(t, newTestRoomConfig(&testRoomConfig{
				inboundAudioErr:      errTestPublishFailed,
				closeReasonOnPublish: tc.reason,
			}))

			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()

			call := newTestCall(st.TestUA, false)
			req, localSDP, err := call.Invite(nil)
			require.NoError(t, err)
			call.SetLocalSDP(localSDP)

			tx, err := st.TestUA.Client.TransactionRequest(req)
			require.NoError(t, err)
			defer tx.Terminate()

			res := getFinalResponseOrFail(t, ctx, tx)
			require.GreaterOrEqual(t, int(res.StatusCode), 400, "the call was never answered")

			require.Eventually(t, func() bool {
				last := states.Last()
				return last != nil && last.EndedAtNs != 0
			}, 5*time.Second, 10*time.Millisecond, "the ended call should be reported")

			ended := states.Last()
			require.Equal(t, tc.reason, ended.DisconnectReason)
			require.Equal(t, tc.wantStatus, ended.CallStatus)
			if tc.wantStatus == livekit.SIPCallStatus_SCS_ERROR {
				require.Contains(t, ended.Error, errTestPublishFailed.Error(), "a failed setup must report its error")
			} else {
				require.Empty(t, ended.Error, "a removed room is not a failure")
			}

			i := slices.IndexFunc(states.Events(), func(ev SignalingEvent) bool { return ev.Type == EventCallEnded })
			require.NotEqual(t, -1, i, "the call end must be reported")
			ev := states.Events()[i]
			require.Equal(t, string(tc.wantResult), ev.Result)
			require.Equal(t, tc.wantTerm, ev.Reason)
		})
	}

	t.Run("HangupDuringAccept", func(t *testing.T) {
		// The BYE must land inside the bridge delay: restore it. Not parallel, so nothing else reads it meanwhile.
		defer func(d time.Duration) { audioBridgeMaxDelay = d }(audioBridgeMaxDelay)
		audioBridgeMaxDelay = time.Second
		initTest(t, nil)

		// CreateInboundCall returns once the 200 OK is in, which leaves the call
		// parked in waitMedia for up to audioBridgeMaxDelay: no RTP is ever sent.
		call, ic := st.CreateInboundCall(t)

		// The caller hangs up inside that window.
		resp := st.TestUA.TransactionRequest(t, call.NewRequest(sip.BYE), true)
		require.Equal(t, sip.StatusCode(200), resp.StatusCode, "BYE should be accepted")

		require.Eventually(t, func() bool {
			last := states.Last()
			return last != nil && last.EndedAtNs != 0
		}, 5*time.Second, 10*time.Millisecond, "the ended call should be reported")

		// Guard the window this test is about: had the BYE landed after media was
		// bridged, the call would have gone active and this would be a plain hangup.
		require.False(t, ic.started.IsBroken(), "call must not have gone active")
		for i, u := range states.Updates() {
			require.NotEqual(t, livekit.SIPCallStatus_SCS_ACTIVE, u.CallStatus, "update %d reported the call active", i)
		}

		ended := states.Last()
		require.Equal(t, livekit.SIPCallStatus_SCS_DISCONNECTED, ended.CallStatus)
		require.Zero(t, ended.StartedAtNs, "call never reached the active state")
		require.Equal(t, livekit.DisconnectReason_CLIENT_INITIATED, ended.DisconnectReason, "the caller hung up")
		require.NotNil(t, ended.CallStatusCode, "CallStatusCode must be set")
		require.Equal(t, livekit.SIPStatusCode_SIP_STATUS_OK, ended.CallStatusCode.Code, "the INVITE was answered, so the recorded status must be the 200 OK")
	})

	t.Run("AcceptError", func(t *testing.T) {
		initTest(t, newTestRoomConfig(&testRoomConfig{ringForever: true}))

		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()

		call := newTestCall(st.TestUA, false)
		req, localSDP, err := call.Invite(nil)
		require.NoError(t, err)
		call.SetLocalSDP(localSDP)

		tx, err := st.TestUA.Client.TransactionRequest(req)
		require.NoError(t, err)
		defer tx.Terminate()

		res100 := getResponseOrFailTimeout(t, ctx, tx)
		require.Equal(t, sip.StatusCode(100), res100.StatusCode, "should receive 100 Trying")
		res180 := getResponseOrFailTimeout(t, ctx, tx)
		require.Equal(t, sip.StatusCode(180), res180.StatusCode, "should receive 180 Ringing")
		remoteTag, ok := res180.To().Params.Get("tag")
		require.True(t, ok, "remote tag should be present")
		call.SetRemoteTag(LocalTag(remoteTag))

		st.Manager.cmu.RLock()
		ic, ok := st.Manager.byLocalTag[call.remoteTag]
		st.Manager.cmu.RUnlock()
		require.True(t, ok, "call should be registered")

		// Drop the INVITE transaction while the call is still ringing, as a BYE
		// arriving at that moment would. Accept then has nothing left to answer on.
		ic.cc.mu.Lock()
		ic.cc.drop()
		ic.cc.mu.Unlock()

		// Release the call into the accept path.
		ic.lkRoom.(*testRoom).simulateSubscribed()

		require.Eventually(t, func() bool {
			last := states.Last()
			return last != nil && last.EndedAtNs != 0
		}, 5*time.Second, 10*time.Millisecond, "the failed call should be reported")

		// There is no transaction left to answer on, so the caller is told nothing.
		expectNoResponse(t, tx)

		ended := states.Last()
		require.Equal(t, livekit.SIPCallStatus_SCS_ERROR, ended.CallStatus)
		require.Zero(t, ended.StartedAtNs, "call was never answered")
		require.Contains(t, ended.Error, "call already rejected", "the accept failure must be reported")
		require.Nil(t, ended.CallStatusCode, "CallStatusCode must not be set (call dropped without sending final status)")
	})

	t.Run("AnswerRetransmitError", func(t *testing.T) {
		initTest(t, newTestRoomConfig(&testRoomConfig{ringForever: true}))

		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()

		call := newTestCall(st.TestUA, false)
		req, localSDP, err := call.Invite(nil)
		require.NoError(t, err)
		call.SetLocalSDP(localSDP)

		tx, err := st.TestUA.Client.TransactionRequest(req)
		require.NoError(t, err)
		defer tx.Terminate()

		res100 := getResponseOrFailTimeout(t, ctx, tx)
		require.Equal(t, sip.StatusCode(100), res100.StatusCode, "should receive 100 Trying")
		res180 := getResponseOrFailTimeout(t, ctx, tx)
		require.Equal(t, sip.StatusCode(180), res180.StatusCode, "should receive 180 Ringing")
		remoteTag, ok := res180.To().Params.Get("tag")
		require.True(t, ok, "remote tag should be present")
		call.SetRemoteTag(LocalTag(remoteTag))

		st.Manager.cmu.RLock()
		ic, ok := st.Manager.byLocalTag[call.remoteTag]
		st.Manager.cmu.RUnlock()
		require.True(t, ok, "call should be registered")

		// Let the answer reach the caller, then break the transport under the
		// retransmission that follows while the server waits for the ACK.
		ic.cc.mu.Lock()
		ic.cc.inviteTx = &failingRetransmitTx{ServerTransaction: ic.cc.inviteTx}
		ic.cc.mu.Unlock()

		// Release the call into the accept path.
		ic.lkRoom.(*testRoom).simulateSubscribed()

		// The caller is answered, and never ACKs, so the server retransmits the
		// 200 OK and that write is the one that fails.
		res200 := getFinalResponseOrFail(t, ctx, tx)
		require.Equal(t, sip.StatusCode(200), res200.StatusCode, "caller should receive the answer")

		require.Eventually(t, func() bool {
			last := states.Last()
			return last != nil && last.EndedAtNs != 0
		}, 5*time.Second, 10*time.Millisecond, "the failed call should be reported")

		require.False(t, ic.cc.GotACK(), "server received unexpected ACK")

		ended := states.Last()
		require.NotNil(t, ended.CallStatusCode, "CallStatusCode must be set")
		require.Equal(t, livekit.SIPStatusCode_SIP_STATUS_OK, ended.CallStatusCode.Code,
			"the caller received the 200 OK, so that is the status the record must carry")
	})

	for _, tc := range []struct {
		name     string
		override livekit.SIPStatusCode
		exp      sip.StatusCode
	}{
		{"RingingTimeoutDefault", livekit.SIPStatusCode_SIP_STATUS_UNKNOWN, sip.StatusBusyHere},
		{"RingingTimeoutOverride", livekit.SIPStatusCode_SIP_STATUS_TEMPORARILY_UNAVAILABLE, sip.StatusTemporarilyUnavailable},
		{"RingingTimeoutOverride1xx", livekit.SIPStatusCode_SIP_STATUS_RINGING, sip.StatusBusyHere},
	} {
		t.Run(tc.name, func(t *testing.T) {
			initTest(t, newTestRoomConfig(&testRoomConfig{ringForever: true}))
			st.serviceTest.Handler.(*TestHandler).DispatchCallFunc = func(ctx context.Context, info *CallInfo) CallDispatch {
				return CallDispatch{
					Result:               DispatchAccept,
					Room:                 RoomConfig{RoomName: testRoomName},
					RingingTimeout:       100 * time.Millisecond,
					RingingTimeoutStatus: tc.override,
				}
			}

			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()

			call := newTestCall(st.TestUA, false)
			req, localSDP, err := call.Invite(nil)
			require.NoError(t, err)
			call.SetLocalSDP(localSDP)

			tx, err := st.TestUA.Client.TransactionRequest(req)
			require.NoError(t, err)
			defer tx.Terminate()

			res := getFinalResponseOrFail(t, ctx, tx)
			require.Equal(t, tc.exp, res.StatusCode)

			require.Eventually(t, func() bool {
				last := states.Last()
				return last != nil && last.EndedAtNs != 0
			}, 5*time.Second, 10*time.Millisecond, "the timed out call should be reported")

			ended := states.Last()
			require.NotNil(t, ended.CallStatusCode, "CallStatusCode must be set")
			require.EqualValues(t, tc.exp, ended.CallStatusCode.Code)
		})
	}
}

// Inbound calls set the provider after the join timer starts.
func TestInboundProviderLabel(t *testing.T) {
	joinMetric := "livekit_sip_dur_join_sec"
	labels := map[string]string{"dir": "in", "provider": "internal/xyz_carrier"}
	before := gatherHistogramCount(t, joinMetric, labels)

	mon := newTestCallMonitor(t)
	done := mon.JoinDur()
	mon.SetProvider("internal/xyz_carrier")
	done()

	require.Equal(t, before+1, gatherHistogramCount(t, joinMetric, labels))
}

func overTCP(req *sip.Request, _ *sip.Response) {
	req.SetTransport("TCP")
}

func withContact(u sip.Uri) createCallTestOption {
	return func(req *sip.Request, _ *sip.Response) {
		req.RemoveHeader("Contact")
		req.AppendHeader(&sip.ContactHeader{Address: u})
	}
}

func inviteConnOpen(ic *inboundCall) bool {
	ic.cc.mu.RLock()
	defer ic.cc.mu.RUnlock()
	return ic.cc.inviteConnOpen()
}

func expectBye(t *testing.T, byes <-chan *sipUARequest, status sip.StatusCode, reason string) *sip.Request {
	t.Helper()
	select {
	case msg := <-byes:
		require.NoError(t, msg.tx.Respond(sip.NewResponseFromRequest(msg.req, status, reason, nil)))
		return msg.req
	case <-time.After(5 * time.Second):
		t.Fatal("no BYE from server")
		return nil
	}
}

func closeAndExpectBye(t *testing.T, call *sipUADialogTest, ic *inboundCall) {
	t.Helper()
	byes := call.RegisterRequestChannel("BYE")
	require.NoError(t, ic.Close())
	expectBye(t, byes, 200, "OK")
}

func TestInboundByeOverInviteConnection(t *testing.T) {
	st := NewServiceTest(t, nil)

	t.Run("unreachable Contact", func(t *testing.T) {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		contact := sip.Uri{Scheme: "sip", Host: "127.0.0.1", Port: l.Addr().(*net.TCPAddr).Port}
		require.NoError(t, l.Close())

		call, ic := st.CreateInboundCall(t, overTCP, withContact(contact))
		closeAndExpectBye(t, call, ic)
	})

	t.Run("peer closed the INVITE connection", func(t *testing.T) {
		call, ic := st.CreateInboundCall(t, overTCP)
		conn, err := st.TestUA.UA.TransportLayer().GetConnection("tcp", st.Address())
		require.NoError(t, err)
		require.NoError(t, conn.Close())
		require.Eventually(t, func() bool { return !inviteConnOpen(ic) }, 2*time.Second, 10*time.Millisecond)
		closeAndExpectBye(t, call, ic)
	})

	t.Run("rejected on the INVITE connection", func(t *testing.T) {
		call, ic := st.CreateInboundCall(t, overTCP)
		byes := call.RegisterRequestChannel("BYE")
		require.NoError(t, ic.Close())
		first := expectBye(t, byes, 404, "Not Found")
		second := expectBye(t, byes, 200, "OK")
		require.NotEqual(t, first.Source(), second.Source())
		require.Greater(t, second.CSeq().SeqNo, first.CSeq().SeqNo)
	})

	t.Run("UDP", func(t *testing.T) {
		_, ic := st.CreateInboundCall(t)
		require.False(t, inviteConnOpen(ic))
	})
}

func TestInboundCallController(t *testing.T) {
	st, processed := newServiceTestWithProcessor(t)
	call, ic := st.CreateInboundCall(t)
	room, media := lookupCall(t, st, call)

	requireCallControllerProjectID(t, st, string(call.remoteTag), testCallProjectID)
	requireCallControllerMedia(t, st, string(call.remoteTag), room, media, processed)
	requireCallControllerEnded(t, st, string(call.remoteTag), func() {
		// Wait for the BYE, so the test UA is idle when cleanup closes it.
		closeAndExpectBye(t, call, ic)
	})
}

// A PIN call takes its project from the dispatch that accepts the PIN.
func TestInboundCallControllerPINProjectID(t *testing.T) {
	t.Parallel()
	st := NewServiceTest(t, nil)
	st.Handler.(*TestHandler).DispatchCallFunc = func(_ context.Context, info *CallInfo) CallDispatch {
		if info.Pin == "" {
			return CallDispatch{Result: DispatchRequestPin}
		}
		identity := "test-participant-" + info.Call.SipCallId
		return CallDispatch{
			Result:    DispatchAccept,
			ProjectID: testCallProjectID,
			Room: RoomConfig{
				RoomName:    "test-room",
				Participant: ParticipantConfig{Identity: identity, Name: identity},
			},
		}
	}
	call, ic := st.CreateInboundCall(t) // the 200 OK comes before the PIN prompt
	requireCallControllerProjectID(t, st, string(call.remoteTag), "")

	for _, d := range []byte{'1', '2', '#'} {
		ic.dtmf <- dtmf.Event{Digit: d}
	}
	require.Eventually(t, ic.started.IsBroken, 10*time.Second, 10*time.Millisecond)
	requireCallControllerProjectID(t, st, string(call.remoteTag), testCallProjectID)
}

// A ringing call has negotiated its SDP, but is not answered: TelephoneEvents
// must not report it until the 200 OK.
func TestInboundCallControllerRinging(t *testing.T) {
	states := &recordingStateHandler{}
	st := NewServiceTest(t, &serviceTestConfig{
		GetRoom:         newTestRoomConfig(&testRoomConfig{ringForever: true}),
		GetStateHandler: states.GetStateHandler(),
	})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	tx := sendInvite(t, st)
	require.Equal(t, sip.StatusCode(100), getResponseOrFailTimeout(t, ctx, tx).StatusCode)
	res180 := getResponseOrFailTimeout(t, ctx, tx)
	require.Equal(t, sip.StatusCode(180), res180.StatusCode)
	callID, ok := res180.To().Params.Get("tag")
	require.True(t, ok)
	// The room is joined after the SDP is negotiated, and the call keeps ringing.
	require.Eventually(t, func() bool {
		last := states.Last()
		return last != nil && last.RoomId != ""
	}, 5*time.Second, 10*time.Millisecond)

	require.NoError(t, st.Manager.UpdateCall(callID, func(c CallController) error {
		require.NotNil(t, c.(*callControlLocked).c.media().NegotiatedAudio(), "the SDP should be negotiated")
		enabled, ok := c.TelephoneEvents()
		require.False(t, ok, "a ringing call is not answered")
		require.False(t, enabled)
		return nil
	}))

	require.NoError(t, tx.Cancel())
	require.Equal(t, sip.StatusCode(487), getFinalResponseOrFail(t, ctx, tx).StatusCode)
}

// newInbound must not mutate the incoming INVITE's To header in-place because
// sipgo's ServerTx concurrently reads tx.Origin (via sip.NewResponseFromRequest)
// when firing automatic 100 Trying responses.
func TestInboundToHeaderDataRace(t *testing.T) {
	st := NewServiceTest(t, nil)

	req := sip.NewRequest(sip.INVITE, sip.Uri{User: "+15550100000", Host: "127.0.0.1", Port: 5060})
	fromParams := sip.NewParams()
	fromParams.Add("tag", "remote-tag-123")
	req.AppendHeader(&sip.FromHeader{
		Address: sip.Uri{User: "caller", Host: "127.0.0.1"},
		Params:  fromParams,
	})
	req.AppendHeader(&sip.ToHeader{
		Address: sip.Uri{User: "+15550100000", Host: "127.0.0.1"},
	})
	callID := sip.CallIDHeader("race-test-call-id")
	req.AppendHeader(&callID)
	req.SetTransport("UDP")

	start := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		<-start
		for range 200 {
			_ = sip.NewResponseFromRequest(req, sip.StatusTrying, "Trying", nil)
		}
	}()

	close(start)
	call, err := st.Manager.newInbound(req, nil, netip.MustParseAddrPort("127.0.0.1:5060"), time.Now())
	<-done

	require.NoError(t, err)
	require.NotNil(t, call)
	_, mutated := req.To().Params.Get("tag")
	require.False(t, mutated, "newInbound must not mutate the original INVITE To header")
	clonedTag, hasClonedTag := call.invite.To().Params.Get("tag")
	require.True(t, hasClonedTag, "cloned invite must carry local To tag for subsequent responses")
	require.Equal(t, string(call.id), clonedTag)
}

func TestInboundProxyAuthChallengePreservesToTag(t *testing.T) {
	ctx := t.Context()
	st := NewServiceTest(t, nil)

	var capturedCallID string
	st.Handler.(*TestHandler).GetAuthCredentialsFunc = func(_ context.Context, call *rpc.SIPCall) (AuthInfo, error) {
		capturedCallID = call.LkCallId
		return AuthInfo{
			Result: AuthPassword,
			Auth:   InboundAuth{Username: "user", Password: "secret"},
		}, nil
	}

	call := newTestCall(st.TestUA, false)
	req, localSDP, err := call.Invite(nil)
	require.NoError(t, err)
	call.SetLocalSDP(localSDP)

	tx, err := st.TestUA.Client.TransactionRequest(req)
	require.NoError(t, err)
	t.Cleanup(tx.Terminate)

	res := getFinalResponseOrFail(t, ctx, tx)
	require.Equal(t, sip.StatusCode(sip.StatusProxyAuthRequired), res.StatusCode)
	require.NotEmpty(t, capturedCallID)

	toTag, ok := res.To().Params.Get("tag")
	require.True(t, ok, "407 response must include local To tag")
	require.Equal(t, capturedCallID, toTag, "407 To tag must match provisional call ID")

	fromTag, ok := req.From().Params.Get("tag")
	require.True(t, ok)
	st.Manager.cmu.Lock()
	storedID, found := st.Manager.provisionalInvites.Get([2]string{req.CallID().Value(), fromTag})
	st.Manager.cmu.Unlock()
	require.True(t, found)
	require.Equal(t, LocalTag(toTag), storedID)
}
