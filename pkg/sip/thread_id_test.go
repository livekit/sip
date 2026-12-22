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
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/livekit/media-sdk/dtmf"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
	lksdk "github.com/livekit/server-sdk-go/v2"
	"github.com/livekit/sipgo/sip"

	"github.com/livekit/sip/pkg/config"
)

// reportedThreadIDs returns the thread ID of every update sent to the handler.
func reportedThreadIDs(h *recordingStateHandler) []string {
	var ids []string
	for _, info := range h.Updates() {
		ids = append(ids, info.ThreadId)
	}
	return ids
}

// setRoomThreadID sets the room thread ID and applies it now. The call state
// also applies it from another goroutine, and only the first of the two sends
// an update, so the number of updates is exact.
func setRoomThreadID(state *CallState, id string) {
	state.SetRoomThreadID(id)
	state.applyRoomThreadID()
}

// blockingStateHandler blocks every update until release is closed. It
// signals entered when an update starts to wait.
type blockingStateHandler struct {
	recordingStateHandler
	entered chan struct{}
	release chan struct{}
}

func (h *blockingStateHandler) HandleUpdate(info *livekit.SIPCallInfo) {
	select {
	case h.entered <- struct{}{}:
	default:
	}
	<-h.release
	h.recordingStateHandler.HandleUpdate(info)
}

// The room reports the thread ID from the goroutine that reads its signal
// messages, so the report must not wait for a state update: not for its own
// update, and not for an update that another goroutine is sending.
func TestCallStateThreadIDDoesNotBlock(t *testing.T) {
	requireReturns := func(t *testing.T, state *CallState, id string) {
		t.Helper()
		done := make(chan struct{})
		go func() {
			defer close(done)
			state.SetRoomThreadID(id)
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("SetRoomThreadID waited for the state update")
		}
	}
	newState := func() (*CallState, *blockingStateHandler) {
		h := &blockingStateHandler{entered: make(chan struct{}, 1), release: make(chan struct{})}
		return NewCallState(h, &livekit.SIPCallInfo{CallId: "SCL_test"}), h
	}

	t.Run("its own update", func(t *testing.T) {
		state, h := newState()
		requireReturns(t, state, "AT_1")
		require.Empty(t, h.Updates())

		close(h.release)
		require.Eventually(t, func() bool {
			return slices.Equal(reportedThreadIDs(&h.recordingStateHandler), []string{"AT_1"})
		}, 5*time.Second, 5*time.Millisecond)
	})

	t.Run("an update that is being sent", func(t *testing.T) {
		state, h := newState()
		go state.Update(func(info *livekit.SIPCallInfo) { info.RoomName = "room" })
		<-h.entered // the update holds the state lock from here on

		requireReturns(t, state, "AT_1")
		requireReturns(t, state, "AT_2")
		require.Empty(t, h.Updates())

		// Both reports apply the newest ID, so the older one is never sent.
		close(h.release)
		require.Eventually(t, func() bool {
			return slices.Equal(reportedThreadIDs(&h.recordingStateHandler), []string{"", "AT_2"})
		}, 5*time.Second, 5*time.Millisecond)
	})
}

