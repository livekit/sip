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
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
	"github.com/livekit/protocol/rpc"
	"github.com/livekit/protocol/utils/guid"
	lksdk "github.com/livekit/server-sdk-go/v2"
	"github.com/livekit/sipgo/sip"

	"github.com/livekit/sip/pkg/registrar"
	"github.com/livekit/sip/pkg/stats"
)

// An extension call connects two registered endpoints through a LiveKit room named after the
// caller (room_prefix + caller extension), so WebRTC users can join the same call:
//
//   - the caller's INVITE joins the room like any inbound call, but with a dispatch built here
//     rather than by LiveKit dispatch rules, and it keeps ringing until the callee answers;
//   - each of the callee's registered devices is dialed into the same room (forking); the first
//     to answer wins and the others are cancelled;
//   - like a phone call, when either side hangs up the other is hung up too, unless someone
//     other than SIP endpoints (a WebRTC user, an agent) is still in the room.

// Attributes set on extension call participants.
const (
	AttrPBXCall      = "sip.pbx"
	AttrPBXCaller    = "sip.pbx.caller"
	AttrPBXCallee    = "sip.pbx.callee"
	AttrPBXExtension = "sip.pbx.extension"
)

// pbxCall is one extension call: the caller's leg (SIP or H.323; none when a room calls the
// extension) and the callee legs.
type pbxCall struct {
	cm       *callManager
	log      logger.Logger
	caller   registrar.Caller
	callee   string
	bindings []*registrar.Binding
	room     string
	callID   string // the caller's call ID, to name participants

	// For calls from a room (CreateSIPParticipant): the participant the request asked for, and
	// where the room is. With one device, its leg takes the requested identity.
	fromRoom   bool
	identity   string
	name       string
	attrs      map[string]string
	wsURL      string
	projectID  string
	maxCallDur time.Duration

	answered chan struct{}       // closed when a callee leg answers
	failed   chan sip.StatusCode // receives the status for the caller when every leg failed

	mu         sync.Mutex
	legs       []*pbxLeg
	winner     pbxCallee
	callerUp   bool // the caller's leg is connected
	callerGone bool
	done       bool // answered, or failed, or abandoned by the caller
	hangCaller func()
}

// pbxCallee is a callee leg's call: SIP (*outboundCall) or H.323 (*h323OutboundCall).
type pbxCallee interface {
	CloseWith(ctx context.Context, end EndCall) bool
	Closed() <-chan struct{}
	Participant() ParticipantInfo
	// room is the leg's room connection, nil when it is gone.
	room() *lksdk.Room
	// finalStatus is the SIP status the leg failed with (0 when unknown).
	finalStatus() int
}

type pbxLeg struct {
	binding *registrar.Binding
	cancel  context.CancelFunc
	call    pbxCallee
	status  int // final SIP status, once the leg failed
	ended   bool
}

// extensionBindings returns the live devices, SIP and H.323, registered for a number.
//
// Numbers are unique across extensions and meeting rooms, whichever kind of endpoint (SIP,
// H.323, WebRTC) uses them. So every call from a registered endpoint or a room is routed the
// same way: a number with registered devices is an extension call (ring them through a room);
// anything else is a meeting, which the dispatch rules route.
func (cm *callManager) extensionBindings(ctx context.Context, number string) ([]*registrar.Binding, error) {
	if cm.registrar == nil || number == "" {
		return nil, nil
	}
	return cm.registrar.LookupAll(ctx, number)
}

// pbxIdentity is a participant identity for one side of one call: an extension may be in a call
// twice (e.g. calling from two devices), and identities must be unique in a room.
func pbxIdentity(ext, callID string) string {
	id := callID
	if i := strings.LastIndexByte(id, '_'); i >= 0 {
		id = id[i+1:]
	}
	if len(id) > 8 {
		id = id[:8]
	}
	return "sip_" + ext + "_" + id
}

// newPBXCall prepares an extension call from caller to callee's live bindings.
// A device calling its own extension rings the extension's other devices only: self tells the
// calling device's bindings.
func (cm *callManager) newPBXCall(log logger.Logger, caller registrar.Caller, callee string, bindings []*registrar.Binding, self func(b *registrar.Binding) bool, callID string) *pbxCall {
	if callee == caller.Extension && self != nil {
		others := make([]*registrar.Binding, 0, len(bindings))
		for _, b := range bindings {
			if !self(b) {
				others = append(others, b)
			}
		}
		bindings = others
	}
	return &pbxCall{
		cm:       cm,
		log:      log.WithComponent("pbx").WithValues("caller", caller.Extension, "callee", callee),
		caller:   caller,
		callee:   callee,
		bindings: bindings,
		room:     cm.registrar.Config().RoomPrefix + caller.Extension,
		callID:   callID,
		answered: make(chan struct{}),
		failed:   make(chan sip.StatusCode, 1),
	}
}

