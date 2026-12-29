// Copyright 2025 LiveKit, Inc.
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
	"sync"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/rpc"
	"github.com/livekit/protocol/utils"
	"github.com/livekit/protocol/utils/guid"
	"github.com/livekit/psrpc"
)

// StateUpdater is the upstream RPC surface CallState's default StateHandler
// forwards to.
type StateUpdater interface {
	UpdateSIPCallState(ctx context.Context, req *rpc.UpdateSIPCallStateRequest, opts ...psrpc.RequestOption) (*emptypb.Empty, error)
	RecordCallContext(ctx context.Context, req *rpc.RecordCallContextRequest, opts ...psrpc.RequestOption) (*emptypb.Empty, error)
}

// StateHandler receives outgoing CallState changes. CallState invokes the
// handler whenever the proto needs to be sent upstream (HandleUpdate) or a
// transfer transitions (HandleTransfer). Implementations forward to an RPC
// sink, drive in-process observability, or both.
//
// Methods are called while CallState holds its internal mutex. Implementations
// must not call back into the same CallState. The supplied protos remain owned
// by CallState; implementations that retain them past the call must clone.
//
// Resend / retry semantics belong to the implementation — CallState clears
// dirty after every call regardless of upstream outcome.
type StateHandler interface {
	HandleUpdate(info *livekit.SIPCallInfo)
	HandleTransfer(ti *livekit.SIPTransferInfo)
	HandleCallContextRecorded(info *livekit.SIPCallInfo)
}

// SignalingEventHandler is an optional extension of StateHandler. When the
// handler returned by GetStateHandler implements it, CallState forwards
// signaling lifecycle events to it.
//
// Like the StateHandler methods, it is called while CallState holds its
// internal mutex: implementations must not block and must not call back into
// the same CallState.
type SignalingEventHandler interface {
	HandleSignalingEvent(ev SignalingEvent)
}

// NewRPCStateHandler returns a StateHandler that forwards updates to a
// StateUpdater. nil cli yields a no-op handler — useful for tests that don't
// care about the upstream sink.
func NewRPCStateHandler(cli StateUpdater) StateHandler {
	return &rpcStateHandler{cli: cli}
}

type rpcStateHandler struct{ cli StateUpdater }

func (h *rpcStateHandler) HandleUpdate(info *livekit.SIPCallInfo) {
	if h.cli == nil {
		return
	}
	_, _ = h.cli.UpdateSIPCallState(context.Background(), &rpc.UpdateSIPCallStateRequest{CallInfo: info})
}

func (h *rpcStateHandler) HandleTransfer(ti *livekit.SIPTransferInfo) {
	if h.cli == nil {
		return
	}
	_, _ = h.cli.UpdateSIPCallState(context.Background(), &rpc.UpdateSIPCallStateRequest{TransferInfo: ti})
}

func (h *rpcStateHandler) HandleCallContextRecorded(info *livekit.SIPCallInfo) {
	if h.cli == nil {
		return
	}
	_, _ = h.cli.RecordCallContext(context.Background(), &rpc.RecordCallContextRequest{CallInfo: info})
}

func NewCallState(handler StateHandler, initial *livekit.SIPCallInfo) *CallState {
	if initial == nil {
		initial = &livekit.SIPCallInfo{}
	} else {
		initial = proto.CloneOf(initial)
	}
	return &CallState{
		handler:       handler,
		callInfo:      initial,
		transferInfos: make(map[string]*livekit.SIPTransferInfo),
		dirty:         true,
	}
}

type CallState struct {
	mu            sync.Mutex
	handler       StateHandler
	callInfo      *livekit.SIPCallInfo
	transferInfos map[string]*livekit.SIPTransferInfo
	// lastTransferID is the ID of the transfer that started most recently.
	// emitLocked adds it to the REFER and NOTIFY events. It stays set after
	// that transfer ends, so a NOTIFY that arrives late still gets it.
	lastTransferID string
	dirty          bool

	// roomThreadMu guards roomThreadID. It is never held across a call to the
	// handler, so the room can report a thread ID while an update is sent.
	// Lock order: mu, then roomThreadMu.
	roomThreadMu sync.Mutex
	// roomThreadID is the newest thread ID that the room reported. Once it is
	// set, the SIP dispatch response can no longer change the thread ID.
	roomThreadID string
}

