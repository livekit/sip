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
	"sync"
	"time"

	"github.com/frostbyte73/core"

	"github.com/livekit/media-sdk/rtp"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
	"github.com/livekit/protocol/utils/guid"
	lksdk "github.com/livekit/server-sdk-go/v2"

	"github.com/livekit/sip/pkg/h323/call"
	"github.com/livekit/sip/pkg/h323/h225"
	"github.com/livekit/sip/pkg/h323/h245"
	"github.com/livekit/sip/pkg/h323/q931"
	"github.com/livekit/sip/pkg/registrar"
	"github.com/livekit/sip/pkg/stats"
)

// Calls to H.323 endpoints: the callee legs of extension calls whose devices are H.323. Like a
// SIP callee leg, the leg joins the room as "dialing", rings, and once the endpoint answers its
// audio is published to the room and the room's audio is sent to it.

// h323DialParams describe a call to a registered H.323 endpoint.
type h323DialParams struct {
	ID              LocalTag
	EndpointID      string
	Callee          string // the extension dialed
	Caller          registrar.Caller
	Room            RoomConfig
	RingingTimeout  time.Duration
	MaxCallDuration time.Duration
	ProjectID       string
}

// h323OutboundCall is a call to an H.323 endpoint, in a room.
type h323OutboundCall struct {
	cm      *callManager
	env     *h323Env
	p       h323DialParams
	log     logger.Logger
	mon     *stats.CallMonitor
	state   *CallState
	media   MediaPort
	lkRoom  RoomInterface
	stats   Stats
	codecs  []h245.AudioCodec
	endCall chan EndCall
	stopped core.Fuse

	mu       sync.Mutex
	caller   *call.Caller
	status   int // the SIP status of a failure
	answered bool
	callDur  func() time.Duration
	video    callVideo
}

var errH323Disabled = errors.New("H.323 calls are not enabled")

// sipStatusForCause maps the Q.850 cause an endpoint gave to a SIP status.
func sipStatusForCause(cause byte) int {
	switch cause {
	case q931.CauseUserBusy:
		return 486
	case 18, q931.CauseNoAnswer:
		return 480
	case q931.CauseCallRejected:
		return 603
	case q931.CauseUnallocatedNumber, q931.CauseNoRouteToDest:
		return 404
	}
	return 480
}

func h323SIPStatus(code int, reason string) error {
	return &livekit.SIPStatus{Code: livekit.SIPStatusCode(code), Status: reason}
}

// newH323Outbound prepares a call to an H.323 endpoint: its media port, and its participant,
// which joins the room as dialing.
func (cm *callManager) newH323Outbound(ctx context.Context, log logger.Logger, p h323DialParams) (*h323OutboundCall, error) {
	env := cm.h323Env()
	if env == nil {
		return nil, h323SIPStatus(480, errH323Disabled.Error())
	}
	if p.MaxCallDuration <= 0 || p.MaxCallDuration > maxCallDuration {
		p.MaxCallDuration = maxCallDuration
	}
	if p.RingingTimeout <= 0 {
		p.RingingTimeout = defaultRingingTimeout
	}
	domain := cm.registrar.Domain()
	log = log.WithValues("callID", p.ID, "protocol", "h323", "direction", "outbound", "room", p.Room.RoomName,
		"participant", p.Room.Participant.Identity)
	h := &h323OutboundCall{
		cm:      cm,
		env:     env,
		p:       p,
		log:     log,
		mon:     cm.mon.NewCall(stats.Outbound, domain, domain),
		endCall: make(chan EndCall, 1),
	}
	h.stats.Update()
	initial := &livekit.SIPCallInfo{
		CallId:                string(p.ID),
		Region:                cm.region,
		RoomName:              p.Room.RoomName,
		ParticipantIdentity:   p.Room.Participant.Identity,
		ParticipantAttributes: p.Room.Participant.Attributes,
		CallDirection:         livekit.SIPCallDirection_SCD_OUTBOUND,
		FromUri:               &livekit.SIPUri{User: p.Caller.Extension, Host: domain},
		ToUri:                 &livekit.SIPUri{User: p.Callee, Host: domain},
		CreatedAtNs:           time.Now().UnixNano(),
		CallStatus:            livekit.SIPCallStatus_SCS_CALL_INCOMING,
	}
	h.state = NewCallState(cm.getStateHandler(p.ProjectID, nil, initial), initial)

	mconf, err := newMediaConfig(&livekit.SIPMediaConfig{}, cm.conf.MediaTimeout)
	if err != nil {
		return nil, err
	}
	if h.codecs = h323AllowedCodecs(mconf.Codecs); len(h.codecs) == 0 {
		return nil, errors.New("no H.323 codec enabled")
	}
	if h.media, err = cm.newH323MediaPort(log, h.mon, &h.stats, mconf, videoOptions(cm.conf, nil)); err != nil {
		h.close(EndCall{Status: callDropped, Term: stats.ServerError("media-failed"), Reason: livekit.DisconnectReason_MEDIA_FAILURE, Report: err})
		return nil, err
	}
	rconf := p.Room
	rconf.JitterBuf = SelectValueBool(cm.conf.EnableJitterBuffer, cm.conf.EnableJitterBufferProb)
	attrs := make(map[string]string, len(rconf.Participant.Attributes)+2)
	for k, v := range rconf.Participant.Attributes {
		attrs[k] = v
	}
	attrs[livekit.AttrSIPCallStatus] = CallDialing.Attribute()
	attrs["h323.endpointID"] = p.EndpointID
	rconf.Participant.Attributes = attrs
	h.lkRoom = cm.getRoom(log, &h.stats.Room)
	if err := h.lkRoom.Connect(ctx, cm.conf, cm.withPreferredRegion(rconf)); err != nil {
		h.close(EndCall{Status: callDropped, Term: stats.ServerError("join-failed"), Reason: livekit.DisconnectReason_JOIN_FAILURE, Report: err})
		return nil, fmt.Errorf("joining room: %w", err)
	}
	if err := registerCallRPC(h.lkRoom, h); err != nil {
		log.Warnw("cannot register call RPC", err)
	}
	cm.cmu.Lock()
	cm.h323Outbound[p.ID] = h
	cm.cmu.Unlock()
	return h, nil
}