func TestCallStateThreadID(t *testing.T) {
	newState := func() (*CallState, *recordingStateHandler) {
		h := &recordingStateHandler{}
		return NewCallState(h, &livekit.SIPCallInfo{CallId: "SCL_test"}), h
	}

	t.Run("first room ID is reported", func(t *testing.T) {
		state, h := newState()
		setRoomThreadID(state, "AT_1")
		require.Equal(t, []string{"AT_1"}, reportedThreadIDs(h))
	})

	t.Run("duplicate room ID sends no update", func(t *testing.T) {
		state, h := newState()
		setRoomThreadID(state, "AT_1")
		setRoomThreadID(state, "AT_1")
		require.Equal(t, []string{"AT_1"}, reportedThreadIDs(h))
	})

	t.Run("different room ID replaces the previous ID", func(t *testing.T) {
		state, h := newState()
		setRoomThreadID(state, "AT_1")
		setRoomThreadID(state, "AT_2")
		require.Equal(t, []string{"AT_1", "AT_2"}, reportedThreadIDs(h))
	})

	t.Run("empty room ID keeps the last ID", func(t *testing.T) {
		state, h := newState()
		setRoomThreadID(state, "AT_1")
		setRoomThreadID(state, "")
		require.Equal(t, []string{"AT_1"}, reportedThreadIDs(h))
		require.Equal(t, "AT_1", state.CloneInfo().ThreadId)
	})

	for name, end := range map[string]func(info *livekit.SIPCallInfo){
		"end time":            func(info *livekit.SIPCallInfo) { info.EndedAtNs = time.Now().UnixNano() },
		"disconnected status": func(info *livekit.SIPCallInfo) { info.CallStatus = livekit.SIPCallStatus_SCS_DISCONNECTED },
		"error status":        func(info *livekit.SIPCallInfo) { info.CallStatus = livekit.SIPCallStatus_SCS_ERROR },
	} {
		t.Run("ID after the call ended is ignored: "+name, func(t *testing.T) {
			state, h := newState()
			setRoomThreadID(state, "AT_1")
			state.Update(end)
			setRoomThreadID(state, "AT_2")
			state.SetDispatchThreadID("AT_3")
			state.Flush()
			// A later update must not take the ID that came after the end.
			state.Update(func(info *livekit.SIPCallInfo) { info.RoomName = "room" })
			require.Equal(t, []string{"AT_1", "AT_1", "AT_1"}, reportedThreadIDs(h))
		})
	}

	// The call can end between the report of the room and the goroutine that
	// applies it. The update that ends the call must carry the new ID.
	for name, update := range map[string]func(state *CallState, update func(info *livekit.SIPCallInfo)){
		"Update": (*CallState).Update,
		"DeferUpdate": func(state *CallState, update func(info *livekit.SIPCallInfo)) {
			state.DeferUpdate(update)
			state.Flush()
		},
	} {
		t.Run("ID reported before the call ended is in the final update: "+name, func(t *testing.T) {
			state, h := newState()
			// The room reported the ID, and the goroutine has not applied it.
			state.roomThreadMu.Lock()
			state.roomThreadID = "AT_1"
			state.roomThreadMu.Unlock()

			update(state, func(info *livekit.SIPCallInfo) { info.CallStatus = livekit.SIPCallStatus_SCS_DISCONNECTED })
			require.Equal(t, []string{"AT_1"}, reportedThreadIDs(h))
			require.Equal(t, livekit.SIPCallStatus_SCS_DISCONNECTED, h.Last().CallStatus)

			state.applyRoomThreadID()
			require.Len(t, h.Updates(), 1, "the late goroutine must not send the ID again")
		})
	}

	t.Run("dispatch ID is sent with the next update", func(t *testing.T) {
		state, h := newState()
		state.SetDispatchThreadID("AT_1")
		require.Empty(t, h.Updates(), "the dispatch ID must not send its own update")
		state.Update(func(info *livekit.SIPCallInfo) { info.RoomName = "room" })
		require.Equal(t, []string{"AT_1"}, reportedThreadIDs(h))
	})

	t.Run("room ID replaces the dispatch ID", func(t *testing.T) {
		state, h := newState()
		state.SetDispatchThreadID("AT_1")
		state.Flush()
		setRoomThreadID(state, "AT_2")
		require.Equal(t, []string{"AT_1", "AT_2"}, reportedThreadIDs(h))
	})

	t.Run("late dispatch ID does not replace the room ID", func(t *testing.T) {
		state, h := newState()
		setRoomThreadID(state, "AT_2")
		state.SetDispatchThreadID("AT_1")
		state.ForceFlush()
		require.Equal(t, []string{"AT_2", "AT_2"}, reportedThreadIDs(h))
	})

	t.Run("late dispatch ID does not replace a room ID equal to the first dispatch ID", func(t *testing.T) {
		state, h := newState()
		state.SetDispatchThreadID("AT_1")
		state.Flush()
		// The room confirms the ID: no update, but the room now owns the value.
		setRoomThreadID(state, "AT_1")
		state.SetDispatchThreadID("AT_3")
		state.ForceFlush()
		require.Equal(t, []string{"AT_1", "AT_1"}, reportedThreadIDs(h))
	})
}

func TestDispatchThreadID(t *testing.T) {
	require.Empty(t, dispatchThreadID(nil))
	require.Empty(t, dispatchThreadID(&livekit.RoomConfiguration{
		Agents: []*livekit.RoomAgentDispatch{{AgentName: "a"}},
	}))
	require.Equal(t, "AT_2", dispatchThreadID(&livekit.RoomConfiguration{
		Agents: []*livekit.RoomAgentDispatch{
			{AgentName: "a"},
			{AgentName: "b", ThreadId: "AT_2"},
			{AgentName: "c", ThreadId: "AT_3"},
		},
	}))
}

