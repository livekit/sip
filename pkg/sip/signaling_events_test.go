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
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/livekit/media-sdk/dtmf"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
	"github.com/livekit/protocol/rpc"
	"github.com/livekit/psrpc"
	"github.com/livekit/sipgo/sip"

	"github.com/livekit/sip/pkg/stats"
)

func TestCallStateEmitSignalingEvent(t *testing.T) {
	h := &recordingStateHandler{}
	st := NewCallState(h, &livekit.SIPCallInfo{CallId: "SCL_test", SipCallId: "sip-id", TrunkId: "ST_test"})
	t0 := time.Now()
	st.EmitSignalingEvent(SignalingEvent{Type: EventInviteReceived, Time: t0})
	st.EmitSignalingEvent(SignalingEvent{Type: EventTryingSent}) // no time: dropped
	st.Update(func(info *livekit.SIPCallInfo) { info.RoomId = "RM_test" })
	st.EmitSignalingEvent(SignalingEvent{Type: EventRoomJoined, Time: t0})

	evs := h.Events()
	require.Equal(t, []SignalingEventType{EventInviteReceived, EventRoomJoined}, h.EventTypes())
	require.Equal(t, t0, evs[0].Time)
	require.Equal(t, "SCL_test", evs[0].CallID)
	require.Equal(t, "ST_test", evs[0].TrunkID)
	require.Empty(t, evs[0].RoomID, "room is unknown before it is joined")
	require.Equal(t, "RM_test", evs[1].RoomID)
}

func TestCallStateEmitSignalingEventIgnored(t *testing.T) {
	ev := SignalingEvent{Type: EventCallEnded, Time: time.Now()}
	require.NotPanics(t, func() {
		NewCallState(NewRPCStateHandler(nil), nil).EmitSignalingEvent(ev) // handler without event support
		(*CallState)(nil).EmitSignalingEvent(ev)
	})
}

// waitCallEnded waits for EventCallEnded and returns all events ordered by
// Time, the order consumers use. Emission order differs: some events are
// emitted after they happen, and some after EventCallEnded (e.g. a CANCEL is
// reported only once the call goroutine was signalled).
func waitCallEnded(t *testing.T, h *recordingStateHandler) []SignalingEvent {
	t.Helper()
	require.Eventually(t, func() bool {
		return slices.Contains(h.EventTypes(), EventCallEnded)
	}, 5*time.Second, 10*time.Millisecond, "call end should be reported")
	return eventsByTime(h)
}

// waitEventTypes waits until the call's events, ordered by Time, have exactly
// the types in want, and returns them.
func waitEventTypes(t *testing.T, h *recordingStateHandler, want []SignalingEventType) []SignalingEvent {
	t.Helper()
	var got []SignalingEventType
	if !assert.Eventually(t, func() bool {
		got = eventTypes(eventsByTime(h))
		return slices.Equal(got, want)
	}, 5*time.Second, 10*time.Millisecond) {
		require.Equal(t, want, got, "events by time")
	}
	return eventsByTime(h)
}

// eventsByTime returns the recorded events ordered by Time.
func eventsByTime(h *recordingStateHandler) []SignalingEvent {
	evs := h.Events()
	slices.SortStableFunc(evs, func(a, b SignalingEvent) int { return a.Time.Compare(b.Time) })
	return evs
}

// eventTypes lists the types of evs, in order.
func eventTypes(evs []SignalingEvent) []SignalingEventType {
	types := make([]SignalingEventType, len(evs))
	for i, ev := range evs {
		types[i] = ev.Type
	}
	return types
}

// eventOf returns the first event of type typ.
func eventOf(t *testing.T, evs []SignalingEvent, typ SignalingEventType) SignalingEvent {
	t.Helper()
	i := slices.IndexFunc(evs, func(ev SignalingEvent) bool { return ev.Type == typ })
	require.GreaterOrEqual(t, i, 0, "no %s event", typ)
	return evs[i]
}

// sendInvite sends an INVITE and returns its client transaction.
func sendInvite(t *testing.T, st *serviceTest) sip.ClientTransaction {
	t.Helper()
	call := newTestCall(st.TestUA, false)
	req, localSDP, err := call.Invite(nil)
	require.NoError(t, err)
	call.SetLocalSDP(localSDP)
	tx, err := st.TestUA.Client.TransactionRequest(req)
	require.NoError(t, err)
	t.Cleanup(tx.Terminate)
	return tx
}

func TestInboundSignalingEventsAnswered(t *testing.T) {
	h := &recordingStateHandler{}
	st := NewServiceTest(t, &serviceTestConfig{GetStateHandler: h.GetStateHandler()})
	call, ic := st.CreateInboundCall(t)
	require.Eventually(t, ic.started.IsBroken, 5*time.Second, 10*time.Millisecond)
	st.TestUA.TransactionRequest(t, call.NewRequest(sip.BYE), true)

	evs := waitEventTypes(t, h, []SignalingEventType{
		EventInviteReceived, EventTryingSent, EventInviteAuthorized, EventRingingSent, EventCallDispatched,
		EventRoomJoined, EventAnsweredSent, EventAckReceived, EventByeReceived, EventCallEnded,
	})
	require.Equal(t, ic.sigTs.InviteTime, evs[0].Time, "INVITE keeps its arrival time")

	auth := eventOf(t, evs, EventInviteAuthorized)
	require.Equal(t, "accept", auth.Result)
	require.NotZero(t, auth.Duration)
	disp := eventOf(t, evs, EventCallDispatched)
	require.Equal(t, "accept", disp.Result)
	require.NotZero(t, disp.Duration)

	joined := eventOf(t, evs, EventRoomJoined)
	require.Equal(t, testRoomSID, joined.RoomID)
	require.Equal(t, "test-participant-id", joined.ParticipantID)
	require.False(t, eventOf(t, evs, EventAnsweredSent).Time.After(ic.sigTs.AcceptTime), "200 OK is sent before Accept returns")

	ended := eventOf(t, evs, EventCallEnded)
	require.Equal(t, string(stats.ResultSuccess), ended.Result)
	require.Equal(t, "hangup", ended.Reason)
}