// dispatch is the caller leg's dispatch: join the caller's room, ring while the callee rings.
// The room connection signs the participant's SIP token itself (no Token is set), with the
// service's API key, as for any call LiveKit did not dispatch.
func (p *pbxCall) dispatch() (CallDispatch, error) {
	identity := pbxIdentity(p.caller.Extension, p.callID)
	name := p.caller.Extension
	if p.caller.DisplayName != "" {
		name = p.caller.DisplayName + " (" + p.caller.Extension + ")"
	}
	attrs := map[string]string{
		AttrPBXCall:      "true",
		AttrPBXCaller:    p.caller.Extension,
		AttrPBXCallee:    p.callee,
		AttrPBXExtension: p.caller.Extension,
	}
	conf := p.cm.registrar.Config()
	return CallDispatch{
		Result: DispatchAccept,
		Room: RoomConfig{
			WsUrl:    p.cm.conf.WsUrl,
			RoomName: p.room,
			Participant: ParticipantConfig{
				Identity:   identity,
				Name:       name,
				Attributes: attrs,
			},
		},
		RingingTimeout:       conf.RingingTimeout + 5*time.Second, // the legs time out first
		RingingTimeoutStatus: livekit.SIPStatusCode_SIP_STATUS_TEMPORARILY_UNAVAILABLE,
	}, nil
}

func sipTransportOf(t string) livekit.SIPTransport {
	switch strings.ToLower(t) {
	case "tcp":
		return livekit.SIPTransport_SIP_TRANSPORT_TCP
	case "tls":
		return livekit.SIPTransport_SIP_TRANSPORT_TLS
	case "udp":
		return livekit.SIPTransport_SIP_TRANSPORT_UDP
	}
	return livekit.SIPTransport_SIP_TRANSPORT_AUTO
}

// ring starts every callee leg. The caller's leg must have joined the room.
func (p *pbxCall) ring(ctx context.Context, hangCaller func()) {
	p.mu.Lock()
	p.callerUp = true
	p.hangCaller = hangCaller
	if len(p.bindings) == 0 {
		p.finishLocked(sip.StatusBusyHere)
		p.mu.Unlock()
		return
	}
	for _, b := range p.bindings {
		lctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		leg := &pbxLeg{binding: b, cancel: cancel}
		p.legs = append(p.legs, leg)
		go p.dial(lctx, leg)
	}
	p.mu.Unlock()
	p.log.Infow("ringing extension", "room", p.room, "devices", len(p.bindings))
}

// newPBXRoomCall prepares a call from a room to an extension (CreateSIPParticipant to a
// registered extension of our domain): its devices are dialed into the room, without a caller
// leg.
func (cm *callManager) newPBXRoomCall(log logger.Logger, req *rpc.InternalCreateSIPParticipantRequest, caller registrar.Caller, callee string, bindings []*registrar.Binding) *pbxCall {
	p := cm.newPBXCall(log, caller, callee, bindings, nil, req.SipCallId)
	p.room = req.RoomName
	p.fromRoom = true
	p.identity = req.ParticipantIdentity
	p.name = req.ParticipantName
	p.attrs = req.ParticipantAttributes
	p.wsURL = req.WsUrl
	p.projectID = req.ProjectId
	p.maxCallDur = req.MaxCallDuration.AsDuration()
	p.callerUp = true
	p.log = p.log.WithValues("room", p.room)
	return p
}

// legParticipant is the identity, name and attributes of a callee leg's participant.
func (p *pbxCall) legParticipant(b *registrar.Binding, sipCallID string) (string, string, map[string]string) {
	identity := pbxIdentity(p.callee, sipCallID)
	attrs := map[string]string{
		AttrPBXCall:      "true",
		AttrPBXCaller:    p.caller.Extension,
		AttrPBXCallee:    p.callee,
		AttrPBXExtension: p.callee,
	}
	name := p.callee
	if b.DisplayName != "" {
		name = b.DisplayName + " (" + p.callee + ")"
	}
	if p.fromRoom {
		if p.identity != "" && len(p.bindings) == 1 {
			identity = p.identity
		}
		if p.name != "" {
			name = p.name
		}
		for k, v := range p.attrs {
			if _, ok := attrs[k]; !ok {
				attrs[k] = v
			}
		}
	}
	return identity, name, attrs
}