// threadIDFixture is a SIP room wired to a call state, without a server. The
// tests call the SDK's exported signal handlers directly.
type threadIDFixture struct {
	sdk     *lksdk.Room
	state   *CallState
	handler *recordingStateHandler
}

func newThreadIDFixture(t *testing.T) *threadIDFixture {
	t.Helper()
	f := &threadIDFixture{handler: &recordingStateHandler{}}
	f.state = NewCallState(f.handler, &livekit.SIPCallInfo{CallId: "SCL_test"})

	r := NewRoom(logger.NewTestLogger(t), &RoomStats{})
	t.Cleanup(func() { _ = r.Close() })
	cb := r.newRoomCallback(&config.Config{}, RoomConfig{OnThreadID: func(id string) {
		setRoomThreadID(f.state, id)
	}})
	f.sdk = lksdk.NewRoom(cb)
	f.sdk.SetLogger(newRoomOverrideLogger(r.log))
	r.room.Store(f.sdk)
	r.ready.Break()
	return f
}

// localInfo is the SIP participant as the room server describes it.
func localInfo(sid string, version uint32, threadID string) *livekit.ParticipantInfo {
	info := testLocalInfo(sid)
	info.Version = version
	if threadID != "" {
		info.Attributes = map[string]string{livekit.AttrSIPThreadID: threadID}
	}
	return info
}

func (f *threadIDFixture) join(local *livekit.ParticipantInfo) {
	f.sdk.OnRoomJoined(testRoomInfo(), local, testRemoteInfo(), &livekit.ServerInfo{}, nil)
}

func (f *threadIDFixture) reconnect(local *livekit.ParticipantInfo) {
	f.sdk.OnRestarting()
	f.join(local)
	f.sdk.OnRestarted(testRoomInfo(), local, testRemoteInfo())
	f.sdk.OnRestartConnected()
}