// Dial calls the endpoint and waits until it answers and media is agreed. Cancelling ctx before
// then releases the call (SIP's CANCEL).
func (h *h323OutboundCall) Dial(ctx context.Context) error {
	if h.stopped.IsBroken() {
		return errors.New("call ended")
	}
	h.mon.InviteReq()
	h.mon.CallStart()
	local, rtcp, err := h.cm.h323LocalMedia(h.media)
	if err != nil {
		return h.fail(err)
	}
	callID := call.NewCallIdentifier()
	h.log = h.log.WithValues("h323CallID", fmt.Sprintf("%x", callID[:]))
	conn, err := h.env.dir.Reach(ctx, h.p.EndpointID, callID)
	if err != nil {
		if ctx.Err() != nil {
			return h.fail(ctx.Err())
		}
		return h.fail(fmt.Errorf("endpoint not reached: %v: %w", err, h323SIPStatus(480, "Unreachable")))
	}

	var calling []h225.AliasAddress
	if a := h225.DialedDigits(h.p.Caller.Extension); h225.ValidAlias(a) {
		calling = append(calling, a)
	}
	if a := h225.H323ID(h.p.Caller.DisplayName); h.p.Caller.DisplayName != "" && h225.ValidAlias(a) {
		calling = append(calling, a)
	}
	called := []h225.AliasAddress{h225.H323ID(h.p.Callee)}
	if a := h225.DialedDigits(h.p.Callee); h225.ValidAlias(a) {
		called = []h225.AliasAddress{a}
	}
	audio := make([]h245.Audio, 0, len(h.codecs))
	for _, c := range h.codecs {
		audio = append(audio, h245.Audio{Codec: c, Frames: 20})
	}
	name := h.p.Caller.DisplayName
	if name == "" {
		name = h.p.Caller.Extension
	}
	c, err := call.Dial(ctx, call.DialParams{
		Conn:           conn,
		Calling:        calling,
		DisplayName:    name,
		Called:         called,
		CallIdentifier: callID,
		LocalRTP:       local,
		LocalRTCP:      rtcp,
		Codecs:         audio,
		NoFastStart:    true,
		NoTunneling:    true,
		Video:          h.cm.h323LocalVideo(h.media),
		H245Bind:       h.env.conf.H245Bind,
		H245Advertise:  h.env.conf.H245Advertise,
		SignalAddress:  h.env.dir.CallSignalAddress(),
		Vendor:         h.env.conf.Vendor,
		Log:            h.log,
	})
	if err != nil {
		_ = conn.Close()
		return h.fail(fmt.Errorf("sending Setup: %v: %w", err, h323SIPStatus(480, "Setup failed")))
	}
	h.mu.Lock()
	h.caller = c
	h.mu.Unlock()
	h.log.Infow("H.323 call placed")

	// Ring until the endpoint answers.
	timer := time.NewTimer(h.p.RingingTimeout)
	defer timer.Stop()
	alerting := c.Alerting()
	answered := false
	for !answered {
		select {
		case <-alerting:
			alerting = nil
			h.log.Infow("H.323 endpoint ringing")
			h.setStatus(CallRinging)
			h.state.Update(func(info *livekit.SIPCallInfo) { info.CallStatus = livekit.SIPCallStatus_SCS_CALL_INCOMING })
		case <-c.Connected():
			answered = true
		case <-c.Done():
			r := c.EndReason()
			code := sipStatusForCause(r.Cause)
			return h.fail(fmt.Errorf("endpoint ended the call (cause %d): %w", r.Cause, h323SIPStatus(code, r.Reason)))
		case <-timer.C:
			c.Release(q931.CauseNoAnswer)
			return h.fail(fmt.Errorf("no answer: %w", h323SIPStatus(480, "No answer")))
		case <-ctx.Done():
			c.Release(q931.CauseNormalClearing)
			return h.fail(ctx.Err())
		case <-h.lkRoom.Closed():
			c.Release(q931.CauseNormalClearing)
			return h.fail(errors.New("room closed"))
		case end := <-h.endCall:
			c.Release(q931.CauseNormalClearing)
			h.close(end)
			return errors.New("call ended")
		}
	}
	m, err := c.Wait(ctx)
	if err != nil {
		c.Release(q931.CauseNormalUnspecified)
		return h.fail(fmt.Errorf("media negotiation: %v: %w", err, h323SIPStatus(488, "Media negotiation failed")))
	}
	if err := h.cm.h323ConfigureMedia(h.log, h.media, h.state, m, local); err != nil {
		c.Release(q931.CauseNormalUnspecified)
		return h.fail(fmt.Errorf("media: %v: %w", err, h323SIPStatus(488, "Media failed")))
	}
	h323WireRoom(h.lkRoom, h.media)
	inbound, err := h.lkRoom.GetInboundAudioWriter()
	if err != nil {
		c.Release(q931.CauseTemporaryFailure)
		return h.fail(err)
	}
	if old := h.media.WriteInboundAudioTo(inbound); old != nil {
		old.Close()
	}
	if old := h.media.WriteInboundDTMFTo(h.lkRoom.GetInboundDTMFWriter(rtp.DefClockRate)); old != nil {
		old.Close()
	}
	h.lkRoom.Subscribe()
	h.setStatus(CallActive)
	vctx, vcancel := context.WithCancel(context.Background())
	go func() {
		<-h.stopped.Watch()
		vcancel()
	}()
	go h323StartVideo(vctx, h.log, h.media, h.lkRoom, &h.video, c)
	h.mon.InviteAccept()
	h.mu.Lock()
	h.answered = true
	h.callDur = h.mon.CallDur()
	h.mu.Unlock()
	h.state.Update(func(info *livekit.SIPCallInfo) {
		info.CallStatus = livekit.SIPCallStatus_SCS_ACTIVE
		info.StartedAtNs = time.Now().UnixNano()
		if r := h.lkRoom.Room(); r != nil {
			info.RoomId = r.SID()
		}
	})
	h.log.Infow("H.323 call answered")
	return nil
}

