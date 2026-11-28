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
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"sync/atomic"
	"time"

	msdk "github.com/livekit/media-sdk"
	"github.com/livekit/media-sdk/dtmf"
	"github.com/livekit/media-sdk/res"
	"github.com/livekit/media-sdk/rtp"
	"github.com/livekit/media-sdk/sdp"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
	"github.com/livekit/protocol/rpc"
	"github.com/livekit/protocol/utils/guid"
	"github.com/livekit/psrpc"

	"github.com/livekit/sip/pkg/h323/call"
	"github.com/livekit/sip/pkg/h323/h225"
	"github.com/livekit/sip/pkg/h323/h245"
	"github.com/livekit/sip/pkg/h323/q931"
	"github.com/livekit/sip/pkg/registrar"
	"github.com/livekit/sip/pkg/stats"
)

// H.323 calls. A registered H.323 endpoint calls a room the way a SIP phone does (LiveKit's trunk
// authentication and dispatch rules pick the room), or an extension (extensionBindings: its
// devices ring through the caller's room). Endpoints are called as extension call legs
// (h323_outbound.go). Audio and video go through the same media port (RTP, codecs, jitter
// buffer, video port) and room (mixing, publishing, forwarding, grid) as SIP calls
// (h323_video.go); only the signalling differs: H.225.0 and H.245 (pkg/h323/call) instead of
// SIP and SDP.

// H323Caller is the registered endpoint placing a call.
type H323Caller struct {
	EndpointID  string
	Extension   string
	DisplayName string
}

// H323Directory is the gatekeeper, as calls see it.
type H323Directory interface {
	// CallerOf identifies the registered endpoint placing a call, or returns false when the call
	// does not come from a registered endpoint.
	CallerOf(ctx context.Context, src netip.Addr, callID h225.GUID, endpointID string) (H323Caller, bool)
	// Reach opens the call signalling connection of a call to a registered endpoint (H.460.18
	// behind NAT), and admits its answer.
	Reach(ctx context.Context, endpointID string, callID h225.GUID) (net.Conn, error)
	// CallSignalAddress is our call signalling address, as endpoints reach it.
	CallSignalAddress() netip.AddrPort
}

// h323Env is what calls to H.323 endpoints need: the gatekeeper and our call configuration.
type h323Env struct {
	dir  H323Directory
	conf call.Config
}

// h323Codecs maps H.245 audio capabilities to media-sdk codecs and static payload types.
var h323Codecs = map[h245.AudioCodec]struct {
	name       string
	pt         byte
	sampleRate int
}{
	h245.G722_64k:    {"G722", 9, 16000},
	h245.G711Ulaw64k: {"PCMU", 0, 8000},
	h245.G711Alaw64k: {"PCMA", 8, 8000},
}

// h323TelephoneEventPT is the RFC 2833 payload type announced in our capability set.
const h323TelephoneEventPT = 101

func directCodec(set *msdk.CodecSet, name string, pt byte, sampleRate int) (sdp.CodecInfo, bool) {
	c := sdp.CodecByNameWith(set, name)
	if c == nil {
		return sdp.CodecInfo{}, false
	}
	for _, rate := range []int{sampleRate, rtp.DefClockRate} {
		if info, _, ok := c.Supports(msdk.CodecConfig{SampleRate: rate}); ok {
			return sdp.CodecInfo{Type: pt, Codec: c, Info: info}, true
		}
	}
	return sdp.CodecInfo{}, false
}

// h323MediaConfig is the media configuration of an H.323 call, as SDP negotiation would give it.
func h323MediaConfig(set *msdk.CodecSet, codec h245.AudioCodec, local, remote netip.AddrPort) (*sdp.MediaConfig, error) {
	c, ok := h323Codecs[codec]
	if !ok {
		return nil, fmt.Errorf("unsupported codec %s", codec)
	}
	audio, ok := directCodec(set, c.name, c.pt, c.sampleRate)
	if !ok {
		return nil, fmt.Errorf("codec %s is not enabled", c.name)
	}
	mc := &sdp.MediaConfig{Local: local, Remote: remote}
	mc.Audio.CodecInfo = audio
	if ev, ok := directCodec(set, dtmf.SDPNameOnly, h323TelephoneEventPT, rtp.DefClockRate); ok {
		mc.Audio.DTMF = &ev
	}
	return mc, nil
}