// TestInboundSignalingEventsRemoteAudio: the caller's first loud frame that
// reaches the room gives EventRemoteAudioReceived, once.
func TestInboundSignalingEventsRemoteAudio(t *testing.T) {
	h := &recordingStateHandler{}
	st := NewServiceTest(t, &serviceTestConfig{GetStateHandler: h.GetStateHandler()})
	call, ic := st.CreateInboundCall(t)
	require.Eventually(t, ic.started.IsBroken, 5*time.Second, 10*time.Millisecond)

	mp, ok := ic.media.(*mediaPort)
	require.True(t, ok)
	w := mp.audioIn.Get()
	require.NotNil(t, w)
	require.Contains(t, w.String(), "RemoteAudioDetector")
	require.NoError(t, w.WriteSample(audioFrame(quietLevel)))
	require.NoError(t, w.WriteSample(audioFrame(loudLevel)))
	require.NoError(t, w.WriteSample(audioFrame(loudLevel)))
	st.TestUA.TransactionRequest(t, call.NewRequest(sip.BYE), true)

	waitEventTypes(t, h, []SignalingEventType{
		EventInviteReceived, EventTryingSent, EventInviteAuthorized, EventRingingSent, EventCallDispatched,
		EventRoomJoined, EventAnsweredSent, EventAckReceived, EventRemoteAudioReceived, EventByeReceived, EventCallEnded,
	})
}

func TestInboundSignalingEventsLiveKitHangsUp(t *testing.T) {
	h := &recordingStateHandler{}
	st := NewServiceTest(t, &serviceTestConfig{GetStateHandler: h.GetStateHandler()})
	call, ic := st.CreateInboundCall(t)
	byes := call.RegisterRequestChannel(string(sip.BYE))
	t.Cleanup(func() { call.UnregisterRequestChannel(string(sip.BYE)) })
	require.Eventually(t, ic.started.IsBroken, 5*time.Second, 10*time.Millisecond)
	require.NoError(t, ic.EndCall(t.Context(), nil))
	select {
	case msg := <-byes:
		require.NoError(t, msg.tx.Respond(sip.NewResponseFromRequest(msg.req, sip.StatusOK, "OK", nil)))
	case <-time.After(5 * time.Second):
		t.Fatal("no BYE from the server")
	}

	evs := waitCallEnded(t, h)
	types := eventTypes(evs)
	// The call ends when we decide to end it, before the BYE goes out.
	require.Equal(t, []SignalingEventType{EventCallEnded, EventByeSent}, types[len(types)-2:])
	bye := eventOf(t, evs, EventByeSent)
	require.Equal(t, "ok", bye.Result)
	require.Equal(t, 200, bye.StatusCode)
	require.NotZero(t, bye.Duration)
}

func TestInboundSignalingEventsCancelledWhileRinging(t *testing.T) {
	h := &recordingStateHandler{}
	st := NewServiceTest(t, &serviceTestConfig{
		GetRoom:         newTestRoomConfig(&testRoomConfig{ringForever: true}),
		GetStateHandler: h.GetStateHandler(),
	})
	tx := sendInvite(t, st)
	require.Eventually(t, func() bool {
		types := h.EventTypes()
		return len(types) > 0 && types[len(types)-1] == EventRoomJoined
	}, 5*time.Second, 10*time.Millisecond)
	require.NoError(t, tx.Cancel())

	evs := waitEventTypes(t, h, []SignalingEventType{
		EventInviteReceived, EventTryingSent, EventInviteAuthorized, EventRingingSent, EventCallDispatched,
		EventRoomJoined, EventCancelReceived, EventCallEnded, EventRejected,
	})
	require.Equal(t, 487, eventOf(t, evs, EventRejected).StatusCode)
	ended := eventOf(t, evs, EventCallEnded)
	require.Equal(t, 487, ended.StatusCode)
	require.Equal(t, "cancelled", ended.Reason)
	require.Equal(t, testRoomSID, ended.RoomID)
}

// INVITEs rejected before a call is set up still get a call.ended, classified
// like the termination metrics.
func TestInboundSignalingEventsRejected(t *testing.T) {
	for _, tc := range []struct {
		name       string
		auth       func(context.Context, *rpc.SIPCall) (AuthInfo, error)
		authResult string
		status     int
		term       stats.Termination
		snapshot   bool // whether call info is flushed upstream
	}{
		{
			name:       "no trunk",
			auth:       func(context.Context, *rpc.SIPCall) (AuthInfo, error) { return AuthInfo{Result: AuthNotFound}, nil },
			authResult: "not-found",
			status:     404,
			term:       stats.ClientError("no-rule"),
			snapshot:   true,
		},
		{
			// No call info: it would add RPCs to a backend that is already failing.
			name:       "auth lookup failed",
			auth:       func(context.Context, *rpc.SIPCall) (AuthInfo, error) { return AuthInfo{}, errors.New("unavailable") },
			authResult: "error",
			status:     503,
			term:       stats.ServerError("auth-error"),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &recordingStateHandler{}
			st := NewServiceTest(t, &serviceTestConfig{GetStateHandler: h.GetStateHandler()})
			st.Handler.(*TestHandler).GetAuthCredentialsFunc = tc.auth
			sendInvite(t, st)

			evs := waitEventTypes(t, h, []SignalingEventType{
				EventInviteReceived, EventTryingSent, EventInviteAuthorized, EventRejected, EventCallEnded,
			})
			auth := eventOf(t, evs, EventInviteAuthorized)
			require.Equal(t, tc.authResult, auth.Result)
			require.NotZero(t, auth.Duration)
			require.Equal(t, tc.status, eventOf(t, evs, EventRejected).StatusCode)
			ended := eventOf(t, evs, EventCallEnded)
			require.Equal(t, tc.status, ended.StatusCode)
			require.Equal(t, string(tc.term.Result), ended.Result)
			require.Equal(t, tc.term.Reason, ended.Reason)
			require.Equal(t, tc.snapshot, h.Last() != nil)
		})
	}
}

func TestByeOutcome(t *testing.T) {
	req := sip.NewRequest(sip.BYE, sip.Uri{Host: "example.com"})
	for _, tc := range []struct {
		name string
		res  *sip.Response
		err  error
		want string
	}{
		{name: "200", res: sip.NewResponseFromRequest(req, sip.StatusOK, "OK", nil), want: "ok"},
		{name: "481", res: sip.NewResponseFromRequest(req, sip.StatusCallTransactionDoesNotExists, "", nil), want: "error"},
		{name: "no response", err: psrpc.NewError(psrpc.Canceled, transactionTimeoutError{}), want: "timeout"},
		{name: "deadline", err: psrpc.NewError(psrpc.Canceled, ErrSIPRequestTimeout), want: "timeout"},
		{name: "not sent", err: errors.New("no route"), want: "error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, byeOutcome(tc.res, tc.err))
		})
	}
}