func TestRoomThreadID(t *testing.T) {
	t.Run("ID in the join response is reported", func(t *testing.T) {
		f := newThreadIDFixture(t)
		f.join(localInfo("PA_sip_1", 1, "AT_1"))
		require.Equal(t, []string{"AT_1"}, reportedThreadIDs(f.handler))
	})

	t.Run("attribute change on the SIP participant is reported", func(t *testing.T) {
		f := newThreadIDFixture(t)
		f.join(localInfo("PA_sip_1", 1, ""))
		require.Empty(t, f.handler.Updates())

		f.sdk.OnParticipantUpdate([]*livekit.ParticipantInfo{localInfo("PA_sip_1", 2, "AT_1")})
		f.sdk.OnParticipantUpdate([]*livekit.ParticipantInfo{localInfo("PA_sip_1", 3, "AT_2")})
		require.Equal(t, []string{"AT_1", "AT_2"}, reportedThreadIDs(f.handler))
	})

	t.Run("removed attribute keeps the last ID", func(t *testing.T) {
		f := newThreadIDFixture(t)
		f.join(localInfo("PA_sip_1", 1, "AT_1"))
		f.sdk.OnParticipantUpdate([]*livekit.ParticipantInfo{localInfo("PA_sip_1", 2, "")})
		require.Equal(t, []string{"AT_1"}, reportedThreadIDs(f.handler))
		require.Equal(t, "AT_1", f.state.CloneInfo().ThreadId)
	})

	t.Run("attribute of another participant is ignored", func(t *testing.T) {
		f := newThreadIDFixture(t)
		f.join(localInfo("PA_sip_1", 1, ""))
		remote := testRemoteInfo()
		remote[0].Version = 2
		remote[0].Attributes = map[string]string{livekit.AttrSIPThreadID: "AT_other"}
		f.sdk.OnParticipantUpdate(remote)
		require.Empty(t, f.handler.Updates())
	})

	t.Run("room ID replaces the dispatch ID, and a late dispatch ID is ignored", func(t *testing.T) {
		f := newThreadIDFixture(t)
		f.state.SetDispatchThreadID("AT_dispatch")
		f.state.Flush()
		f.join(localInfo("PA_sip_1", 1, "AT_room"))
		f.state.SetDispatchThreadID("AT_late")
		f.state.ForceFlush()
		require.Equal(t, []string{"AT_dispatch", "AT_room", "AT_room"}, reportedThreadIDs(f.handler))
	})

	// The SIP side cannot tell a project-set attribute from a room server write:
	// both arrive as the attribute of the local participant.
	t.Run("project-set attribute on the participant is reported", func(t *testing.T) {
		f := newThreadIDFixture(t)
		f.join(localInfo("PA_sip_1", 1, "AT_project"))
		require.Equal(t, []string{"AT_project"}, reportedThreadIDs(f.handler))
	})

	t.Run("project-set attribute replaces the dispatch ID", func(t *testing.T) {
		f := newThreadIDFixture(t)
		f.state.SetDispatchThreadID("AT_dispatch")
		f.state.Flush()
		f.join(localInfo("PA_sip_1", 1, "AT_project"))
		require.Equal(t, []string{"AT_dispatch", "AT_project"}, reportedThreadIDs(f.handler))
	})

	t.Run("room value replaces a project-set attribute", func(t *testing.T) {
		f := newThreadIDFixture(t)
		f.join(localInfo("PA_sip_1", 1, "AT_project"))
		f.sdk.OnParticipantUpdate([]*livekit.ParticipantInfo{localInfo("PA_sip_1", 2, "AT_room")})
		require.Equal(t, []string{"AT_project", "AT_room"}, reportedThreadIDs(f.handler))
	})

	t.Run("change of another attribute sends no update", func(t *testing.T) {
		f := newThreadIDFixture(t)
		f.join(localInfo("PA_sip_1", 1, "AT_1"))
		info := localInfo("PA_sip_1", 2, "AT_1")
		info.Attributes["other"] = "1"
		f.sdk.OnParticipantUpdate([]*livekit.ParticipantInfo{info})
		require.Equal(t, []string{"AT_1"}, reportedThreadIDs(f.handler))
	})

	t.Run("reconnect reports an ID that changed while the connection was down", func(t *testing.T) {
		f := newThreadIDFixture(t)
		f.join(localInfo("PA_sip_1", 1, "AT_1"))
		f.reconnect(localInfo("PA_sip_2", 1, "AT_2"))
		require.Equal(t, []string{"AT_1", "AT_2"}, reportedThreadIDs(f.handler))
	})

	t.Run("reconnect without the attribute keeps the last ID", func(t *testing.T) {
		f := newThreadIDFixture(t)
		f.join(localInfo("PA_sip_1", 1, "AT_1"))
		f.reconnect(localInfo("PA_sip_2", 1, ""))
		require.Equal(t, []string{"AT_1"}, reportedThreadIDs(f.handler))
		require.Equal(t, "AT_1", f.state.CloneInfo().ThreadId)
	})
}

// The join carries every request attribute. The room server can set its own
// thread ID at the join, so the write after the join must not send the
// request's thread ID again.
func TestAttrsAfterJoin(t *testing.T) {
	t.Run("thread ID is left out, other attributes stay", func(t *testing.T) {
		attrs := map[string]string{livekit.AttrSIPThreadID: "AT_project", "other": "1"}
		require.Equal(t, map[string]string{"other": "1"}, attrsAfterJoin(attrs))
		require.Equal(t, "AT_project", attrs[livekit.AttrSIPThreadID], "the request attributes must not change")
	})

	t.Run("attributes without a thread ID are sent as they are", func(t *testing.T) {
		attrs := map[string]string{"other": "1"}
		require.Equal(t, attrs, attrsAfterJoin(attrs))
		require.Nil(t, attrsAfterJoin(nil))
	})
}