// h323AllowedCodecs are the H.245 codecs a call may use, by our preference, among those enabled.
func h323AllowedCodecs(set *msdk.CodecSet) []h245.AudioCodec {
	var out []h245.AudioCodec
	for _, codec := range h245.Preferred {
		c := h323Codecs[codec]
		if _, ok := directCodec(set, c.name, c.pt, c.sampleRate); ok {
			out = append(out, codec)
		}
	}
	return out
}

// ServeH323 answers H.323 calls accepted by l until it is closed, and lets calls to H.323
// endpoints be placed with the same configuration.
func (cm *callManager) ServeH323(l *call.Listener, dir H323Directory) error {
	cm.cmu.Lock()
	cm.h323 = &h323Env{dir: dir, conf: l.Config()}
	cm.cmu.Unlock()
	return l.Serve(func(c *call.Call) {
		cm.handleH323(c, dir)
	})
}

func (cm *callManager) h323Env() *h323Env {
	cm.cmu.RLock()
	defer cm.cmu.RUnlock()
	return cm.h323
}

// newH323MediaPort is the media port of an H.323 call: no SDP, symmetric RTP.
// video, when set, allocates a video port too.
func (cm *callManager) newH323MediaPort(log logger.Logger, mon *stats.CallMonitor, st *Stats, mconf *sipMediaConfig, video *VideoOptions) (MediaPort, error) {
	return NewMediaPort(log, mon, &MediaOptions{
		IP:                  cm.sconf.MediaIP,
		Ports:               cm.conf.RTPPort,
		MediaTimeoutInitial: cm.conf.MediaTimeoutInitial,
		MediaTimeout:        mconf.MediaTimeout,
		// Endpoints behind NAT declare private addresses: send where their RTP comes from.
		SymmetricRTP:        true,
		Stats:               &st.Port,
		DrainingIdleTimeout: cm.conf.RTPDrainingIdleTimeout,
		DrainingDuration:    cm.conf.RTPDrainingDuration,
		Codecs:              mconf.Codecs,
		DTMFAudio:           cm.conf.AudioDTMF,
		DropAudioDuringDTMF: mconf.DropAudioDuringDTMF,
		Video:               video,
	}, RoomSampleRate)
}

// h323LocalMedia is a media port's RTP and RTCP addresses.
func (cm *callManager) h323LocalMedia(media MediaPort) (rtp, rtcp netip.AddrPort, err error) {
	pp, ok := media.(interface{ Port() int })
	if !ok {
		return rtp, rtcp, errors.New("media port has no local port")
	}
	rtp = netip.AddrPortFrom(cm.sconf.MediaIP, uint16(pp.Port()))
	return rtp, netip.AddrPortFrom(rtp.Addr(), rtp.Port()+1), nil
}

// h323ConfigureMedia configures the media port with the negotiated codec and address.
func (cm *callManager) h323ConfigureMedia(log logger.Logger, media MediaPort, state *CallState, m *call.Media, local netip.AddrPort) error {
	mc, err := h323MediaConfig(h323MediaCodecs(media), m.Codec, local, m.Remote)
	if err != nil {
		return err
	}
	dp, ok := media.(DirectMediaPort)
	if !ok {
		return errors.New("media port cannot be configured without SDP")
	}
	if err := dp.ConfigureDirect(mc); err != nil {
		return err
	}
	log.Infow("H.323 media", "codec", m.Codec.String(), "remote", m.Remote.String(), "fastStart", m.FastStart)
	if state != nil {
		state.DeferUpdate(func(info *livekit.SIPCallInfo) {
			info.AudioCodec = mc.Audio.Info.SDPName()
		})
	}
	media.SetTimeout(cm.conf.MediaTimeoutInitial, cm.conf.MediaTimeout)
	return nil
}