func TestReferOutcome(t *testing.T) {
	req := sip.NewRequest(sip.REFER, sip.Uri{Host: "example.com"})
	rejected := sip.NewResponseFromRequest(req, sip.StatusForbidden, "", nil)
	for _, tc := range []struct {
		name string
		res  *sip.Response
		err  error
		want string
	}{
		// sendRefer returns no error for a 200 or 202, and an error with the
		// response for any other final response.
		{name: "202", res: sip.NewResponseFromRequest(req, 202, "Accepted", nil), want: "accepted"},
		{name: "403", res: rejected, err: &livekit.SIPStatus{Code: livekit.SIPStatusCode_SIP_STATUS_FORBIDDEN}, want: "rejected"},
		{name: "no response", err: psrpc.NewError(psrpc.Canceled, transactionTimeoutError{}), want: "timeout"},
		{name: "deadline", err: psrpc.NewError(psrpc.Canceled, ErrSIPRequestTimeout), want: "timeout"},
		{name: "not sent", err: errors.New("no route"), want: "error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, referOutcome(tc.res, tc.err))
		})
	}
}

func TestTransferEndedEvent(t *testing.T) {
	start := time.Now()
	end := start.Add(2 * time.Second)
	for _, tc := range []struct {
		name   string
		err    error
		result string
		reason string
		status int
	}{
		{name: "success", result: "success", reason: "completed"},
		{name: "rejected", err: &livekit.SIPStatus{Code: livekit.SIPStatusCode_SIP_STATUS_BUSY_HERE}, result: "failed", reason: "rejected", status: 486},
		{name: "call ended", err: psrpc.NewError(psrpc.Aborted, errTransferCallEnded), result: "failed", reason: "call-ended"},
		{name: "subscription terminated", err: psrpc.NewErrorf(psrpc.UpstreamServerError, "%w", errReferSubscriptionTerminated), result: "failed", reason: "subscription-terminated"},
		{name: "ringing timeout", err: psrpc.NewErrorf(psrpc.Canceled, "refer canceled: %w", context.DeadlineExceeded), result: "failed", reason: "ringing-timeout"},
		{name: "other", err: errors.New("media port not found"), result: "failed", reason: "unspecified"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ev := transferEndedEvent(end, start, tc.err)
			require.Equal(t, EventTransferEnded, ev.Type)
			require.Equal(t, end, ev.Time)
			require.Equal(t, tc.result, ev.Result)
			require.Equal(t, tc.reason, ev.Reason)
			require.Equal(t, tc.status, ev.StatusCode)
			require.Equal(t, 2*time.Second, ev.Duration)
		})
	}
}

func TestCallStateTransferEvents(t *testing.T) {
	h := &recordingStateHandler{}
	st := NewCallState(h, &livekit.SIPCallInfo{CallId: "SCL_test"})

	first := st.StartTransfer("tel:+15550000001")
	st.EmitSignalingEvent(SignalingEvent{Type: EventReferSent, Time: time.Now()})
	st.EndTransfer(first, &livekit.SIPStatus{Code: livekit.SIPStatusCode_SIP_STATUS_FORBIDDEN})
	// A NOTIFY after the transfer ended still gets its ID.
	st.EmitSignalingEvent(SignalingEvent{Type: EventReferNotifyReceived, Time: time.Now()})

	second := st.StartTransfer("tel:+15550000002")
	st.EmitSignalingEvent(SignalingEvent{Type: EventByeReceived, Time: time.Now()})
	st.EndTransfer(second, nil)
	st.EndTransfer("unknown", nil) // ignored

	evs := h.Events()
	require.Equal(t, []SignalingEventType{
		EventTransferRequested, EventReferSent, EventTransferEnded, EventReferNotifyReceived,
		EventTransferRequested, EventByeReceived, EventTransferEnded,
	}, eventTypes(evs))
	require.NotEqual(t, first, second)
	for i, want := range []string{first, first, first, first, second, "", second} {
		require.Equal(t, want, evs[i].TransferID, "event %d (%s)", i, evs[i].Type)
		require.Equal(t, "SCL_test", evs[i].CallID)
	}
	require.Equal(t, "failed", evs[2].Result)
	require.Equal(t, "rejected", evs[2].Reason)
	require.Equal(t, 403, evs[2].StatusCode)
	require.Equal(t, "success", evs[6].Result)
	require.Equal(t, "completed", evs[6].Reason)
	require.False(t, evs[6].Time.Before(evs[4].Time))
}

func TestReasonCause(t *testing.T) {
	require.Empty(t, reasonCause(ReasonHeader{}))
	// The free text is left out: the remote side controls it.
	require.Equal(t, "Q.850;cause=16", reasonCause(ReasonHeader{Type: "Q.850", Cause: 16, Text: "Normal call clearing"}))
}

// A PIN call is dispatched twice: once to learn a PIN is needed, and again
// with the PIN the caller entered. Each dispatch event reports its own rule.
func TestInboundSignalingEventsPIN(t *testing.T) {
	for _, tc := range []struct {
		name     string
		accept   bool   // the PIN is right
		wantRule string // rule of the second dispatch event
	}{
		{name: "right PIN", accept: true, wantRule: "SDR_pin"},
		{name: "wrong PIN", accept: false, wantRule: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &recordingStateHandler{}
			st := NewServiceTest(t, &serviceTestConfig{GetStateHandler: h.GetStateHandler()})
			st.Handler.(*TestHandler).DispatchCallFunc = func(_ context.Context, info *CallInfo) CallDispatch {
				if info.Pin == "" {
					return CallDispatch{Result: DispatchRequestPin, DispatchRuleID: "SDR_pin"}
				}
				if !tc.accept {
					return CallDispatch{Result: DispatchNoRuleReject}
				}
				identity := "test-participant-" + info.Call.SipCallId
				return CallDispatch{
					Result:         DispatchAccept,
					DispatchRuleID: "SDR_pin",
					Room: RoomConfig{
						RoomName:    "test-room",
						Participant: ParticipantConfig{Identity: identity, Name: identity},
					},
				}
			}
			call, ic := st.CreateInboundCall(t) // the 200 OK comes before the PIN prompt
			byes := call.RegisterRequestChannel(string(sip.BYE))
			t.Cleanup(func() { call.UnregisterRequestChannel(string(sip.BYE)) })
			for _, d := range []byte{'1', '2', '#'} {
				ic.dtmf <- dtmf.Event{Digit: d}
			}
			if tc.accept {
				require.Eventually(t, ic.started.IsBroken, 10*time.Second, 10*time.Millisecond)
				st.TestUA.TransactionRequest(t, call.NewRequest(sip.BYE), true)
			} else {
				// The call was answered for the prompt, so the server hangs up with a BYE.
				select {
				case msg := <-byes:
					require.NoError(t, msg.tx.Respond(sip.NewResponseFromRequest(msg.req, sip.StatusOK, "OK", nil)))
				case <-time.After(10 * time.Second):
					t.Fatal("no BYE from the server")
				}
			}

			evs := waitCallEnded(t, h)
			var disps []SignalingEvent
			for _, ev := range evs {
				if ev.Type == EventCallDispatched {
					disps = append(disps, ev)
				}
			}
			require.Len(t, disps, 2)
			require.Equal(t, "request-pin", disps[0].Result)
			require.False(t, disps[0].WithPIN)
			require.Equal(t, "SDR_pin", disps[0].DispatchRuleID)
			require.True(t, disps[1].WithPIN)
			require.NotZero(t, disps[1].Duration)
			require.Equal(t, tc.wantRule, disps[1].DispatchRuleID, "the first lookup's rule must not be inherited")
		})
	}
}