// fail ends a call that was not answered, and returns the error for the caller of Dial.
func (h *h323OutboundCall) fail(err error) error {
	res := classifyInviteError(err)
	if st, ok := errors.AsType[*livekit.SIPStatus](err); ok {
		h.mu.Lock()
		h.status = int(st.Code)
		h.mu.Unlock()
	}
	h.log.Infow("H.323 call failed", "error", err.Error())
	h.close(res.EndCall)
	return res.returnErr
}

// WaitClose runs the answered call until it ends.
func (h *h323OutboundCall) WaitClose(ctx context.Context) {
	h.mu.Lock()
	c := h.caller
	h.mu.Unlock()
	roomDTMF := h.lkRoom.GetInboundDTMFWriter(rtp.DefClockRate)
	ticker := time.NewTicker(stateUpdateTick)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			h.state.ForceFlush()
		case d := <-c.DTMF():
			if err := roomDTMF.WriteSample(d); err != nil {
				h.log.Debugw("cannot forward DTMF", "error", err.Error())
			}
		case <-c.Done():
			h.close(EndCall{Status: CallHangup, Term: stats.Success("hangup"), Reason: livekit.DisconnectReason_CLIENT_INITIATED})
			return
		case <-ctx.Done():
			h.close(EndCall{Status: CallHangup, Term: stats.ClientError("max-duration"), Reason: livekit.DisconnectReason_CLIENT_INITIATED})
			return
		case end := <-h.endCall:
			h.close(end)
			return
		case <-h.lkRoom.Closed():
			reason := h.lkRoom.ClosedReason()
			h.close(EndCall{Status: callDropped, Term: terminationFromRoomDisconnect(reason), Reason: disconnectReasonFromRoomClose(reason)})
			return
		case <-h.media.MediaTimeout():
			h.log.Warnw("H.323 call media timeout", nil)
			h.close(EndCall{Status: callHangupMedia, Term: stats.ClientError("media-timeout"), Reason: livekit.DisconnectReason_MEDIA_FAILURE})
			return
		case <-h.stopped.Watch():
			return
		}
	}
}