// h323PublishToRoom publishes the endpoint's audio (through proc, when set) and DTMF into the
// room. It returns the room's DTMF writer, for digits the endpoint sends by H.245.
func h323PublishToRoom(room RoomInterface, media MediaPort, proc msdk.PCM16Processor) (msdk.WriteCloser[string], error) {
	inbound, err := room.GetInboundAudioWriter()
	if err != nil {
		return nil, err
	}
	if proc != nil {
		inbound = proc(inbound)
	}
	if old := media.WriteInboundAudioTo(inbound); old != nil {
		old.Close()
	}
	roomDTMF := room.GetInboundDTMFWriter(rtp.DefClockRate)
	if old := media.WriteInboundDTMFTo(roomDTMF); old != nil {
		old.Close()
	}
	return roomDTMF, nil
}

// h323WireRoom plugs the room's audio and DTMF into the media port.
func h323WireRoom(room RoomInterface, media MediaPort) {
	if old := room.WriteOutboundAudioTo(media.GetOutboundAudioWriter()); old != nil {
		old.Close()
	}
	if old := room.WriteOutboundDTMFTo(media.GetOutboundDTMFWriter()); old != nil {
		old.Close()
	}
}

func h323MediaCodecs(media MediaPort) *msdk.CodecSet {
	if mp, ok := media.(*mediaPort); ok {
		return mp.codecs
	}
	return defaultCodecs
}

type h323Call struct {
	cm      *callManager
	c       *call.Call
	id      LocalTag
	log     logger.Logger
	mon     *stats.CallMonitor
	state   *CallState
	info    *rpc.SIPCall
	media   MediaPort
	lkRoom  RoomInterface
	stats   Stats
	endCall chan EndCall
	dtmf    chan dtmf.Event
	done    atomic.Bool
	project string
	pbx     *pbxCall // set for a call to a registered extension
	video   callVideo
}

// EndCall ends the call from the room (lk.sip.EndCall).
func (h *h323Call) EndCall(_ context.Context, _ map[string]string) error {
	select {
	case h.endCall <- EndCall{Status: CallHangup, Term: stats.Indeterminate("end-call-rpc")}:
	default:
	}
	return nil
}