// Bad digest credentials get a 401, which handleInviteAuth sends itself.
func TestInboundSignalingEventsBadCredentials(t *testing.T) {
	h := &recordingStateHandler{}
	st := NewServiceTest(t, &serviceTestConfig{GetStateHandler: h.GetStateHandler()})
	st.Handler.(*TestHandler).GetAuthCredentialsFunc = func(context.Context, *rpc.SIPCall) (AuthInfo, error) {
		return AuthInfo{Result: AuthPassword, Auth: InboundAuth{Username: "user", Password: "secret"}}, nil
	}
	call := newTestCall(st.TestUA, false)
	req, localSDP, err := call.Invite(nil)
	require.NoError(t, err)
	call.SetLocalSDP(localSDP)
	req.AppendHeader(sip.NewHeader("Proxy-Authorization",
		`Digest username="wrong", realm="livekit", nonce="n", uri="sip:test@example.com", response="r"`))
	tx, err := st.TestUA.Client.TransactionRequest(req)
	require.NoError(t, err)
	t.Cleanup(tx.Terminate)

	evs := waitEventTypes(t, h, []SignalingEventType{
		EventInviteReceived, EventTryingSent, EventInviteAuthorized, EventRejected, EventCallEnded,
	})
	require.Equal(t, "password", eventOf(t, evs, EventInviteAuthorized).Result)
	require.Equal(t, 401, eventOf(t, evs, EventRejected).StatusCode)
}

func TestSIPInboundAckEvent(t *testing.T) {
	ack := func(cseq uint32) *sip.Request {
		req := sip.NewRequest(sip.ACK, sip.Uri{Host: "example.com"})
		req.AppendHeader(&sip.CSeqHeader{SeqNo: cseq, MethodName: sip.ACK})
		return req
	}
	newLeg := func(okSent bool) (*sipInbound, *recordingStateHandler) {
		h := &recordingStateHandler{}
		c := &sipInbound{log: logger.GetLogger(), inviteCSeq: 1}
		c.state.Store(NewCallState(h, &livekit.SIPCallInfo{CallId: "SCL_test"}))
		if okSent {
			c.okSending.Store(true)
		}
		return c, h
	}

	c, h := newLeg(true)
	c.AcceptAck(ack(2), nil) // for another INVITE
	require.Empty(t, h.Events())
	require.False(t, c.GotACK())

	before := time.Now()
	c.AcceptAck(ack(1), nil)
	c.AcceptAck(ack(1), nil) // a retransmission
	require.Equal(t, []SignalingEventType{EventAckReceived}, h.EventTypes())
	require.Equal(t, uint32(1), h.Events()[0].CSeq)
	require.WithinRange(t, h.Events()[0].Time, before.Round(0), time.Now())
	require.True(t, c.GotACK())

	// The ACK for an error response (e.g. the 487 after a CANCEL) is not reported.
	c, h = newLeg(false)
	c.AcceptAck(ack(1), nil)
	require.Empty(t, h.Events())
	require.True(t, c.GotACK())

	// A premature ACK (before any 200 OK) is not reported as the 200 OK's ACK;
	// the real one that follows is.
	c, h = newLeg(false)
	c.AcceptAck(ack(1), nil)
	c.okSending.Store(true)
	before = time.Now()
	require.Empty(t, h.Events())
	require.True(t, c.GotACK(), "the call flow still sees the premature ACK")
	c.AcceptAck(ack(1), nil)
	require.Equal(t, []SignalingEventType{EventAckReceived}, h.EventTypes())
	require.False(t, h.Events()[0].Time.Before(before.Round(0)), "the event has the real ACK's time")
}

// A peer that sends a second BYE (a new transaction, not a retransmission)
// before the call is closed still hung up only once.
func TestInboundSignalingEventsSecondBye(t *testing.T) {
	h := &recordingStateHandler{}
	st := NewServiceTest(t, &serviceTestConfig{GetStateHandler: h.GetStateHandler()})
	call, ic := st.CreateInboundCall(t)
	require.Eventually(t, ic.started.IsBroken, 5*time.Second, 10*time.Millisecond)
	for range 2 {
		bye := call.NewRequest(sip.BYE)
		st.Manager.HandleBye(nil, bye, &testSIPServerTransaction{
			log:       logger.GetLogger(),
			req:       bye,
			responses: make(chan *sip.Response, 1),
			done:      make(chan struct{}),
		})
	}

	evs := waitCallEnded(t, h)
	n := 0
	for _, ev := range evs {
		if ev.Type == EventByeReceived {
			n++
		}
	}
	require.Equal(t, 1, n)
}

// When the BYE on the INVITE's connection is rejected and the retry via
// Contact succeeds, the event reports the retry.
func TestInboundSignalingEventsByeRetry(t *testing.T) {
	h := &recordingStateHandler{}
	st := NewServiceTest(t, &serviceTestConfig{GetStateHandler: h.GetStateHandler()})
	call, ic := st.CreateInboundCall(t, overTCP)
	byes := call.RegisterRequestChannel("BYE")
	require.NoError(t, ic.Close())
	expectBye(t, byes, 404, "Not Found")
	retry := expectBye(t, byes, 200, "OK")

	bye := eventOf(t, waitCallEnded(t, h), EventByeSent)
	require.Equal(t, "ok", bye.Result)
	require.Equal(t, 200, bye.StatusCode)
	require.Equal(t, retry.CSeq().SeqNo, bye.CSeq)
}