// The remote SIP peer controls header values, so a header never sets the
// thread ID attribute. A value that the project set on the request stays.
func TestHeadersToAttrsThreadID(t *testing.T) {
	hdrToAttr := map[string]string{"X-Thread": livekit.AttrSIPThreadID, "X-Other": "other"}
	headers := Headers{
		sip.NewHeader("X-Thread", "AT_from_header"),
		sip.NewHeader("X-Other", "1"),
		sip.NewHeader("threadID", "AT_plain_header"),
	}

	t.Run("header-derived value is removed", func(t *testing.T) {
		attrs := HeadersToAttrs(nil, hdrToAttr, livekit.SIPHeaderOptions_SIP_NO_HEADERS, nil, headers)
		require.Equal(t, map[string]string{"other": "1"}, attrs)
	})

	t.Run("project-set value is kept, and a header cannot replace it", func(t *testing.T) {
		attrs := HeadersToAttrs(
			map[string]string{livekit.AttrSIPThreadID: "AT_project"},
			hdrToAttr, livekit.SIPHeaderOptions_SIP_NO_HEADERS, nil, headers,
		)
		require.Equal(t, map[string]string{livekit.AttrSIPThreadID: "AT_project", "other": "1"}, attrs)
	})

	t.Run("all-headers mapping cannot produce the attribute", func(t *testing.T) {
		attrs := HeadersToAttrs(nil, nil, livekit.SIPHeaderOptions_SIP_ALL_HEADERS, nil, headers)
		require.NotContains(t, attrs, livekit.AttrSIPThreadID)
		require.Equal(t, "AT_plain_header", attrs[livekit.AttrSIPHeaderPrefix+"threadid"])
	})
}

// An accepted dispatch that names a thread sets the thread ID on the call
// before the call joins the room.
func TestInboundDispatchThreadID(t *testing.T) {
	states := &recordingStateHandler{}
	st := NewServiceTest(t, &serviceTestConfig{GetStateHandler: states.GetStateHandler()})
	st.Handler.(*TestHandler).DispatchCallFunc = func(_ context.Context, info *CallInfo) CallDispatch {
		identity := "test-participant-" + info.Call.SipCallId
		return CallDispatch{
			Result:    DispatchAccept,
			ProjectID: testCallProjectID,
			Room: RoomConfig{
				RoomName:    "test-room",
				Participant: ParticipantConfig{Identity: identity, Name: identity},
				RoomConfig: &livekit.RoomConfiguration{
					Agents: []*livekit.RoomAgentDispatch{{AgentName: "agent", ThreadId: "AT_dispatch"}},
				},
			},
		}
	}
	st.CreateInboundCall(t)

	var first *livekit.SIPCallInfo
	for _, info := range states.Updates() {
		if info.ThreadId != "" {
			first = info
			break
		}
	}
	require.NotNil(t, first, "the dispatch thread ID was not reported")
	require.Equal(t, "AT_dispatch", first.ThreadId)
	require.Empty(t, first.RoomId, "the thread ID must be set before the call joins the room")
}

// A PIN call takes its thread ID from the dispatch that accepts the PIN.
func TestInboundPINDispatchThreadID(t *testing.T) {
	states := &recordingStateHandler{}
	st := NewServiceTest(t, &serviceTestConfig{GetStateHandler: states.GetStateHandler()})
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
				RoomConfig: &livekit.RoomConfiguration{
					Agents: []*livekit.RoomAgentDispatch{{AgentName: "agent", ThreadId: "AT_dispatch"}},
				},
			},
		}
	}
	_, ic := st.CreateInboundCall(t) // the 200 OK comes before the PIN prompt
	for _, d := range []byte{'1', '2', '#'} {
		ic.dtmf <- dtmf.Event{Digit: d}
	}
	require.Eventually(t, ic.started.IsBroken, 10*time.Second, 10*time.Millisecond)
	require.Equal(t, "AT_dispatch", states.Last().ThreadId)
}

// requireRoomThreadID reports a thread ID as the call's room does, and checks
// that the call state gets it.
func requireRoomThreadID(t *testing.T, room RoomInterface, states *recordingStateHandler) {
	t.Helper()
	require.True(t, room.(*testRoom).reportThreadID("AT_room"), "the call did not set RoomConfig.OnThreadID")
	require.Eventually(t, func() bool {
		return states.Last().GetThreadId() == "AT_room"
	}, 5*time.Second, 5*time.Millisecond)
}

func TestInboundRoomThreadID(t *testing.T) {
	states := &recordingStateHandler{}
	st := NewServiceTest(t, &serviceTestConfig{GetStateHandler: states.GetStateHandler()})
	_, ic := st.CreateInboundCall(t)
	require.Eventually(t, ic.started.IsBroken, 10*time.Second, 10*time.Millisecond)
	requireRoomThreadID(t, ic.lkRoom, states)
}

func TestOutboundRoomThreadID(t *testing.T) {
	states := &recordingStateHandler{}
	st := NewServiceTest(t, &serviceTestConfig{GetStateHandler: states.GetStateHandler()})
	_, oc, _ := st.CreateOutboundCall(t)
	requireRoomThreadID(t, oc.lkRoom, states)
}