func (cm *callManager) handleH323(c *call.Call, dir H323Directory) {
	s := c.Setup()
	id := LocalTag(guid.New("SCL_"))
	log := cm.log.WithValues("callID", id, "protocol", "h323", "source", s.Source.String(),
		"dialed", s.Destination(), "h323CallID", hex.EncodeToString(s.CallIdentifier[:]), "userAgent", s.Vendor)
	ctx := context.Background()

	if cm.closing.IsBroken() {
		c.Reject(h225.RCGatewayResources, q931.CauseTemporaryFailure)
		return
	}
	caller, ok := dir.CallerOf(ctx, s.Source.Addr(), s.CallIdentifier, s.EndpointID)
	if !ok {
		log.Infow("H.323 call from an endpoint that is not registered, rejected")
		c.Reject(h225.RCSecurityDenied, q931.CauseCallRejected)
		return
	}
	dest := s.Destination()
	ours := true
	if cm.registrar != nil {
		// "52798953@crc.daakia.ai" dials extension 52798953.
		dest, ours = cm.registrar.AliasUser(dest)
	}
	if dest == "" {
		log.Infow("H.323 call without a destination, rejected")
		c.Reject(h225.RCBadFormatAddress, q931.CauseUnallocatedNumber)
		return
	}
	log = log.WithValues("callerExtension", caller.Extension)
	if err := c.Proceeding(); err != nil {
		log.Infow("cannot answer H.323 Setup", "error", err.Error())
		c.Reject(-1, q931.CauseTemporaryFailure)
		return
	}

	// A call to a registered extension rings its devices through the caller's room, as from a
	// SIP phone; anything else (a meeting) goes through the dispatch rules.
	var pbx *pbxCall
	if ours {
		if all, err := cm.extensionBindings(ctx, dest); err != nil {
			log.Warnw("cannot look up extension", err, "extension", dest)
		} else if len(all) > 0 {
			name := caller.DisplayName
			if name == "" {
				name = s.DisplayName
			}
			pbx = cm.newPBXCall(log, registrar.Caller{Extension: caller.Extension, DisplayName: name}, dest, all, func(b *registrar.Binding) bool {
				return b.Protocol == registrar.ProtocolH323 && b.DeviceID == caller.EndpointID
			}, string(id))
		}
	}
	log.Infow("processing H.323 call", "fastStart", len(s.FastStart), "h245Tunneling", s.Tunneling, "extensionCall", pbx != nil)

	domain := ""
	if cm.registrar != nil {
		domain = cm.registrar.Domain()
	}
	h := &h323Call{
		cm:      cm,
		c:       c,
		id:      id,
		log:     log,
		pbx:     pbx,
		mon:     cm.mon.NewCall(stats.Inbound, domain, domain),
		endCall: make(chan EndCall, 1),
		dtmf:    make(chan dtmf.Event, 16),
		info: &rpc.SIPCall{
			LkCallId:  string(id),
			SipCallId: hex.EncodeToString(s.CallIdentifier[:]),
			SourceIp:  s.Source.Addr().String(),
			Address:   &livekit.SIPUri{User: dest, Host: domain},
			From:      &livekit.SIPUri{User: caller.Extension, Host: domain, Ip: s.Source.Addr().String(), Port: uint32(s.Source.Port())},
			To:        &livekit.SIPUri{User: dest, Host: domain},
		},
	}
	h.mon.InviteReq()
	cm.cmu.Lock()
	cm.h323Calls[id] = h
	cm.cmu.Unlock()
	if err := h.run(ctx); err != nil {
		log.Infow("H.323 call failed", "error", err.Error())
	}
}

// reject refuses the call before it is connected, and ends it.
func (h *h323Call) reject(reason int, cause byte, term stats.Termination) {
	h.mon.InviteErrorShort(term)
	h.c.Reject(reason, cause)
	h.close(EndCall{Status: CallHangup, Term: term})
}

// dispatchByRules authenticates the call against the trunks and evaluates the dispatch rules.
// When it returns false, the call has been rejected.
func (h *h323Call) dispatchByRules(ctx context.Context) (CallDispatch, string, bool, error) {
	cm := h.cm
	auth, err := cm.handler.GetAuthCredentials(ctx, h.info)
	if err != nil {
		h.reject(h225.RCGatewayResources, q931.CauseTemporaryFailure, stats.ServerError("auth-error"))
		return CallDispatch{}, "", false, err
	}
	switch auth.Result {
	case AuthAccept:
	case AuthPassword:
		// The trunk asks for digest credentials, which H.323 has no way to give. The endpoint is
		// authenticated by our gatekeeper instead.
		h.log.Debugw("trunk requires a password; the H.323 endpoint is authenticated by its registration")
	case AuthQuotaExceeded:
		h.reject(h225.RCGatewayResources, q931.CauseTemporaryFailure, stats.ClientError("quota"))
		return CallDispatch{}, "", false, psrpc.NewErrorf(psrpc.ResourceExhausted, "quota exceeded")
	default:
		h.reject(h225.RCDestinationRejection, q931.CauseCallRejected, stats.ClientError("no-trunk"))
		return CallDispatch{}, "", false, psrpc.NewErrorf(psrpc.PermissionDenied, "no trunk accepts the call")
	}
	initial := &livekit.SIPCallInfo{
		CallId:        string(h.id),
		Region:        cm.region,
		FromUri:       h.info.From,
		ToUri:         h.info.To,
		CallStatus:    livekit.SIPCallStatus_SCS_CALL_INCOMING,
		CallDirection: livekit.SIPCallDirection_SCD_INBOUND,
		CreatedAtNs:   time.Now().UnixNano(),
		TrunkId:       auth.TrunkID,
		ProviderInfo:  auth.ProviderInfo,
		SipCallId:     h.info.SipCallId,
	}
	h.state = NewCallState(cm.getStateHandler(auth.ProjectID, auth.Observability, initial), initial)

	disp := cm.handler.DispatchCall(ctx, &CallInfo{TrunkID: auth.TrunkID, Call: h.info})
	if disp.ProjectID != "" {
		h.project = disp.ProjectID
		h.log = h.log.WithValues("projectID", disp.ProjectID)
	}
	h.log = h.log.WithValues("sipTrunk", disp.TrunkID, "sipRule", disp.DispatchRuleID, "room", disp.Room.RoomName)
	switch disp.Result {
	case DispatchAccept, DispatchRequestPin:
	case DispatchServiceUnavailable:
		h.reject(h225.RCGatewayResources, q931.CauseTemporaryFailure, stats.ServerError("dispatch-error"))
		return disp, auth.TrunkID, false, psrpc.NewErrorf(psrpc.Unavailable, "dispatch rule evaluation unavailable")
	default:
		h.log.Infow("H.323 call matches no dispatch rule, rejected")
		h.reject(h225.RCUnreachableDestination, q931.CauseUnallocatedNumber, stats.ClientError("no-dispatch"))
		return disp, auth.TrunkID, false, psrpc.NewErrorf(psrpc.NotFound, "no dispatch rule for call")
	}
	return disp, auth.TrunkID, true, nil
}