// startOutboundCall creates an outbound call and returns its first INVITE.
func startOutboundCall(t *testing.T, req *rpc.InternalCreateSIPParticipantRequest) (*recordingStateHandler, *testSIPHarness, *transactionRequest) {
	t.Helper()
	states := &recordingStateHandler{}
	h := NewTestSIP(t, TestSIPConfig{GetIOClient: states.GetStateHandler()})
	go func() { _, _ = h.manager.CreateSIPParticipant(t.Context(), req) }()
	tr := h.WaitTransaction(t, time.Second, req.SipCallId, "")
	require.Equal(t, sip.INVITE, tr.req.Method)
	return states, h, tr
}

// respond sends a response without a body to the INVITE.
func respond(t *testing.T, tr *transactionRequest, code sip.StatusCode, hdrs ...sip.Header) {
	t.Helper()
	res := sip.NewResponseFromRequest(tr.req, code, "", nil)
	for _, h := range hdrs {
		res.AppendHeader(h)
	}
	require.NoError(t, tr.transaction.SendResponse(res))
}

// answerOutbound answers the INVITE and waits for the ACK.
func answerOutbound(t *testing.T, h *testSIPHarness, tr *transactionRequest, callID string) {
	t.Helper()
	require.NoError(t, tr.transaction.SendResponse(sip.NewSDPResponseFromRequest(tr.req, []byte(testMinimalSDP))))
	require.Equal(t, sip.ACK, h.WaitRequest(t, time.Second, callID, "").req.Method)
}

// activeCall waits until the call is active and returns it.
func activeCall(t *testing.T, states *recordingStateHandler, h *testSIPHarness, callID string) *outboundCall {
	t.Helper()
	require.Eventually(t, func() bool {
		last := states.Last()
		return last != nil && last.CallStatus == livekit.SIPCallStatus_SCS_ACTIVE
	}, time.Second, 10*time.Millisecond)
	return h.manager.getActiveCall(LocalTag(callID))
}

func TestOutboundSignalingEventsAnswered(t *testing.T) {
	req := MinimalCreateSIPParticipantRequest()
	states, h, tr := startOutboundCall(t, req)
	respond(t, tr, sip.StatusTrying)
	respond(t, tr, sip.StatusRinging)
	respond(t, tr, sip.StatusRinging) // a repeat is not reported again
	answerOutbound(t, h, tr, req.SipCallId)
	call := activeCall(t, states, h, req.SipCallId)
	go func() { _ = call.EndCall(context.Background(), nil) }()
	answerBYE(t, h, time.Second, req.SipCallId)

	evs := waitEventTypes(t, states, []SignalingEventType{
		EventCallRequested, EventInviteSent, EventProvisionalReceived, EventProvisionalReceived,
		EventAnsweredReceived, EventAckSent,
		EventCallEnded, EventByeSent, // the call ends before the BYE goes out
	})
	cseq := tr.req.CSeq().SeqNo
	for _, ev := range evs {
		require.Equal(t, req.SipCallId, ev.CallID, ev.Type)
		require.Equal(t, tr.req.CallID().Value(), ev.SIPCallID, ev.Type)
		require.Equal(t, livekit.SIPCallDirection_SCD_OUTBOUND, ev.Direction, ev.Type)
		if ev.Type != EventCallRequested && ev.Type != EventCallEnded && ev.Type != EventByeSent {
			require.Equal(t, cseq, ev.CSeq, ev.Type)
		}
	}
	require.Equal(t, TransportUDP, evs[1].Transport)
	require.Equal(t, []int{100, 180, 200}, []int{evs[2].StatusCode, evs[3].StatusCode, evs[4].StatusCode})
	require.Equal(t, 200, evs[6].StatusCode)
	bye := evs[7]
	require.Equal(t, "ok", bye.Result)
	require.Equal(t, 200, bye.StatusCode)
}

func TestOutboundSignalingEventsAuthRetry(t *testing.T) {
	req := MinimalCreateSIPParticipantRequest()
	req.Username, req.Password = "user", "pass"
	states, h, tr := startOutboundCall(t, req)
	respond(t, tr, sip.StatusProxyAuthRequired, sip.NewHeader("Proxy-Authenticate", `Digest realm="example", nonce="abc"`))
	retry := h.WaitTransaction(t, time.Second, req.SipCallId, "")
	answerOutbound(t, h, retry, req.SipCallId)

	evs := waitEventTypes(t, states, []SignalingEventType{
		EventCallRequested, EventInviteSent, EventAuthChallenged, EventInviteSent, EventAnsweredReceived, EventAckSent,
	})
	first, second := tr.req.CSeq().SeqNo, retry.req.CSeq().SeqNo
	require.NotEqual(t, first, second)
	require.Equal(t, []uint32{first, first, second, second}, []uint32{evs[1].CSeq, evs[2].CSeq, evs[3].CSeq, evs[4].CSeq})
	require.Equal(t, 407, evs[2].StatusCode)
}

// The callee hangs up; a second BYE before the call is closed is not reported again.
func TestOutboundSignalingEventsRemoteBye(t *testing.T) {
	req := MinimalCreateSIPParticipantRequest()
	states, h, tr := startOutboundCall(t, req)
	answerOutbound(t, h, tr, req.SipCallId)
	activeCall(t, states, h, req.SipCallId)

	from, to := tr.req.From(), tr.req.To()
	remote := &sip.FromHeader{Address: to.Address, Params: sip.NewParams()}
	remote.Params.Add("tag", "remote")
	for range 2 {
		bye := sip.NewRequest(sip.BYE, from.Address)
		bye.AppendHeader(&sip.ToHeader{Address: from.Address, Params: from.Params.Clone()})
		bye.AppendHeader(remote)
		bye.AppendHeader(tr.req.CallID())
		bye.AppendHeader(&sip.CSeqHeader{SeqNo: 7, MethodName: sip.BYE})
		bye.AppendHeader(sip.NewHeader("Reason", `Q.850;cause=16;text="Normal call clearing"`))
		require.True(t, h.manager.onOutboundBye(bye, &testSIPServerTransaction{
			log: logger.GetLogger(), req: bye, responses: make(chan *sip.Response, 1), done: make(chan struct{}),
		}))
	}

	evs := waitCallEnded(t, states)
	types := eventTypes(evs)
	require.Equal(t, []SignalingEventType{EventAckSent, EventByeReceived, EventCallEnded}, types[len(types)-3:])
	bye := eventOf(t, evs, EventByeReceived)
	require.Equal(t, "q.850;cause=16", bye.Reason) // ParseReasonHeader lowercases the protocol
	require.Equal(t, uint32(7), bye.CSeq)
}