// CloneInfo returns a copy of the call info, taken under the lock so it
// cannot race with the updates.
func (s *CallState) CloneInfo() *livekit.SIPCallInfo {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return proto.CloneOf(s.callInfo)
}

func (s *CallState) DeferUpdate(update func(info *livekit.SIPCallInfo)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dirty = true
	s.takeRoomThreadLocked()
	update(s.callInfo)
}

func (s *CallState) Update(update func(info *livekit.SIPCallInfo)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dirty = true
	s.takeRoomThreadLocked()
	update(s.callInfo)
	s.flushLocked()
}

// SetDispatchThreadID records the thread ID named by the SIP dispatch response
// (CallDispatch), in the agents of its room configuration.
// The ID is provisional: the room can already belong to another thread, so it
// never replaces an ID reported by the room. It is sent with the next update.
// An empty ID and an ID for an ended call are ignored.
func (s *CallState) SetDispatchThreadID(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if id == "" || id == s.callInfo.ThreadId || s.roomThread() != "" || callEnded(s.callInfo) {
		return
	}
	s.callInfo.ThreadId = id
	s.dirty = true
}

// roomThread returns the newest thread ID that the room reported.
func (s *CallState) roomThread() string {
	s.roomThreadMu.Lock()
	defer s.roomThreadMu.Unlock()
	return s.roomThreadID
}

// SetRoomThreadID records the thread ID in the attributes of the SIP
// participant in the room. It replaces an ID from the dispatch response or an
// older ID from the room. An empty ID keeps the last known ID. An ID for an
// ended call is ignored.
//
// The room calls this from the goroutine that reads its signal messages, so
// it does not wait for an update that is being sent. A changed ID is applied
// and sent from another goroutine.
func (s *CallState) SetRoomThreadID(id string) {
	s.roomThreadMu.Lock()
	changed := id != "" && id != s.roomThreadID
	if changed {
		s.roomThreadID = id
	}
	s.roomThreadMu.Unlock()
	if changed {
		go s.applyRoomThreadID()
	}
}

// applyRoomThreadID makes the newest thread ID from the room the thread ID of
// the call and sends it. It reads the ID after it has s.mu, so two calls
// that run in any order both leave the newest ID.
func (s *CallState) applyRoomThreadID() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.takeRoomThreadLocked() {
		s.flushLocked()
	}
}

// takeRoomThreadLocked makes the newest thread ID from the room the thread ID
// of the call, and reports whether the thread ID changed. The caller must
// hold s.mu. Update and DeferUpdate call it before they change the call, so
// the update that ends a call carries an ID that the room reported before the
// end. An ended call keeps its thread ID.
func (s *CallState) takeRoomThreadLocked() bool {
	id := s.roomThread()
	if id == "" || id == s.callInfo.ThreadId || callEnded(s.callInfo) {
		return false
	}
	s.callInfo.ThreadId = id
	return true
}

// callEnded reports whether the call reached a final status.
func callEnded(info *livekit.SIPCallInfo) bool {
	if info.EndedAtNs != 0 {
		return true
	}
	switch info.CallStatus {
	case livekit.SIPCallStatus_SCS_DISCONNECTED, livekit.SIPCallStatus_SCS_ERROR:
		return true
	}
	return false
}

// dispatchThreadID returns the first thread ID that the room configuration of
// a dispatch response names for an agent.
func dispatchThreadID(conf *livekit.RoomConfiguration) string {
	for _, agent := range conf.GetAgents() {
		if id := agent.GetThreadId(); id != "" {
			return id
		}
	}
	return ""
}