// pbxDispatch is the dispatch of an extension call: the caller's room, built here.
func (h *h323Call) pbxDispatch() CallDispatch {
	disp, _ := h.pbx.dispatch()
	initial := &livekit.SIPCallInfo{
		CallId:        string(h.id),
		Region:        h.cm.region,
		FromUri:       h.info.From,
		ToUri:         h.info.To,
		CallStatus:    livekit.SIPCallStatus_SCS_CALL_INCOMING,
		CallDirection: livekit.SIPCallDirection_SCD_INBOUND,
		CreatedAtNs:   time.Now().UnixNano(),
		SipCallId:     h.info.SipCallId,
	}
	h.state = NewCallState(h.cm.getStateHandler("", nil, initial), initial)
	h.log = h.log.WithValues("room", disp.Room.RoomName)
	return disp
}

func (h *h323Call) run(ctx context.Context) error {
	defer h.mon.SessionDur()()
	cm := h.cm

	var (
		disp    CallDispatch
		trunkID string
	)
	if h.pbx != nil {
		disp = h.pbxDispatch()
	} else {
		var ok bool
		var err error
		if disp, trunkID, ok, err = h.dispatchByRules(ctx); !ok {
			return err
		}
	}
	if disp.MediaConfig == nil {
		disp.MediaConfig = &livekit.SIPMediaConfig{}
	}
	mconf, err := newMediaConfig(disp.MediaConfig, cm.conf.MediaTimeout)
	if err != nil {
		h.reject(-1, q931.CauseTemporaryFailure, stats.ServerError("media-config-error"))
		return err
	}
	h.state.Update(func(info *livekit.SIPCallInfo) {
		info.TrunkId = disp.TrunkID
		info.DispatchRuleId = disp.DispatchRuleID
		info.RoomName = disp.Room.RoomName
		info.ParticipantIdentity = disp.Room.Participant.Identity
		info.ParticipantAttributes = maps.Clone(disp.Room.Participant.Attributes)
	})

	codecs := h323AllowedCodecs(mconf.Codecs)
	if len(codecs) == 0 {
		h.reject(-1, q931.CauseTemporaryFailure, stats.ServerError("no-codecs"))
		return errors.New("no H.323 codec enabled")
	}
	mp, err := cm.newH323MediaPort(h.log, h.mon, &h.stats, mconf, videoOptions(cm.conf, disp.FeatureFlags))
	if err != nil {
		h.reject(h225.RCGatewayResources, q931.CauseTemporaryFailure, stats.ServerError("media-port"))
		return err
	}
	h.media = mp
	h.lkRoom = cm.getRoom(h.log, &h.stats.Room)

	if disp.MaxCallDuration <= 0 || disp.MaxCallDuration > maxCallDuration {
		disp.MaxCallDuration = maxCallDuration
	}
	ctx, cancel := context.WithTimeout(ctx, disp.MaxCallDuration)
	defer cancel()

	answered := false
	if disp.Result == DispatchRequestPin {
		if err := h.answer(ctx, codecs); err != nil {
			h.close(EndCall{Status: callMediaFailed, Term: stats.ClientError("media-negotiation")})
			return err
		}
		answered = true
		var ok bool
		if disp, ok, err = h.pinPrompt(ctx, trunkID); !ok {
			return err
		}
	}

	// Join the room and publish the caller's audio.
	rconf := disp.Room
	rconf.JitterBuf = SelectValueBool(cm.conf.EnableJitterBuffer, cm.conf.EnableJitterBufferProb)
	p := &rconf.Participant
	if p.Attributes == nil {
		p.Attributes = make(map[string]string)
	}
	status := CallActive
	if h.pbx != nil {
		status = CallRinging // until the callee answers
	}
	p.Attributes[livekit.AttrSIPCallStatus] = status.Attribute()
	p.Attributes["h323.callerExtension"] = h.info.From.User
	if err := h.lkRoom.Connect(ctx, cm.conf, cm.withPreferredRegion(rconf)); err != nil {
		h.reject(h225.RCGatewayResources, q931.CauseTemporaryFailure, stats.ServerError("room-join"))
		return fmt.Errorf("joining room: %w", err)
	}
	if err := registerCallRPC(h.lkRoom, h); err != nil {
		h.log.Warnw("cannot register call RPC", err)
	}
	proc := cm.handler.GetMediaProcessor(disp.EnabledFeatures, disp.FeatureFlags, string(h.id), MediaProcessorOpts{InputSampleRate: RoomSampleRate})
	roomDTMF, err := h323PublishToRoom(h.lkRoom, h.media, proc)
	if err != nil {
		h.reject(h225.RCGatewayResources, q931.CauseTemporaryFailure, stats.ServerError("publish"))
		return err
	}

	if h.pbx != nil {
		if ok, err := h.ringExtension(ctx, disp.RingingTimeout); !ok {
			return err
		}
	}
	if !answered {
		if err := h.answer(ctx, codecs); err != nil {
			h.close(EndCall{Status: callMediaFailed, Term: stats.ClientError("media-negotiation")})
			return err
		}
	}
	if h.pbx != nil {
		h.setStatus(CallActive)
	}
	h.lkRoom.Subscribe()
	h.mon.InviteAccept()
	h.mon.CallStart()
	defer h.mon.CallEnd()
	callDur := h.mon.CallDur()
	defer callDur()
	h.state.Update(func(info *livekit.SIPCallInfo) {
		info.CallStatus = livekit.SIPCallStatus_SCS_ACTIVE
		info.StartedAtNs = time.Now().UnixNano()
	})
	h.log.Infow("H.323 call connected to room")
	go h323StartVideo(ctx, h.log, h.media, h.lkRoom, &h.video, h.c)
	return h.wait(ctx, roomDTMF)
}