// A 2xx other than 200 fails the call on our side, but is not a rejection.
func TestOutboundSignalingEventsUnexpected2xx(t *testing.T) {
	states, _, tr := startOutboundCall(t, MinimalCreateSIPParticipantRequest())
	respond(t, tr, sip.StatusCode(202))
	evs := waitEventTypes(t, states, []SignalingEventType{EventCallRequested, EventInviteSent, EventCallEnded})
	require.Equal(t, 202, evs[2].StatusCode)
}

// The callee answers after our CANCEL: the call still ends unanswered.
func TestOutboundSignalingEventsLateAnswer(t *testing.T) {
	req := MinimalCreateSIPParticipantRequest()
	req.RingingTimeout = durationpb.New(300 * time.Millisecond)
	states, _, tr := startOutboundCall(t, req)
	waitCallEnded(t, states)
	require.NoError(t, tr.transaction.SendResponse(sip.NewSDPResponseFromRequest(tr.req, []byte(testMinimalSDP))))

	evs := waitEventTypes(t, states, []SignalingEventType{
		EventCallRequested, EventInviteSent, EventCancelSent, EventCallEnded, EventLateAnswerReceived,
	})
	require.Equal(t, 200, evs[4].StatusCode)
	require.Equal(t, tr.req.CSeq().SeqNo, evs[4].CSeq)
}

func TestOutboundSignalingEventsNotAnswered(t *testing.T) {
	cases := []struct {
		name   string
		setup  func(req *rpc.InternalCreateSIPParticipantRequest)
		act    func(t *testing.T, states *recordingStateHandler, h *testSIPHarness, tr *transactionRequest)
		want   SignalingEventType // the event before EventCallEnded
		status int                // on want and on EventCallEnded
		reason string             // on want
	}{
		{
			name: "busy",
			act: func(t *testing.T, states *recordingStateHandler, h *testSIPHarness, tr *transactionRequest) {
				respond(t, tr, sip.StatusBusyHere, sip.NewHeader("Reason", "Q.850;cause=17"))
			},
			want: EventFailed, status: 486, reason: "q.850;cause=17",
		},
		{
			name: "auth without credentials",
			act: func(t *testing.T, states *recordingStateHandler, h *testSIPHarness, tr *transactionRequest) {
				respond(t, tr, sip.StatusProxyAuthRequired, sip.NewHeader("Proxy-Authenticate", `Digest realm="example", nonce="abc"`))
			},
			want: EventFailed, status: 407,
		},
		{
			name: "ringing timeout",
			setup: func(req *rpc.InternalCreateSIPParticipantRequest) {
				req.RingingTimeout = durationpb.New(300 * time.Millisecond)
			},
			act: func(t *testing.T, states *recordingStateHandler, h *testSIPHarness, tr *transactionRequest) {
				respond(t, tr, sip.StatusRinging)
			},
			want: EventCancelSent, reason: "timeout",
		},
		{
			// What a disconnect from the LiveKit server does; closing the room locally doesn't.
			name: "room closed while ringing",
			act: func(t *testing.T, states *recordingStateHandler, h *testSIPHarness, tr *transactionRequest) {
				respond(t, tr, sip.StatusRinging)
				require.Eventually(t, func() bool {
					return slices.Contains(states.EventTypes(), EventProvisionalReceived)
				}, time.Second, 10*time.Millisecond)
				call := h.manager.getActiveCall(LocalTag(states.Events()[0].CallID))
				call.lkRoom.(*testRoom).room.stopped.Break()
			},
			want: EventCancelSent, reason: "hangup",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req := MinimalCreateSIPParticipantRequest()
			if c.setup != nil {
				c.setup(req)
			}
			states, h, tr := startOutboundCall(t, req)
			c.act(t, states, h, tr)

			evs := waitCallEnded(t, states)
			types := eventTypes(evs)
			require.Equal(t, []SignalingEventType{c.want, EventCallEnded}, types[len(types)-2:])
			last := evs[len(evs)-2]
			require.Equal(t, c.status, last.StatusCode)
			require.Equal(t, c.reason, last.Reason)
			require.Equal(t, tr.req.CSeq().SeqNo, last.CSeq)
			require.Equal(t, c.status, evs[len(evs)-1].StatusCode)
		})
	}
}

// transferEvents waits for EventTransferEnded and returns the transfer events,
// ordered by Time.
func transferEvents(t *testing.T, h *recordingStateHandler) []SignalingEvent {
	t.Helper()
	require.Eventually(t, func() bool {
		return slices.Contains(h.EventTypes(), EventTransferEnded)
	}, 5*time.Second, 10*time.Millisecond, "transfer end should be reported")
	var evs []SignalingEvent
	for _, ev := range eventsByTime(h) {
		if isTransferEvent(ev.Type) {
			evs = append(evs, ev)
		}
	}
	return evs
}