// StartTransfer records the start of a transfer, emits
// EventTransferRequested and returns the new transfer ID.
func (s *CallState) StartTransfer(transferTo string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	ti := &livekit.SIPTransferInfo{
		TransferId:            guid.New(utils.SIPTransferPrefix),
		CallId:                s.callInfo.CallId,
		TransferTo:            transferTo,
		TransferInitiatedAtNs: now.UnixNano(),
		TransferStatus:        livekit.SIPTransferStatus_STS_TRANSFER_ONGOING,
	}
	s.handler.HandleTransfer(ti)
	s.transferInfos[ti.TransferId] = ti
	s.lastTransferID = ti.TransferId
	s.emitLocked(SignalingEvent{Type: EventTransferRequested, Time: now, TransferID: ti.TransferId})
	return ti.TransferId
}

// EndTransfer records the outcome of a transfer (inErr is nil on success)
// and emits EventTransferEnded. An unknown transfer ID is ignored.
func (s *CallState) EndTransfer(transferID string, inErr error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ti := s.transferInfos[transferID]
	delete(s.transferInfos, transferID)
	if ti == nil {
		return
	}
	now := time.Now()
	ti.TransferCompletedAtNs = now.UnixNano()
	if inErr != nil {
		ti.Error = inErr.Error()
		ti.TransferStatus = livekit.SIPTransferStatus_STS_TRANSFER_FAILED
	} else {
		ti.TransferStatus = livekit.SIPTransferStatus_STS_TRANSFER_SUCCESSFUL
	}
	var sipStatus *livekit.SIPStatus
	if errors.As(inErr, &sipStatus) {
		ti.TransferStatusCode = sipStatus
	}
	s.handler.HandleTransfer(ti)

	ended := transferEndedEvent(now, time.Unix(0, ti.TransferInitiatedAtNs), inErr)
	ended.TransferID = transferID
	s.emitLocked(ended)
}

// RecordCallContext appends late-arriving context to the canonical callInfo
// (e.g. PCAP links published after the call has ended) and signals the
// handler that the post-call context has been recorded. Does not touch the
// dirty bit: this is a terminal post-call signal, not a regular flush.
func (s *CallState) RecordCallContext(appendInfo func(info *livekit.SIPCallInfo)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if appendInfo != nil {
		appendInfo(s.callInfo)
	}
	s.handler.HandleCallContextRecorded(s.callInfo)
}

func (s *CallState) Flush() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.dirty {
		return
	}
	s.flushLocked()
}

func (s *CallState) ForceFlush() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.flushLocked()
}

// flushLocked sends the current callInfo through the handler. Caller must
// hold s.mu. Retry/resend semantics live in the handler; CallState clears
// dirty unconditionally.
func (s *CallState) flushLocked() {
	s.handler.HandleUpdate(s.callInfo)
	s.dirty = false
}

// EmitSignalingEvent stamps ev with the call's identifiers (and the transfer
// ID, for a transfer event) and passes it to the handler, if the handler
// accepts signaling events. Events with a zero Time are dropped. Safe to call
// on a nil CallState.
func (s *CallState) EmitSignalingEvent(ev SignalingEvent) {
	if s == nil || ev.Time.IsZero() {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.emitLocked(ev)
}

// emitLocked is EmitSignalingEvent for a caller that holds s.mu. A transfer
// event without a TransferID gets the ID of the latest transfer.
func (s *CallState) emitLocked(ev SignalingEvent) {
	h, ok := s.handler.(SignalingEventHandler)
	if !ok {
		return
	}
	if ev.TransferID == "" && isTransferEvent(ev.Type) {
		ev.TransferID = s.lastTransferID
	}
	ev.CallID = s.callInfo.CallId
	ev.SIPCallID = s.callInfo.SipCallId
	ev.Direction = s.callInfo.CallDirection
	ev.TrunkID = s.callInfo.TrunkId
	ev.RoomID = s.callInfo.RoomId
	// A dispatch event reports its own lookup's rule, empty if none matched.
	if ev.Type != EventCallDispatched {
		ev.DispatchRuleID = s.callInfo.DispatchRuleId
	}
	h.HandleSignalingEvent(ev)
}