// setStatus sets the call status attribute of the caller's participant.
func (h *h323Call) setStatus(v CallStatus) {
	if r := h.lkRoom.Room(); r != nil {
		r.LocalParticipant.SetAttributes(map[string]string{livekit.AttrSIPCallStatus: v.Attribute()})
	}
}

// ringExtension alerts the caller while the callee's devices ring. It returns false when the
// call ended instead (rejected, or the caller hung up).
func (h *h323Call) ringExtension(ctx context.Context, timeout time.Duration) (bool, error) {
	p := h.pbx
	if err := h.c.Alerting(); err != nil {
		h.log.Debugw("cannot send Alerting", "error", err.Error())
	}
	p.ring(ctx, func() {
		h.close(EndCall{
			Status: CallHangup,
			Term:   stats.Success("other party hung up"),
			Reason: livekit.DisconnectReason_CLIENT_INITIATED,
		})
	})
	h.log.Infow("ringing extension")
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-p.answered:
		return true, nil
	case status := <-p.failed:
		h.log.Infow("extension call not answered", "status", int(status))
		h.reject(-1, causeForStatus(status), stats.ClientError(fmt.Sprintf("callee-%d", status)))
		return false, nil
	case <-h.c.Done():
		p.cancel()
		h.close(EndCall{Status: CallHangup, Term: stats.ClientError("hangup"), Reason: livekit.DisconnectReason_CLIENT_INITIATED})
		return false, nil
	case <-ctx.Done():
		p.cancel()
		h.reject(-1, q931.CauseNoAnswer, stats.ClientError("max-duration"))
		return false, nil
	case <-h.lkRoom.Closed():
		p.cancel()
		h.reject(-1, q931.CauseTemporaryFailure, terminationFromRoomDisconnect(h.lkRoom.ClosedReason()))
		return false, errors.New("room closed")
	case end := <-h.endCall:
		p.cancel()
		h.close(end)
		return false, nil
	case <-timer.C:
		p.cancel()
		h.reject(-1, q931.CauseNoAnswer, stats.ClientError("no-answer"))
		return false, nil
	}
}