func TestTransferSignalingEvents(t *testing.T) {
	type notify struct {
		status int    // sipfrag status, 0 for no body
		sub    string // Subscription-State, "" for none
	}
	cases := []struct {
		name        string
		referStatus int
		notifies    []notify
		want        []SignalingEventType
		ended       SignalingEvent // Result, Reason and StatusCode to expect
	}{
		{
			name:        "completed",
			referStatus: 202,
			notifies:    []notify{{status: 100}, {status: 180}, {status: 200, sub: "terminated;reason=noresource"}},
			want: []SignalingEventType{
				EventTransferRequested, EventReferSent,
				EventReferNotifyReceived, EventReferNotifyReceived, EventReferNotifyReceived,
				EventTransferEnded,
			},
			ended: SignalingEvent{Result: "success", Reason: "completed"},
		},
		{
			name:        "refer rejected",
			referStatus: 403,
			want:        []SignalingEventType{EventTransferRequested, EventReferSent, EventTransferEnded},
			ended:       SignalingEvent{Result: "failed", Reason: "rejected", StatusCode: 403},
		},
		{
			name:        "subscription terminated",
			referStatus: 202,
			notifies:    []notify{{status: 100, sub: "terminated;reason=noresource"}},
			want: []SignalingEventType{
				EventTransferRequested, EventReferSent, EventReferNotifyReceived, EventTransferEnded,
			},
			ended: SignalingEvent{Result: "failed", Reason: "subscription-terminated"},
		},
	}
	directions := map[string]func(t *testing.T, st *serviceTest) *sipUADialogTest{
		"inbound": func(t *testing.T, st *serviceTest) *sipUADialogTest {
			call, _ := st.CreateInboundCall(t)
			return call
		},
		"outbound": func(t *testing.T, st *serviceTest) *sipUADialogTest {
			call, _, _ := st.CreateOutboundCall(t)
			return call
		},
	}
	for direction, setupCall := range directions {
		for _, tc := range cases {
			t.Run(direction+"/"+tc.name, func(t *testing.T) {
				h := &recordingStateHandler{}
				st := NewServiceTest(t, &serviceTestConfig{GetStateHandler: h.GetStateHandler()})
				call := setupCall(t, st)
				reqs := call.RegisterRequestChannel("")
				t.Cleanup(func() { call.UnregisterRequestChannel("") })

				ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
				defer cancel()
				result := make(chan *rpc.InternalTransferSIPParticipantResponse, 1)
				go func() {
					resp, _ := st.Service.TransferSIPParticipant(ctx, &rpc.InternalTransferSIPParticipantRequest{
						SipCallId:      string(call.remoteTag),
						TransferTo:     "tel:+15551234567",
						RingingTimeout: durationpb.New(3 * time.Second),
					})
					result <- resp
				}()

				var refer *sipUARequest
				select {
				case refer = <-reqs:
				case <-ctx.Done():
					t.Fatal("no REFER received")
				}
				require.Equal(t, sip.REFER, refer.req.Method)
				require.NoError(t, refer.tx.Respond(sip.NewResponseFromRequest(refer.req, tc.referStatus, sipStatus(tc.referStatus), nil)))

				var notifyCSeqs []uint32
				for _, n := range tc.notifies {
					req := call.NewRequest(sip.NOTIFY)
					// The id is the REFER's CSeq. The event must report the
					// NOTIFY's own CSeq instead.
					req.AppendHeader(sip.NewHeader("Event", fmt.Sprintf("refer;id=%d", refer.req.CSeq().SeqNo)))
					notifyCSeqs = append(notifyCSeqs, req.CSeq().SeqNo)
					if n.sub != "" {
						req.AppendHeader(sip.NewHeader("Subscription-State", n.sub))
					}
					if n.status != 0 {
						req.AppendHeader(sip.NewHeader("Content-Type", "message/sipfrag"))
						req.SetBody([]byte(sip.NewResponse(n.status, sipStatus(n.status)).String()))
					}
					require.Equal(t, 200, call.TransactionRequest(t, req).StatusCode)
				}

				evs := transferEvents(t, h)
				require.Equal(t, tc.want, eventTypes(evs))
				transferID := evs[0].TransferID
				require.NotEmpty(t, transferID)
				for _, ev := range evs {
					require.Equal(t, transferID, ev.TransferID, ev.Type)
					require.Equal(t, string(call.remoteTag), ev.CallID, ev.Type)
				}

				referEv := eventOf(t, evs, EventReferSent)
				require.Equal(t, refer.req.CSeq().SeqNo, referEv.CSeq)
				require.Equal(t, tc.referStatus, referEv.StatusCode)
				wantRefer := "accepted"
				if tc.referStatus >= 300 {
					wantRefer = "rejected"
				}
				require.Equal(t, wantRefer, referEv.Result)
				require.NotZero(t, referEv.Duration)

				var notifies []SignalingEvent
				for _, ev := range evs {
					if ev.Type == EventReferNotifyReceived {
						notifies = append(notifies, ev)
					}
				}
				for i, n := range tc.notifies {
					require.Equal(t, n.status, notifies[i].StatusCode)
					require.Equal(t, notifyCSeqs[i], notifies[i].CSeq)
					state, reason, _ := strings.Cut(n.sub, ";reason=")
					require.Equal(t, state, notifies[i].Result)
					require.Equal(t, reason, notifies[i].Reason)
				}

				ended := evs[len(evs)-1]
				require.Equal(t, tc.ended.Result, ended.Result)
				require.Equal(t, tc.ended.Reason, ended.Reason)
				require.Equal(t, tc.ended.StatusCode, ended.StatusCode)
				require.InDelta(t, ended.Time.Sub(evs[0].Time), ended.Duration, float64(time.Millisecond))

				if tc.ended.Result == "success" {
					select {
					case resp := <-result:
						require.NotNil(t, resp)
						require.Equal(t, resp.TransferId, transferID, "the events and the API report the same transfer")
					case <-ctx.Done():
						t.Fatal("no transfer result")
					}
				}
			})
		}
	}
}

// sendPCMU sends one 20ms PCMU RTP packet to addr, advancing seq/timestamp.
func sendPCMU(t *testing.T, addr netip.AddrPort, seq *uint16, ts *uint32) {
	t.Helper()
	conn, err := net.DialUDP("udp", nil, net.UDPAddrFromAddrPort(addr))
	require.NoError(t, err)
	defer conn.Close()
	*seq++
	*ts += 160
	// RTP header: V=2, no padding/extension/CSRC, M=0, PT=0 (PCMU).
	hdr := []byte{
		0x80, 0x00, byte(*seq >> 8), byte(*seq),
		byte(*ts >> 24), byte(*ts >> 16), byte(*ts >> 8), byte(*ts),
		0xde, 0xad, 0xbe, 0xef, // SSRC
	}
	_, err = conn.Write(append(hdr, make([]byte, 160)...))
	require.NoError(t, err)
}