// legWsURL is where the callee legs join the room.
func (p *pbxCall) legWsURL() string {
	if p.wsURL != "" {
		return p.wsURL
	}
	return p.cm.conf.WsUrl
}

// dial runs one callee leg until it answers or fails.
func (p *pbxCall) dial(ctx context.Context, leg *pbxLeg) {
	if leg.binding.Protocol == registrar.ProtocolH323 {
		p.dialH323(ctx, leg)
		return
	}
	b := leg.binding
	conf := p.cm.registrar.Config()
	domain := p.cm.registrar.Domain()
	sipCallID := guid.New("SCL_")
	identity, name, attrs := p.legParticipant(b, sipCallID)
	log := p.log.WithValues("device", b.Contact, "destination", b.Received, "transport", b.Transport)
	dest, _, ok := registrar.DestinationOf(b)
	if !ok {
		dest = ""
	}
	req := &rpc.InternalCreateSIPParticipantRequest{
		SipCallId:     sipCallID,
		SipRequestUri: &livekit.SIPRequestDest{Uri: &livekit.SIPRequestDest_Raw{Raw: b.Contact}},
		SipToHeader:   &livekit.SIPNamedDest{Uri: &livekit.SIPNamedDest_Raw{Raw: "sip:" + p.callee + "@" + domain}},
		SipFromHeader: &livekit.SIPNamedDest{
			DisplayName: p.caller.DisplayName,
			Uri:         &livekit.SIPNamedDest_Raw{Raw: "sip:" + p.caller.Extension + "@" + domain},
		},
		Transport:             sipTransportOf(b.Transport),
		RoomName:              p.room,
		ParticipantIdentity:   identity,
		ParticipantName:       name,
		ParticipantAttributes: attrs,
		WsUrl:                 p.legWsURL(),
		ProjectId:             p.projectID,
		RingingTimeout:        durationpb.New(conf.RingingTimeout),
		WaitUntilAnswered:     true,
	}
	if p.maxCallDur > 0 {
		req.MaxCallDuration = durationpb.New(p.maxCallDur)
	}
	_, err := p.cm.createSIPParticipantWith(ctx, req, &outboundOptions{
		destination: dest,
		onCall: func(c *outboundCall) {
			p.mu.Lock()
			leg.call = c
			p.mu.Unlock()
		},
	})
	p.legDone(log, leg, err)
}

// legDone records the outcome of a leg's dialing.
func (p *pbxCall) legDone(log logger.Logger, leg *pbxLeg, err error) {
	if err != nil {
		status := int(sip.StatusTemporarilyUnavailable)
		p.mu.Lock()
		if leg.call != nil {
			if s := leg.call.finalStatus(); s >= 300 {
				status = s
			}
		}
		p.mu.Unlock()
		log.Infow("callee device did not answer", "status", status, "error", err)
		p.legFailed(leg, status)
		return
	}
	p.legAnswered(leg)
}

// legAnswered makes the first answering leg the winner and cancels the others.
func (p *pbxCall) legAnswered(leg *pbxLeg) {
	p.mu.Lock()
	if p.done || p.callerGone {
		// Answered too late: the caller hung up, or another device answered first.
		call := leg.call
		p.mu.Unlock()
		if call != nil {
			call.CloseWith(context.Background(), EndCall{
				Status: CallHangup,
				Term:   stats.Success("answered elsewhere"),
				Reason: livekit.DisconnectReason_CLIENT_INITIATED,
			})
		}
		return
	}
	p.winner = leg.call
	p.done = true
	others := make([]*pbxLeg, 0, len(p.legs))
	for _, l := range p.legs {
		if l != leg && !l.ended {
			others = append(others, l)
		}
	}
	close(p.answered)
	winner := p.winner
	p.mu.Unlock()

	p.log.Infow("extension answered", "device", leg.binding.Contact)
	for _, l := range others {
		l.cancel() // CANCELs the ringing INVITE
	}
	if winner != nil {
		go func() {
			<-winner.Closed()
			p.calleeEnded()
		}()
	}
}

// legFailed records a failed leg; when every leg failed, the caller gets their outcome.
func (p *pbxCall) legFailed(leg *pbxLeg, status int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	leg.ended, leg.status = true, status
	if p.done {
		return
	}
	statuses := make([]int, 0, len(p.legs))
	for _, l := range p.legs {
		if !l.ended {
			return // still ringing elsewhere
		}
		statuses = append(statuses, l.status)
	}
	p.finishLocked(callerStatusFor(statuses))
}