func (h *h323OutboundCall) setStatus(v CallStatus) {
	if h.lkRoom == nil {
		return
	}
	if r := h.lkRoom.Room(); r != nil {
		r.LocalParticipant.SetAttributes(map[string]string{livekit.AttrSIPCallStatus: v.Attribute()})
	}
}

// EndCall ends the call from the room (lk.sip.EndCall).
func (h *h323OutboundCall) EndCall(_ context.Context, _ map[string]string) error {
	select {
	case h.endCall <- EndCall{Status: CallHangup, Term: stats.Success("rpc"), Reason: livekit.DisconnectReason_CLIENT_INITIATED}:
	default:
	}
	return nil
}

// CloseWith ends the call (pbxCallee).
func (h *h323OutboundCall) CloseWith(_ context.Context, end EndCall) bool { return h.close(end) }

// Closed is closed when the call has ended (pbxCallee).
func (h *h323OutboundCall) Closed() <-chan struct{} { return h.stopped.Watch() }

// Participant is the call's participant (pbxCallee).
func (h *h323OutboundCall) Participant() ParticipantInfo {
	if h.lkRoom == nil {
		return ParticipantInfo{}
	}
	return h.lkRoom.Participant()
}

func (h *h323OutboundCall) room() *lksdk.Room {
	if h.lkRoom == nil {
		return nil
	}
	return h.lkRoom.Room()
}

func (h *h323OutboundCall) finalStatus() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.status
}

// Shutdown ends the call when the service stops.
func (h *h323OutboundCall) Shutdown() {
	h.close(EndCall{Status: callDropped, Term: stats.ServerError("shutdown"), Reason: livekit.DisconnectReason_SERVER_SHUTDOWN})
}

func (h *h323OutboundCall) close(end EndCall) bool {
	done := false
	h.stopped.Once(func() {
		done = true
		h.log.Infow("closing H.323 outbound call", "status", end.Status, "result", string(end.Term.Result), "reason", end.Term.Reason)
		h.mon.CallTerminate(end.Term)
		h.mu.Lock()
		c, callDur := h.caller, h.callDur
		h.mu.Unlock()
		if c != nil {
			c.Hangup()
		}
		h.video.close()
		if h.media != nil {
			h.media.Close()
		}
		if h.lkRoom != nil {
			_ = h.lkRoom.CloseWithReason(end.Reason)
		}
		h.mon.CallEnd()
		if callDur != nil {
			callDur()
		}
		h.cm.cmu.Lock()
		delete(h.cm.h323Outbound, h.p.ID)
		h.cm.cmu.Unlock()
		h.state.Update(func(info *livekit.SIPCallInfo) {
			if err := end.Report; err != nil && info.Error == "" {
				info.Error = err.Error()
			}
			if info.Error != "" {
				info.CallStatus = livekit.SIPCallStatus_SCS_ERROR
			} else {
				info.CallStatus = livekit.SIPCallStatus_SCS_DISCONNECTED
			}
			info.DisconnectReason = end.Reason
			info.EndedAtNs = time.Now().UnixNano()
		})
		if h.cm.handler != nil {
			go h.cm.handler.OnSessionEnd(context.Background(), &CallIdentifier{
				ProjectID: h.p.ProjectID,
				CallID:    string(h.p.ID),
			}, h.state, end.Term.Reason)
		}
	})
	return done
}

// dialH323 runs a callee leg to an H.323 device until it answers or fails.
func (p *pbxCall) dialH323(ctx context.Context, leg *pbxLeg) {
	b := leg.binding
	id := LocalTag(guid.New("SCL_"))
	identity, name, attrs := p.legParticipant(b, string(id))
	log := p.log.WithValues("device", b.Contact, "endpointID", b.DeviceID, "protocol", "h323")
	c, err := p.cm.newH323Outbound(ctx, log, h323DialParams{
		ID:         id,
		EndpointID: b.DeviceID,
		Callee:     p.callee,
		Caller:     p.caller,
		Room: RoomConfig{
			WsUrl:       p.legWsURL(),
			RoomName:    p.room,
			Participant: ParticipantConfig{Identity: identity, Name: name, Attributes: attrs},
		},
		RingingTimeout:  p.cm.registrar.Config().RingingTimeout,
		MaxCallDuration: p.maxCallDur,
		ProjectID:       p.projectID,
	})
	if err == nil {
		p.mu.Lock()
		leg.call = c
		p.mu.Unlock()
		if err = c.Dial(ctx); err == nil {
			go func() {
				wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), c.p.MaxCallDuration)
				defer cancel()
				c.WaitClose(wctx)
			}()
		}
	}
	p.legDone(log, leg, err)
}