// With early media enabled, a 183 with SDP must attach the SIP→room receive
// path immediately — dialSIP sends the INVITE before connectMedia runs, so
// without this the early-media decoder writes into an unwired switch and all
// pre-answer audio is discarded. Room→SIP audio stays gated until the final
// answer, and the inbound writer must survive it (single ownership).
// Asserted via real RTP flowing into the room track, not internal flags: the
// call mutex is held across dialSIP, so the test must not lock it.
// See: https://github.com/livekit/sip/issues/813
func TestOutboundEarlyMediaReachesRoomBeforeAnswer(t *testing.T) {
	req := MinimalCreateSIPParticipantRequest()
	req.FeatureFlags = map[string]string{earlyMediaFeatureFlag: "true"}
	states, h, tr := startOutboundCall(t, req)

	// 183 Session Progress with SDP before the final answer.
	early := sip.NewResponseFromRequest(tr.req, sip.StatusSessionInProgress, "Session Progress", []byte(testMinimalSDP))
	early.AppendHeader(sip.NewHeader("Content-Type", "application/sdp"))
	require.NoError(t, tr.transaction.SendResponse(early))

	var room *testRoom
	var dst netip.AddrPort
	var seq uint16
	var ts uint32
	// Early RTP must reach the room track before any 200 OK: the decoded
	// samples prove the room writer was attached ahead of the answer.
	require.Eventually(t, func() bool {
		call := h.manager.getActiveCall(LocalTag(req.SipCallId))
		if call == nil {
			return false
		}
		r, ok := call.lkRoom.(*testRoom)
		if !ok {
			return false
		}
		room = r
		port := getMediaPort(t, call.media)
		dst = netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), uint16(port.Port()))
		sendPCMU(t, dst, &seq, &ts)
		return room.trackSamples() > 0
	}, 5*time.Second, 50*time.Millisecond, "early-media RTP must reach the room track before the final answer")

	// Room→SIP audio stays gated until the final answer.
	require.Nil(t, room.room.WriteOutboundAudioTo(nil), "room→SIP audio must not be attached before the final answer")

	// Final answer: the outbound direction attaches now, and the inbound
	// writer is not re-attached or closed (single ownership) — late samples
	// still reach the same track writer.
	answerOutbound(t, h, tr, req.SipCallId)
	call := activeCall(t, states, h, req.SipCallId)
	require.NotNil(t, room.room.WriteOutboundAudioTo(nil), "room→SIP audio must attach at the final answer")

	before := room.trackSamples()
	require.Eventually(t, func() bool {
		sendPCMU(t, dst, &seq, &ts)
		return room.trackSamples() > before
	}, 3*time.Second, 100*time.Millisecond, "inbound writer must survive the final answer")

	go func() { _ = call.EndCall(context.Background(), nil) }()
	answerBYE(t, h, time.Second, req.SipCallId)
}

// Without the early-media flag, a 183 with SDP must not connect the SIP→room
// path: pre-answer RTP stays discarded, and the final answer connects it as
// before.
func TestOutboundNoEarlyMediaKeepsRoomGated(t *testing.T) {
	req := MinimalCreateSIPParticipantRequest()
	states, h, tr := startOutboundCall(t, req)

	early := sip.NewResponseFromRequest(tr.req, sip.StatusSessionInProgress, "Session Progress", []byte(testMinimalSDP))
	early.AppendHeader(sip.NewHeader("Content-Type", "application/sdp"))
	require.NoError(t, tr.transaction.SendResponse(early))

	var room *testRoom
	var dst netip.AddrPort
	var seq uint16
	var ts uint32
	// Wait for the media port to exist, then confirm pre-answer RTP is
	// discarded: no samples may reach the room track.
	require.Eventually(t, func() bool {
		call := h.manager.getActiveCall(LocalTag(req.SipCallId))
		if call == nil {
			return false
		}
		r, ok := call.lkRoom.(*testRoom)
		if !ok {
			return false
		}
		room = r
		port := getMediaPort(t, call.media)
		dst = netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), uint16(port.Port()))
		return true
	}, 2*time.Second, 20*time.Millisecond)

	require.Never(t, func() bool {
		sendPCMU(t, dst, &seq, &ts)
		return room.trackSamples() > 0
	}, 400*time.Millisecond, 50*time.Millisecond, "pre-answer RTP must be discarded without the early-media flag")

	// Final answer connects the receive path: the same RTP now flows.
	answerOutbound(t, h, tr, req.SipCallId)
	call := activeCall(t, states, h, req.SipCallId)
	require.NotNil(t, room.room.WriteOutboundAudioTo(nil), "room→SIP audio must attach at the final answer")
	require.Eventually(t, func() bool {
		sendPCMU(t, dst, &seq, &ts)
		return room.trackSamples() > 0
	}, 3*time.Second, 50*time.Millisecond, "post-answer RTP must reach the room track")

	go func() { _ = call.EndCall(context.Background(), nil) }()
	answerBYE(t, h, time.Second, req.SipCallId)
}

// Early media reaches the room before the 200 OK, but it does not count as
// remote audio: EventRemoteAudioReceived is reported for the first loud frame
// after the answer, not for ringback or announcements.
func TestOutboundEarlyMediaDoesNotReportRemoteAudio(t *testing.T) {
	req := MinimalCreateSIPParticipantRequest()
	req.FeatureFlags = map[string]string{earlyMediaFeatureFlag: "true"}
	states, h, tr := startOutboundCall(t, req)

	early := sip.NewResponseFromRequest(tr.req, sip.StatusSessionInProgress, "Session Progress", []byte(testMinimalSDP))
	early.AppendHeader(sip.NewHeader("Content-Type", "application/sdp"))
	require.NoError(t, tr.transaction.SendResponse(early))

	var dst netip.AddrPort
	var seq uint16
	var ts uint32
	// Loud early-media RTP reaches the room track before the answer...
	require.Eventually(t, func() bool {
		call := h.manager.getActiveCall(LocalTag(req.SipCallId))
		if call == nil {
			return false
		}
		room, ok := call.lkRoom.(*testRoom)
		if !ok {
			return false
		}
		port := getMediaPort(t, call.media)
		dst = netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), uint16(port.Port()))
		sendPCMU(t, dst, &seq, &ts)
		return room.trackSamples() > 0
	}, 5*time.Second, 50*time.Millisecond, "early-media RTP must reach the room track before the final answer")

	// ...but is not reported as remote audio.
	require.Never(t, func() bool {
		sendPCMU(t, dst, &seq, &ts)
		return slices.Contains(states.EventTypes(), EventRemoteAudioReceived)
	}, 400*time.Millisecond, 50*time.Millisecond, "early media must not count as remote audio")

	// The first loud frame after the answer is reported.
	answerOutbound(t, h, tr, req.SipCallId)
	call := activeCall(t, states, h, req.SipCallId)
	require.Eventually(t, func() bool {
		sendPCMU(t, dst, &seq, &ts)
		return slices.Contains(states.EventTypes(), EventRemoteAudioReceived)
	}, 3*time.Second, 50*time.Millisecond, "remote audio after the answer must be reported")

	go func() { _ = call.EndCall(context.Background(), nil) }()
	answerBYE(t, h, time.Second, req.SipCallId)
}