// answer connects the H.323 call and configures the media port with the negotiated codec and
// address, then plugs the room's audio into it.
func (h *h323Call) answer(ctx context.Context, codecs []h245.AudioCodec) error {
	local, rtcp, err := h.cm.h323LocalMedia(h.media)
	if err != nil {
		return err
	}
	m, err := h.c.Answer(ctx, call.AnswerParams{LocalRTP: local, LocalRTCP: rtcp, Codecs: codecs, Video: h.cm.h323LocalVideo(h.media)})
	if err != nil {
		return err
	}
	if err := h.cm.h323ConfigureMedia(h.log, h.media, h.state, m, local); err != nil {
		return err
	}
	h323WireRoom(h.lkRoom, h.media)
	return nil
}

// pinPrompt asks for a PIN, as for SIP calls: digits come as RFC 2833 events or H.245 user
// input, and end with #.
func (h *h323Call) pinPrompt(ctx context.Context, trunkID string) (CallDispatch, bool, error) {
	cm := h.cm
	if old := h.media.WriteInboundDTMFTo(&pinDTMFWriter{h.dtmf, rtp.DefClockRate}); old != nil {
		old.Close()
	}
	play := func(frames []msdk.PCM16Sample) {
		t := h.lkRoom.NewTrack()
		if t == nil {
			return
		}
		defer t.Close()
		_ = msdk.PlayAudio[msdk.PCM16Sample](ctx, t, rtp.DefFrameDur, resampleTo(frames, t.SampleRate()))
	}
	h.log.Infow("requesting PIN for H.323 call")
	play(cm.res.enterPin)
	pin := ""
	for {
		select {
		case <-ctx.Done():
			h.close(EndCall{Status: CallHangup, Term: stats.ClientError("max-duration")})
			return CallDispatch{}, false, nil
		case <-h.c.Done():
			h.close(EndCall{Status: CallHangup, Term: stats.ClientError("hangup")})
			return CallDispatch{}, false, nil
		case <-h.media.MediaTimeout():
			h.close(EndCall{Status: callHangupMedia, Term: stats.ClientError("media-timeout")})
			return CallDispatch{}, false, nil
		case d := <-h.c.DTMF():
			if len(d) == 1 {
				h.dtmf <- dtmf.Event{Digit: d[0]}
			}
		case ev := <-h.dtmf:
			if ev.Digit == 0 {
				continue
			}
			if ev.Digit != '#' {
				pin += string(ev.Digit)
				if len(pin) > 16 {
					play(cm.res.wrongPin)
					h.close(EndCall{Status: callDropped, Term: stats.ClientError("wrong-pin")})
					return CallDispatch{}, false, psrpc.NewErrorf(psrpc.PermissionDenied, "wrong pin")
				}
				continue
			}
			disp := cm.handler.DispatchCall(ctx, &CallInfo{TrunkID: trunkID, Call: h.info, Pin: pin, NoPin: pin == ""})
			if disp.Result != DispatchAccept || disp.Room.RoomName == "" {
				h.log.Infow("wrong PIN for H.323 call")
				play(cm.res.wrongPin)
				h.close(EndCall{Status: callDropped, Term: stats.ClientError("wrong-pin")})
				return CallDispatch{}, false, psrpc.NewErrorf(psrpc.PermissionDenied, "wrong pin")
			}
			play(cm.res.roomJoin)
			if old := h.media.WriteInboundDTMFTo(nil); old != nil {
				old.Close()
			}
			return disp, true, nil
		}
	}
}