func (p *pbxCall) finishLocked(status sip.StatusCode) {
	if p.done {
		return
	}
	p.done = true
	p.failed <- status
}

// callerStatusFor maps the callee devices' final responses to the caller's: busy if any device
// was busy or declined, otherwise unavailable.
func callerStatusFor(statuses []int) sip.StatusCode {
	for _, s := range statuses {
		switch s {
		case int(sip.StatusBusyHere), 600, 603:
			return sip.StatusBusyHere
		}
	}
	return sip.StatusTemporarilyUnavailable
}

// cancel abandons a call that was not answered: every ringing leg is cancelled.
func (p *pbxCall) cancel() {
	p.mu.Lock()
	p.done = true
	legs := make([]*pbxLeg, len(p.legs))
	copy(legs, p.legs)
	p.mu.Unlock()
	for _, l := range legs {
		l.cancel()
	}
}

// othersInRoom reports whether anyone other than SIP endpoints is in the room.
func othersInRoom(room *lksdk.Room) bool {
	if room == nil {
		return false
	}
	for _, rp := range room.GetRemoteParticipants() {
		if rp.Kind() != lksdk.ParticipantSIP {
			return true
		}
	}
	return false
}

// callerEnded runs when the caller's leg closes.
func (p *pbxCall) callerEnded() {
	p.mu.Lock()
	if p.callerGone {
		p.mu.Unlock()
		return
	}
	p.callerGone = true
	winner, answered := p.winner, p.done && p.winner != nil
	p.mu.Unlock()
	if !answered {
		p.cancel()
		return
	}
	if othersInRoom(winner.room()) {
		p.log.Infow("caller hung up; others remain in the room, keeping the callee")
		return
	}
	p.log.Infow("caller hung up; hanging up the callee")
	winner.CloseWith(context.Background(), EndCall{
		Status: CallHangup,
		Term:   stats.Success("other party hung up"),
		Reason: livekit.DisconnectReason_CLIENT_INITIATED,
	})
}

// calleeEnded runs when the answered callee leg closes.
func (p *pbxCall) calleeEnded() {
	p.mu.Lock()
	gone, hang, winner := p.callerGone, p.hangCaller, p.winner
	p.mu.Unlock()
	if gone || hang == nil {
		return
	}
	var room *lksdk.Room
	if winner != nil {
		room = winner.room()
	}
	if othersInRoom(room) {
		p.log.Infow("callee hung up; others remain in the room, keeping the caller")
		return
	}
	p.log.Infow("callee hung up; hanging up the caller")
	hang()
}

// waitAnswer keeps the caller ringing until a callee device answers. It returns false when the
// call ended instead (the caller has been answered with an error, or hung up).
func (c *inboundCall) waitAnswer(ctx context.Context, timeout time.Duration, timeoutStatus sip.StatusCode) (bool, error) {
	p := c.pbx
	p.ring(ctx, func() {
		c.close(context.Background(), EndCall{
			Status: CallHangup,
			Term:   stats.Success("other party hung up"),
			Reason: livekit.DisconnectReason_CLIENT_INITIATED,
		})
	})
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-p.answered:
		return true, nil
	case status := <-p.failed:
		c.log().Infow("extension call not answered", "status", int(status))
		c.close(ctx, EndCall{
			Status: callRejected,
			Term:   stats.ClientError(fmt.Sprintf("callee-%d", status)),
			Reason: livekit.DisconnectReason_USER_UNAVAILABLE,
			Code:   status,
		})
		return false, nil
	case <-c.cc.Cancelled():
		p.cancel()
		c.closeWithCancelled(ctx)
		return false, nil
	case <-ctx.Done():
		p.cancel()
		c.closeWithHangup(ctx)
		return false, nil
	case <-c.lkRoom.Closed():
		p.cancel()
		c.closeWithHangup(ctx)
		return false, errors.New("room closed")
	case <-c.media.MediaTimeout():
		p.cancel()
		return false, c.mediaTimeout(ctx)
	case end := <-c.endCall:
		p.cancel()
		c.close(ctx, end)
		return false, nil
	case <-timer.C:
		p.cancel()
		c.close(ctx, EndCall{
			Status: callDropped,
			Term:   stats.ClientError("no-answer"),
			Code:   timeoutStatus,
		})
		return false, nil
	}
}