func resampleTo(frames []msdk.PCM16Sample, rate int) []msdk.PCM16Sample {
	if rate == res.SampleRate {
		return frames
	}
	out := make([]msdk.PCM16Sample, len(frames))
	for i := range frames {
		out[i] = msdk.Resample(nil, rate, frames[i], res.SampleRate)
	}
	return out
}

// wait runs the connected call until either side ends it.
func (h *h323Call) wait(ctx context.Context, roomDTMF msdk.WriteCloser[string]) error {
	ticker := time.NewTicker(stateUpdateTick)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			h.state.ForceFlush()
		case d := <-h.c.DTMF():
			if err := roomDTMF.WriteSample(d); err != nil {
				h.log.Debugw("cannot forward DTMF", "error", err.Error())
			}
		case <-h.c.Done():
			r := h.c.EndReason()
			h.close(EndCall{Status: CallHangup, Term: stats.ClientError(r.Reason), Reason: livekit.DisconnectReason_CLIENT_INITIATED})
			return nil
		case <-ctx.Done():
			h.close(EndCall{Status: CallHangup, Term: stats.ClientError("max-duration")})
			return nil
		case end := <-h.endCall:
			h.close(end)
			return nil
		case <-h.lkRoom.Closed():
			reason := h.lkRoom.ClosedReason()
			h.close(EndCall{Status: CallHangup, Term: terminationFromRoomDisconnect(reason)})
			return nil
		case <-h.media.MediaTimeout():
			h.log.Warnw("H.323 call media timeout", nil)
			h.close(EndCall{Status: callHangupMedia, Term: stats.ClientError("media-timeout")})
			return nil
		}
	}
}

// Shutdown ends the call when the service stops.
func (h *h323Call) Shutdown() {
	h.close(EndCall{Status: CallHangup, Term: stats.ServerError("shutdown")})
}

func (h *h323Call) close(end EndCall) {
	if !h.done.CompareAndSwap(false, true) {
		return
	}
	if h.pbx != nil {
		defer h.pbx.callerEnded()
	}
	h.log.Infow("closing H.323 call", "result", string(end.Term.Result), "reason", end.Term.Reason)
	h.mon.CallTerminate(end.Term)
	h.c.Hangup()
	h.video.close()
	if h.lkRoom != nil {
		_ = h.lkRoom.Close()
	}
	if h.media != nil {
		h.media.Close()
	}
	h.cm.cmu.Lock()
	delete(h.cm.h323Calls, h.id)
	h.cm.cmu.Unlock()
	if h.state != nil {
		h.state.Update(func(info *livekit.SIPCallInfo) {
			info.CallStatus = livekit.SIPCallStatus_SCS_DISCONNECTED
			info.EndedAtNs = time.Now().UnixNano()
		})
		go h.cm.handler.OnSessionEnd(context.Background(), &CallIdentifier{
			ProjectID: h.project,
			CallID:    string(h.id),
			SipCallID: h.info.SipCallId,
		}, h.state, end.Term.Reason)
	}
}
