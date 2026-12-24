// Copyright 2023 LiveKit, Inc.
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
	"math"
	"net"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/frostbyte73/core"
	"github.com/icholy/digest"
	"golang.org/x/exp/maps"

	msdk "github.com/livekit/media-sdk"
	"github.com/livekit/media-sdk/rtp"
	"github.com/livekit/media-sdk/tones"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
	lksip "github.com/livekit/protocol/sip"
	"github.com/livekit/protocol/utils/guid"
	"github.com/livekit/protocol/utils/traceid"
	"github.com/livekit/psrpc"
	"github.com/livekit/sipgo"
	"github.com/livekit/sipgo/sip"

	"github.com/livekit/sip/pkg/config"
	"github.com/livekit/sip/pkg/stats"
)

type sipOutboundConfig struct {
	transport       livekit.SIPTransport
	uri             *sip.Uri
	from            *sip.FromHeader
	to              *sip.ToHeader
	user            string
	pass            string
	dtmf            string
	dialtone        livekit.SIPDialtone
	headers         map[string]string
	includeHeaders  livekit.SIPHeaderOptions
	headersToAttrs  map[string]string
	attrsToHeaders  map[string]string
	ringingTimeout  time.Duration
	maxCallDuration time.Duration
	enabledFeatures []livekit.SIPFeature
	featureFlags    map[string]string
	mediaConfig     *sipMediaConfig
	requireSecure   bool
}

type outboundCall struct {
	cm        *callManager
	tid       traceid.ID
	logPtr    atomic.Pointer[logger.Logger]
	state     *CallState
	callStart time.Time
	cc        *sipOutbound
	media     MediaPort
	started   core.Fuse
	stopped   core.Fuse
	closing   core.Fuse
	stats     Stats
	tsSkip    TimestampSkip
	sigTs     SignalingTimestamps
	jitterBuf bool
	projectID string

	byeReceived atomic.Bool // EventByeReceived was emitted

	mu           sync.RWMutex
	mon          *stats.CallMonitor
	sessionDur   func() time.Duration
	callDur      func() time.Duration // set once the call is answered
	lkRoom       RoomInterface
	lkRoomIn     msdk.PCM16Writer // output to room; OPUS at 48k
	inboundMedia bool             // SIP→room audio path attached (early media or final answer)
	// dialtoneCancel stops the local dialtone and dialtoneDone closes when the
	// tone goroutine has finished its last write; carrier-provided early media
	// takes over the ringback once it attaches (RFC 3960), waiting for a clean
	// handoff instead of overlapping writes. Both guarded by mu.
	dialtoneCancel context.CancelFunc
	dialtoneDone   chan struct{}
	sipConf        sipOutboundConfig
	ctl            callController
}

// TODO(alexfish): Move this into manager.go
func (cm *callManager) newCall(ctx context.Context, tid traceid.ID, conf *config.Config, log logger.Logger, id LocalTag, room RoomConfig, sipConf sipOutboundConfig, state *CallState, projectID string) (*outboundCall, error) {
	signalLoggingEnabled, _ := strconv.ParseBool(sipConf.featureFlags[signalLoggingFeatureFlag])
	if sipConf.maxCallDuration <= 0 || sipConf.maxCallDuration > maxCallDuration {
		sipConf.maxCallDuration = maxCallDuration
	}
	if sipConf.ringingTimeout <= 0 {
		sipConf.ringingTimeout = defaultRingingTimeout
	}
	jitterBuf := SelectValueBool(conf.EnableJitterBuffer, conf.EnableJitterBufferProb)
	room.JitterBuf = jitterBuf
	room.LogSignalChanges = signalLoggingEnabled

	tr := TransportFrom(sipConf.transport)
	if sipConf.requireSecure {
		tr = TransportTLS
	}
	contact := cm.ContactURI(tr)

	now := time.Now()
	call := &outboundCall{
		cm:        cm,
		tid:       tid,
		sipConf:   sipConf,
		state:     state,
		callStart: now,
		sigTs:     SignalingTimestamps{APITime: now},
		jitterBuf: jitterBuf,
		projectID: projectID,
	}
	call.stats.Update()
	call.ctl.setProjectID(projectID)
	// The media port is set before the call is in the map and never replaced.
	call.ctl.media = func() MediaPort { return call.media }
	call.cc = cm.newOutbound(log, id, sipConf.uri, sipConf.to, sipConf.from, contact, call.setAttrsToHeaders)
	log = log.WithValues("jitterBuf", call.jitterBuf, "sipCallID", call.cc.callID)
	call.setLog(log)
	call.cc.emit = state.EmitSignalingEvent
	// The SIP Call-ID is fixed from here on; set it now so the setup events carry it.
	sipCallID := call.cc.SIPCallID()
	state.DeferUpdate(func(info *livekit.SIPCallInfo) {
		info.SipCallId = sipCallID
		// Set callidfull in participant attributes for backwards compatibility
		if info.ParticipantAttributes == nil {
			info.ParticipantAttributes = make(map[string]string)
		}
		info.ParticipantAttributes[AttrSIPCallIDFull] = sipCallID
	})
	state.EmitSignalingEvent(SignalingEvent{Type: EventCallRequested, Time: now})
	if sipConf.requireSecure || sipConf.featureFlags[outboundRouteHeadersFeatureFlag] == "true" {
		call.cc.routeHeaders = conf.OutboundRouteHeaders
	}
	call.cc.preferSRV = featureFlagEnabled(sipConf.featureFlags, outboundPreferSRVFeatureFlag)

	call.mon = cm.mon.NewCall(stats.Outbound, sipConf.from.Address.Host, sipConf.to.Address.Host)
	call.mon.SetProvider(providerLabel(state.Info().GetProviderInfo()))
	var err error

	call.media, err = NewMediaPort(log, call.mon, &MediaOptions{
		IP:                   cm.sconf.MediaIP,
		Ports:                conf.RTPPort,
		MediaTimeoutInitial:  cm.conf.MediaTimeoutInitial,
		MediaTimeout:         sipConf.mediaConfig.MediaTimeout,
		SymmetricRTP:         cm.conf.SymmetricRTP,
		IgnoreLocalAddrInSDP: cm.conf.IgnoreLocalAddrInSDP,
		EnableJitterBuffer:   call.jitterBuf,
		LogSignalChanges:     signalLoggingEnabled,
		Stats:                &call.stats.Port,
		DrainingIdleTimeout:  conf.RTPDrainingIdleTimeout,
		DrainingDuration:     conf.RTPDrainingDuration,
		DTMFAudio:            conf.AudioDTMF,
		Codecs:               sipConf.mediaConfig.Codecs,
		Encryption:           sipConf.mediaConfig.Encryption,
		DropAudioDuringDTMF:  sipConf.mediaConfig.DropAudioDuringDTMF,
		TimestampSkip:        &call.tsSkip,
	}, RoomSampleRate)
	if err != nil {
		call.close(ctx, EndCall{
			Report: fmt.Errorf("media failed: %w", err),
			Status: callDropped,
			Term:   stats.ServerError("media-failed"),
			Reason: livekit.DisconnectReason_MEDIA_FAILURE,
		})
		return nil, err
	}
	if err := call.connectToRoom(ctx, room, cm.getRoom); err != nil {
		call.close(ctx, EndCall{
			Report: fmt.Errorf("room join failed: %w", err),
			Status: callDropped,
			Term:   stats.ServerError("join-failed"),
			Reason: livekit.DisconnectReason_JOIN_FAILURE,
		})
		return nil, psrpc.NewError(psrpc.Internal, fmt.Errorf("update room failed: %w", err))
	}

	cm.cmu.Lock()
	defer cm.cmu.Unlock()
	cm.activeCalls[id] = call
	return call, nil
}

func (c *outboundCall) setLog(log logger.Logger) {
	c.logPtr.Store(&log)
}

func (c *outboundCall) log() logger.Logger {
	ptr := c.logPtr.Load()
	if ptr == nil {
		return nil
	}
	return *ptr
}

func (c *outboundCall) setAttrsToHeaders(headers map[string]string) map[string]string {
	if len(c.sipConf.attrsToHeaders) == 0 {
		return headers
	}
	r := c.lkRoom.Room()
	if r == nil {
		return headers
	}
	return AttrsToHeaders(r.LocalParticipant.Attributes(), c.sipConf.attrsToHeaders, headers)
}

func (c *outboundCall) ensureClosed(ctx context.Context) {
	c.state.Update(func(info *livekit.SIPCallInfo) {
		if info.Error != "" {
			info.CallStatus = livekit.SIPCallStatus_SCS_ERROR
		} else {
			info.CallStatus = livekit.SIPCallStatus_SCS_DISCONNECTED
		}
		if r := c.lkRoom.Room(); r != nil {
			if p := r.LocalParticipant; p != nil {
				info.ParticipantIdentity = p.Identity()
				info.ParticipantAttributes = p.Attributes() // clones
			}
		}
		if info.EndedAtNs == 0 {
			info.EndedAtNs = time.Now().UnixNano()
		}
	})
}

func (c *outboundCall) setErrStatus(ctx context.Context, err error) {
	if err == nil {
		return
	}
	c.state.Update(func(info *livekit.SIPCallInfo) {
		if info.Error != "" {
			return
		}
		info.Error = err.Error()
		info.CallStatus = livekit.SIPCallStatus_SCS_ERROR
		if info.EndedAtNs == 0 {
			info.EndedAtNs = time.Now().UnixNano()
		}
	})
}

func (c *outboundCall) Dial(ctx context.Context) error {
	ctx, span := Tracer.Start(ctx, "sip.outbound.Dial")
	defer span.End()
	// close() ends the call; skip CallStart if it already ran, or the gauge leaks.
	c.mu.Lock()
	if !c.stopped.IsBroken() {
		c.mon.CallStart()
	}
	c.mu.Unlock()

	err := c.connectSIP(ctx)
	if err != nil {
		c.ensureClosed(ctx)
		return err // connectSIP updates the error code on the callInfo
	}

	c.state.Update(func(info *livekit.SIPCallInfo) {
		if info.EndedAtNs != 0 {
			return // closed since connectSIP; don't report a start after the end
		}
		info.StartedAtNs = time.Now().UnixNano()
		info.CallStatus = livekit.SIPCallStatus_SCS_ACTIVE
	})
	return nil
}

func (c *outboundCall) WaitClose(ctx context.Context) error {
	ctx, span := Tracer.Start(ctx, "sip.outbound.WaitClose")
	defer span.End()
	return c.waitClose(ctx)
}
func (c *outboundCall) waitClose(ctx context.Context) error {
	defer c.ensureClosed(ctx)

	ticker := time.NewTicker(stateUpdateTick)
	defer ticker.Stop()

	statsTicker := time.NewTicker(statsInterval)
	defer statsTicker.Stop()
	for {
		select {
		case <-statsTicker.C:
			c.stats.Update()
			c.printStats()
		case <-ticker.C:
			c.log().Debugw("sending keep-alive")
			c.state.ForceFlush()
		case <-c.Disconnected():
			roomReason := c.lkRoom.ClosedReason()
			c.CloseWith(ctx, EndCall{
				Status: callDropped,
				Term:   terminationFromRoomDisconnect(roomReason),
				Reason: disconnectReasonFromRoomClose(roomReason),
			})
			return nil
		case <-c.media.MediaTimeout():
			c.closeWithTimeout(ctx)
			err := psrpc.NewErrorf(psrpc.DeadlineExceeded, "media timeout")
			c.setErrStatus(ctx, err)
			return err
		case <-ctx.Done():
			c.CloseWith(ctx, EndCall{
				Status: CallHangup,
				Term:   stats.Success("hangup"),
				Reason: livekit.DisconnectReason_CLIENT_INITIATED,
			})
			return nil
		case <-c.Closed():
			return nil
		}
	}
}

func (c *outboundCall) DialAsync(ctx context.Context) {
	ctx, span := Tracer.Start(ctx, "sip.outbound.DialAsync")
	defer span.End()

	go func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), c.sipConf.maxCallDuration)
		defer cancel()
		if err := c.Dial(ctx); err != nil {
			return
		}
		_ = c.WaitClose(ctx)
	}()
}

func (c *outboundCall) Closed() <-chan struct{} {
	return c.stopped.Watch()
}

func (c *outboundCall) Disconnected() <-chan struct{} {
	return c.lkRoom.Closed()
}

func (c *outboundCall) Close(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.close(ctx, EndCall{
		Status: callDropped,
		Term:   stats.ServerError("shutdown"),
		Reason: livekit.DisconnectReason_SERVER_SHUTDOWN,
	})
	return nil
}

func (c *outboundCall) CloseWith(ctx context.Context, end EndCall) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.close(ctx, end)
}

func (c *outboundCall) closeWithTimeout(ctx context.Context) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.close(ctx, EndCall{
		Report: psrpc.NewErrorf(psrpc.DeadlineExceeded, "media-timeout"),
		Status: callDropped,
		Term:   stats.Indeterminate("media-timeout"),
		Reason: livekit.DisconnectReason_MEDIA_FAILURE,
	})
}

// EndCall implements CallInterface.
func (c *outboundCall) EndCall(ctx context.Context, headers map[string]string) error {
	if !c.CloseWith(ctx, EndCall{
		Status:  CallHangup,
		Term:    stats.Success("rpc"),
		Reason:  livekit.DisconnectReason_CLIENT_INITIATED,
		Headers: headers,
	}) {
		return errors.New("call already ended")
	}
	return nil
}

func (c *outboundCall) printStats() {
	c.stats.Log(c.log(), c.callStart)
}

func (c *outboundCall) close(ctx context.Context, end EndCall) bool {
	c.closing.Break()
	ctx = context.WithoutCancel(ctx)
	done := false
	c.stopped.Once(func() {
		done = true
		// First, so no UpdateCall changes a call that is ending.
		c.ctl.close()
		c.stats.Closed.Store(true)
		log := c.log().WithValues("status", end.Status, "result", string(end.Term.Result), "reason", end.Term.Reason)
		defer func() {
			c.stats.Update()
			c.printStats()
			c.sigTs.Log(log)
		}()

		c.setStatus(end.Status)
		if err := end.Report; err != nil {
			log.Warnw("Closing outbound call with error", err)
		} else {
			log.Infow("Closing outbound call")
		}
		// Before stopSIP: an answered call's BYE can block until the transaction times out.
		endedAt := time.Now()
		c.state.Update(func(info *livekit.SIPCallInfo) {
			if err := end.Report; err != nil && info.Error == "" {
				info.Error = err.Error()
			}
			if info.Error != "" {
				info.CallStatus = livekit.SIPCallStatus_SCS_ERROR
			} else {
				info.CallStatus = livekit.SIPCallStatus_SCS_DISCONNECTED
			}
			info.DisconnectReason = end.Reason
			if info.EndedAtNs == 0 {
				info.EndedAtNs = endedAt.UnixNano()
			}
		})
		c.mon.CallEnd()
		if c.callDur != nil {
			c.callDur()
		}
		if c.sessionDur != nil {
			c.sessionDur()
		}
		// Before stopSIP, which can wait for the BYE transaction.
		c.state.EmitSignalingEvent(callEndedEvent(endedAt, end.Term, c.cc.finalStatusCode()))

		// Send BYE _before_ closing media/room connection.
		// This ensures participant attributes are still available for
		// attributes_to_headers mapping in the setHeaders callback.
		// See: https://github.com/livekit/sip/issues/404
		c.stopSIP(ctx, end.Term, end.Headers)
		if c.media != nil {
			c.media.Close()
		}

		if r := c.lkRoom; r != nil {
			_ = r.CloseWithReason(end.Reason)
		}

		if c.lkRoomIn != nil {
			if err := c.lkRoomIn.Close(); err != nil {
				log.Warnw("error closing livekit room audio input", err)
			}
		}
		c.lkRoomIn = nil

		c.cm.cmu.Lock()
		delete(c.cm.activeCalls, c.cc.ID())
		c.cm.cmu.Unlock()

		c.cm.DeregisterOutboundTransferSIPParticipant(string(c.cc.ID()))

		// Call the handler asynchronously to avoid blocking
		if c.cm.handler != nil {
			state := c.state
			callID := state.Info().CallId
			go func(tid traceid.ID) {
				ctx := context.WithoutCancel(ctx)
				ctx, span := Tracer.Start(ctx, "sip.outbound.OnSessionEnd")
				defer span.End()
				c.cm.handler.OnSessionEnd(ctx, &CallIdentifier{
					TraceID:       tid,
					ProjectID:     c.projectID,
					CallID:        callID,
					SipCallID:     c.cc.SIPCallID(),
					RequireSecure: c.sipConf.requireSecure,
				}, state, end.Term.Reason)
			}(c.tid)
		}
	})
	return done
}

func (c *outboundCall) Participant() ParticipantInfo {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.lkRoom.Participant()
}

func (c *outboundCall) connectSIP(ctx context.Context) error {
	ctx, span := Tracer.Start(ctx, "sip.outbound.connectSIP")
	defer span.End()
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.dialSIP(ctx); err != nil {
		c.log().Infow("SIP call failed", "error", err)
		res := classifyInviteError(err)
		if !c.sigTs.InviteTime.IsZero() {
			// INVITE sent: a call may exist, so don't surface a retryable 5xx.
			res = res.afterInvite()
		}
		c.close(ctx, res.EndCall)
		return res.returnErr
	}
	c.connectMedia()
	c.ctl.setAnswered()
	c.started.Break()
	c.lkRoom.Subscribe()
	c.log().Infow("Outbound SIP call established")
	return nil
}

func (c *outboundCall) connectToRoom(ctx context.Context, lkNew RoomConfig, getRoom GetRoomFunc) error {
	ctx, span := Tracer.Start(ctx, "sip.outbound.connectToRoom")
	defer span.End()
	attrs := lkNew.Participant.Attributes
	if attrs == nil {
		attrs = make(map[string]string)
	}

	sipCallID := attrs[livekit.AttrSIPCallID]
	if sipCallID != "" {
		c.cm.RegisterOutboundTransferSIPParticipant(sipCallID, c)
	}

	attrs[livekit.AttrSIPCallStatus] = CallDialing.Attribute()
	lkNew.Participant.Attributes = attrs
	lkNew.OnRoomAudio = c.state.roomAudioSent
	lkNew.TimestampSkip = &c.tsSkip
	lkNew.OnThreadID = c.state.SetRoomThreadID
	r := getRoom(c.log(), &c.stats.Room)
	if err := r.Connect(ctx, c.cm.conf, c.cm.withPreferredRegion(lkNew)); err != nil {
		_ = r.Close()
		return err
	}
	// We have to create the track early because we might play a dialtone while SIP connects.
	// Thus, we are forced to set full sample rate here instead of letting the codec adapt to the SIP source sample rate.
	local, err := r.NewParticipantTrack(RoomSampleRate)
	if err != nil {
		_ = r.Close()
		return err
	}
	c.lkRoom = r
	c.lkRoomIn = local
	// Set RoomId before the INVITE, so that all call events have it: the first
	// audio events after the 200 OK, and the events of a call that is not answered.
	c.state.Update(func(info *livekit.SIPCallInfo) {
		if room := r.Room(); room != nil {
			info.RoomId = room.SID()
		} else {
			c.log().Warnw("could not set RoomId: room is nil", nil)
		}
	})
	if err := registerSignalingRPC(c.lkRoom, c.cc); err != nil {
		return err
	}
	if err := registerCallRPC(c.lkRoom, c); err != nil {
		return err
	}
	return nil
}

func (c *outboundCall) dialSIP(ctx context.Context) error {
	if ringback := dialtoneTones(c.sipConf.dialtone); ringback != nil {
		const ringVolume = math.MaxInt16 / 2
		rctx, rcancel := context.WithCancel(ctx)
		defer rcancel()
		done := make(chan struct{})
		c.dialtoneCancel = rcancel
		c.dialtoneDone = done

		dst := c.lkRoomIn // already under mutex

		// Play dialtone to the room while participant connects
		go func() {
			defer close(done)
			rctx, span := Tracer.Start(rctx, "tones.Play")
			defer span.End()

			if dst == nil {
				c.log().Infow("room is not ready, ignoring dial tone")
				return
			}
			err := tones.Play(rctx, dst, ringVolume, ringback)
			if err != nil && !errors.Is(err, context.Canceled) {
				c.log().Infow("cannot play dial tone", "error", err)
			}
		}()
	}
	err := c.sipSignal(ctx)
	if err != nil {
		return err
	}

	// the answer time goes with the first status after the answer
	answered := lksip.AnswerTimeAttributes(c.sigTs.AcceptTime)
	if digits := c.sipConf.dtmf; digits != "" {
		c.setStatusWith(CallAutomation, answered)
		answered = nil
		// Write initial DTMF to SIP
		dtmfWriter := c.media.GetOutboundDTMFWriter()
		if err := dtmfWriter.WriteSample(digits); err != nil {
			return fmt.Errorf("error writing digits: %w", err)
		}
	}
	c.setStatusWith(CallActive, answered)
	return nil
}

func (c *outboundCall) updateRemoteFromSDP(body []byte) error {
	var mp MediaPort

	c.mu.Lock()
	mp = c.media
	c.mu.Unlock()

	if mp == nil {
		return nil
	}
	_, err := mp.GenerateAnswer(body)
	return err
}

func (c *outboundCall) connectMedia() {
	if old := c.lkRoom.WriteOutboundAudioTo(c.media.GetOutboundAudioWriter()); old != nil {
		old.Close()
		c.log().Warnw("room has unexpected outbound audio writer", nil)
	}

	if old := c.lkRoom.WriteOutboundDTMFTo(c.media.GetOutboundDTMFWriter()); old != nil {
		old.Close()
		c.log().Warnw("room has unexpected outbound DTMF writer", nil)
	}

	// The SIP→room path may already be attached (early media during ringing);
	// connectInboundMedia is idempotent, so this is a no-op then.
	c.connectInboundMedia()
	// The final answer may select a different DTMF clock rate than the
	// provisional one (e.g. an offer carrying both telephone-event/8000 and
	// /16000); re-attach the sink so it matches the final negotiation.
	c.attachInboundDTMF()
}

// connectInboundMedia attaches the SIP→room receive path (media processor and
// inbound audio) so media received from the carrier reaches the room. It is
// idempotent: whoever attaches first wins, and the writer's ownership moves to
// the media port's switch afterwards. The room→SIP direction is not touched
// here — it stays gated until the final answer attaches it in connectMedia, so
// early media never sends room audio to the carrier before the call is
// answered. The caller must hold c.mu (both call sites do: the early-media
// provisional callback fires under the lock held across dialSIP, and
// connectMedia runs after it under the same lock).
func (c *outboundCall) connectInboundMedia() {
	if c.inboundMedia {
		return
	}

	// Carrier-provided early media takes over the ringback from here: stop
	// the local dialtone so the two never overlap (and never write the track
	// writer concurrently). Cancellation only signals the tone goroutine, so
	// wait for its last write to finish before attaching — a clean handoff.
	// The goroutine needs no locks to exit, so waiting under mu is safe; the
	// bound keeps a blocked tone writer from stalling SIP processing.
	if c.dialtoneCancel != nil {
		c.dialtoneCancel()
		c.dialtoneCancel = nil
		if done := c.dialtoneDone; done != nil {
			c.dialtoneDone = nil
			select {
			case <-done:
			case <-time.After(time.Second):
				c.log().Warnw("early media: dialtone did not stop in time; continuing", nil)
			}
		}
	}

	// Wrap the room writer before the processor wraps it, so the detector
	// sees the processed audio: what the room gets. This path can be attached
	// before the 200 OK (early media), and those frames do not count (see
	// EventRemoteAudioReceived), so a frame counts only once the call answered.
	c.lkRoomIn = newAudioDetector(c.lkRoomIn, "RemoteAudioDetector", new(atomic.Bool), func() bool { return c.started.IsBroken() }, c.state.remoteAudioReceived)
	if processor := c.cm.handler.GetMediaProcessor(c.sipConf.enabledFeatures, c.sipConf.featureFlags, string(c.cc.ID()), MediaProcessorOpts{InputSampleRate: RoomSampleRate}); processor != nil {
		c.lkRoomIn = processor(c.lkRoomIn)
	}
	// Outermost, so the gain applies before any processing.
	c.lkRoomIn = c.ctl.wrapInboundAudio(c.lkRoomIn)

	if old := c.media.WriteInboundAudioTo(c.lkRoomIn); old != nil {
		old.Close()
		c.log().Warnw("media port has unexpected inbound audio writer", nil)
	}

	// WriteInboundAudioTo takes ownership of c.lkRoomIn, so nil it out to avoid
	// double-closing later.
	c.lkRoomIn = nil

	c.attachInboundDTMF()

	c.inboundMedia = true
}

// attachInboundDTMF wires the room's inbound DTMF sink to the media port,
// replacing (and closing) any previously attached sink. The sink rate always
// reflects the current negotiation.
func (c *outboundCall) attachInboundDTMF() {
	rate := rtp.DefClockRate
	if mc := c.media.NegotiatedAudio(); mc != nil {
		if d := mc.DTMF; d != nil {
			rate = d.Info.RTPClockRate
		}
	}
	if old := c.media.WriteInboundDTMFTo(c.lkRoom.GetInboundDTMFWriter(rate, c.ctl.inboundDTMFOptions)); old != nil {
		old.Close()
	}
}

type sipRespFunc func(code sip.StatusCode, hdrs Headers)

// provisionalRespFunc is invoked for each 1xx provisional response that carries
// an SDP body (e.g. 183 Session Progress with early-media SDP). It lets the
// caller connect the RTP pipeline ahead of the final 200 OK so early-media
// audio (ringback, IVR announcements) reaches the LiveKit room during ringing.
type provisionalRespFunc func(res *sip.Response)

// sipResponse waits for the final response to tx. If ctx ends or stop closes
// first, it sends a CANCEL and says why in cancelled: "timeout" (ctx ended with
// ErrSIPRequestTimeout), "hangup" (ctx ended otherwise) or "shutdown" (stop).
func sipResponse(ctx context.Context, tx sip.ClientTransaction, stop <-chan struct{}, onResponse sipRespFunc, onProvisional provisionalRespFunc) (_ *sip.Response, cancelled string, _ error) {
	cnt := 0
	for {
		select {
		case <-ctx.Done():
			_ = tx.Cancel()
			cancelled = "hangup"
			if errors.Is(context.Cause(ctx), ErrSIPRequestTimeout) {
				cancelled = "timeout"
			}
			// NOTE: psrpc.Canceled does not auto-retry, whereas psrpc.DeadlineExceeded does
			// As long as that is the case, avoid psrpc.DeadlineExceeded to prevent hammering of destination.
			return nil, cancelled, psrpc.NewError(psrpc.Canceled, ErrSIPRequestTimeout)
		case <-stop:
			_ = tx.Cancel()
			return nil, "shutdown", psrpc.NewErrorf(psrpc.Canceled, "service shutting down")
		case <-tx.Done():
			return nil, "", psrpc.NewError(psrpc.Canceled, transactionTimeoutError{responses: cnt})
		case res := <-tx.Responses():
			if res == nil {
				return nil, "", psrpc.NewError(psrpc.Canceled, transactionTimeoutError{responses: cnt})
			}
			status := res.StatusCode
			if onResponse != nil {
				onResponse(res.StatusCode, res.Headers())
			}
			if status/100 == 1 { // 1xx provisional
				if onProvisional != nil && len(res.Body()) > 0 {
					onProvisional(res)
				}
				cnt++
				continue
			}
			return res, "", nil
		}
	}
}

// cancelResponseGrace bounds how long a cancelled INVITE is watched for a 2xx.
var cancelResponseGrace = 5 * time.Second

// watchCancelledInvite catches a 2xx racing with our CANCEL and ACKs+BYEs it so
// the answered call is not orphaned. onAnswered, if set, is called with the 2xx.
// It owns tx and terminates it when done.
func watchCancelledInvite(log logger.Logger, cli SIPClient, getHeaders setHeadersFunc, req *sip.Request, tx sip.ClientTransaction, onAnswered func(*sip.Response)) {
	defer tx.Terminate()
	timer := time.NewTimer(cancelResponseGrace)
	defer timer.Stop()
	for {
		select {
		case res := <-tx.Responses():
			if res == nil {
				return
			}
			switch res.StatusCode / 100 {
			case 1:
				continue // provisional; keep waiting
			case 2:
				log.Infow("cancelled INVITE answered; sending ACK and BYE")
				if onAnswered != nil {
					onAnswered(res)
				}
				applyInviteResponse(req, res) // route ACK/BYE to the answering Contact
				_ = cli.WriteRequest(sip.NewAckRequest(req, res, nil))
				bye := sip.NewByeRequest(req, res, nil)
				bye.AppendHeader(sip.NewHeader("User-Agent", "LiveKit"))
				if getHeaders != nil {
					for k, v := range getHeaders(nil) {
						bye.AppendHeader(sip.NewHeader(k, v))
					}
				}
				_ = cli.WriteRequest(bye)
			}
			return
		case <-tx.Done():
			return
		case <-timer.C:
			return
		}
	}
}

func (c *outboundCall) stopSIP(ctx context.Context, t stats.Termination, headers map[string]string) {
	termCtx, cancel := context.WithCancel(context.Background()) // Do not use ctx
	defer cancel()
	go func() {
		select {
		case <-termCtx.Done():
			return
		case <-time.After(5 * time.Minute):
			c.mon.CallTerminationFailure()
			c.log().Errorw("call failed to terminate after 5 minutes", nil) // To be able to get call IDs
		}
	}()

	c.mon.CallTerminate(t)
	if c.cc.established() && !c.state.AllowBye(ctx) {
		// The dialog continues on another user agent: end this side only.
		c.log().Infow("ending the call without BYE")
		c.cc.Drop()
		return
	}
	c.cc.Close(ctx, headers)
}

func (c *outboundCall) setStatus(v CallStatus) {
	c.setStatusWith(v, nil)
}

// setStatusWith sets the status and extra attributes in one update.
func (c *outboundCall) setStatusWith(v CallStatus, extra map[string]string) {
	attr := v.Attribute()
	if attr == "" {
		return
	}
	if c.lkRoom == nil {
		return
	}
	r := c.lkRoom.Room()
	if r == nil {
		return
	}
	attrs := map[string]string{
		livekit.AttrSIPCallStatus: attr,
	}
	maps.Copy(attrs, extra)
	r.LocalParticipant.SetAttributes(attrs)
}

func (c *outboundCall) setExtraAttrs(hdrToAttr map[string]string, opts livekit.SIPHeaderOptions, cc Signaling, hdrs Headers) {
	extra := headersToAttrs(c.log(), nil, hdrToAttr, opts, cc, hdrs)
	if c.lkRoom != nil && len(extra) != 0 {
		room := c.lkRoom.Room()
		if room != nil {
			room.LocalParticipant.SetAttributes(extra)
		} else {
			c.log().Warnw("could not set attributes on nil room", nil, "attrs", extra)
		}
	}
}

func (c *outboundCall) sipSignal(ctx context.Context) error {
	ctx, span := Tracer.Start(ctx, "sip.outbound.sipSignal")
	defer span.End()

	if c.sipConf.ringingTimeout > 0 {
		var cancel func()
		// Cause tells the abort check below a ringing timeout apart from a parent cancellation.
		ctx, cancel = context.WithTimeoutCause(ctx, c.sipConf.ringingTimeout, ErrSIPRequestTimeout)
		defer cancel()
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		select {
		case <-ctx.Done():
			// parent context cancellation or success
			return
		case <-c.Disconnected():
		case <-c.Closed():
		}
		cancel()
	}()

	sdpOfferData, err := c.media.GenerateOffer()
	if err != nil {
		return err
	}
	c.mon.SDPSize(len(sdpOfferData), true, false)
	c.log().Debugw("SDP offer", "sdp", redactSDP(sdpOfferData))
	joinDur := c.mon.JoinDur()

	c.mon.InviteReq()
	c.sigTs.InviteTime = time.Now()
	c.sessionDur = c.mon.SessionDur()

	ringing := false
	earlyMediaEnabled := featureFlagEnabled(c.sipConf.featureFlags, earlyMediaFeatureFlag)
	resp, err := c.cc.Invite(ctx, c.sipConf.user, c.sipConf.pass, c.sipConf.headers, sdpOfferData, func(code sip.StatusCode, hdrs Headers) {
		if code == sip.StatusOK {
			return // is set separately
		}
		if code == sip.StatusTrying && c.sigTs.TryingTime.IsZero() {
			c.sigTs.TryingTime = time.Now()
		}
		if !ringing && code >= sip.StatusRinging && code < sip.StatusOK {
			ringing = true
			c.sigTs.RingingTime = time.Now()
			c.setStatus(CallRinging)
		}
		c.setExtraAttrs(nil, 0, nil, hdrs)
	}, func(res *sip.Response) {
		// Early media: a provisional response (e.g. 183 Session Progress)
		// carries an SDP body. Connect the RTP pipeline now so ringback / IVR
		// audio reaches the room before the final 200 OK.
		if !earlyMediaEnabled {
			return
		}
		if ct := res.GetHeader("Content-Type"); ct == nil || !strings.HasPrefix(ct.Value(), "application/sdp") {
			return
		}
		if err := c.media.ProcessEarlyAnswer(res.Body()); err != nil {
			c.log().Warnw("early media: failed to process provisional SDP", err,
				"status", res.StatusCode)
			return
		}
		// Attach the SIP→room receive path now, ahead of the final answer:
		// dialSIP sends the INVITE before connectMedia runs, so without this
		// the early-media decoder would write into an unwired switch and all
		// pre-answer audio would be discarded. connectInboundMedia is
		// idempotent — the later connectMedia only adds the room→SIP direction.
		c.connectInboundMedia()
	})
	if err != nil {
		// TODO: should we retry? maybe new offer will work
		var e *livekit.SIPStatus
		if errors.As(err, &e) {
			c.mon.InviteError(statusName(int(e.Code)))
			c.state.DeferUpdate(func(info *livekit.SIPCallInfo) {
				info.CallStatusCode = e
			})
		} else {
			c.mon.InviteError("other")
		}
		c.cc.Close(ctx, nil)
		c.log().Infow("SIP invite failed", "error", err)
		return err
	}
	c.sigTs.AcceptTime = time.Now()
	if c.sipConf.requireSecure && !c.cm.handler.IsSecure(resp) {
		err := errors.New("secure calls must get their answer over a secure connection")
		c.log().Warnw("Ending outbound call, insecure signaling", err, "transport", resp.Transport())
		// ACK so the BYE that closing the call sends ends the dialog.
		if ackErr := c.cc.AckInviteOK(ctx); ackErr != nil {
			c.log().Infow("SIP accept failed", "error", ackErr)
		}
		return insecureSignalingError{err}
	}
	sdpResp := resp.Body()
	c.mon.SDPSize(len(sdpResp), false, true)
	c.log().Debugw("SDP answer", "sdp", redactSDP(sdpResp))

	c.setLog(LoggerWithHeaders(c.log(), c.cc))

	err = c.media.ProcessAnswer(sdpResp)
	if err != nil {
		return err
	}

	c.mon.InviteAccept()
	err = c.cc.AckInviteOK(ctx)
	if err != nil {
		c.log().Infow("SIP accept failed", "error", err)
		return err
	}
	c.sigTs.AckTime = time.Now()
	// The dialog is established: the remote side answered and this side sent the ACK.
	c.state.EmitDialog(c.cc.Dialog())
	joinDur()

	if ctx.Err() != nil {
		// Aborted while the callee answered: the 200 is ACKed, so error out to
		// tear the dialog down with a BYE instead of leaking a zombie call.
		//
		// Report the cause, not ctx.Err(). The ringing timeout races the 200 OK:
		// if it fires first, sipResponse returns ErrSIPRequestTimeout and the call
		// is classified as no-answer; if the 200 OK wins by a hair, we end up here
		// instead. Same timeout either way, so it has to classify the same way.
		cause := context.Cause(ctx)
		c.log().Infow("outbound call answered after abort; hanging up", "error", cause)
		return psrpc.NewError(psrpc.Canceled, cause)
	}
	c.callDur = c.mon.CallDur()

	c.setExtraAttrs(c.sipConf.headersToAttrs, c.sipConf.includeHeaders, c.cc, nil)
	audio := c.media.NegotiatedAudio()
	if audio == nil {
		return fmt.Errorf("call media does not have negotiated audio")
	}

	c.state.DeferUpdate(func(info *livekit.SIPCallInfo) {
		info.AudioCodec = audio.Info.SDPFullName()
		if r := c.lkRoom.Room(); r != nil {
			info.ParticipantAttributes = r.LocalParticipant.Attributes() // clones
		}
	})

	return nil
}

func (c *outboundCall) transferCall(ctx context.Context, transferTo string, headers map[string]string, dialtone livekit.SIPDialtone) (transferID string, retErr error) {
	ctx, span := Tracer.Start(ctx, "sip.outbound.transferCall")
	defer span.End()
	var err error

	transferID = c.state.StartTransfer(transferTo)
	defer func() {
		c.state.EndTransfer(transferID, retErr)
	}()

	if ringback := dialtoneTones(dialtone); ringback != nil && c.started.IsBroken() && !c.stopped.IsBroken() {
		const ringVolume = math.MaxInt16 / 2
		rctx, rcancel := context.WithCancel(ctx)
		defer rcancel()

		// Mute the room audio to the SIP participant.
		_ = c.lkRoom.WriteOutboundAudioTo(nil) // Not closing mp anchor

		defer func() {
			if retErr != nil && !c.stopped.IsBroken() {
				c.lkRoom.WriteOutboundAudioTo(c.media.GetOutboundAudioWriter())
			}
		}()

		go func() {
			err := tones.Play(rctx, c.media.GetOutboundAudioWriter(), ringVolume, ringback)
			if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
				c.log().Infow("cannot play dial tone", "error", err)
			}
		}()
	}

	err = c.cc.transferCall(ctx, transferTo, headers, c.closing.Watch())
	if err != nil {
		c.log().Infow("outbound call failed to transfer", "error", err, "transferTo", transferTo)
		return transferID, err
	}

	c.log().Infow("outbound call transferred", "transferTo", transferTo)

	// Give time for the peer to hang up first, but hang up ourselves if this doesn't happen within 1 second
	time.AfterFunc(referByeTimeout, func() {
		c.CloseWith(ctx, EndCall{
			Status: CallHangup,
			Term:   stats.Success("call transferred"),
			Reason: livekit.DisconnectReason_CLIENT_INITIATED,
		})
	})

	return transferID, nil
}

// TODO(alexfish): Move this into manager.go
func (cm *callManager) newOutbound(log logger.Logger, id LocalTag, uri *sip.Uri, to *sip.ToHeader, from *sip.FromHeader, contact URI, getHeaders setHeadersFunc) *sipOutbound {
	contactHeader := &sip.ContactHeader{
		Address: *contact.GetContactURI(),
	}
	from.Params.Add("tag", string(id))
	return &sipOutbound{
		log:        log,
		cli:        cm.cli,
		closing:    &cm.closing,
		id:         id,
		callID:     guid.HashedID(string(id)),
		uri:        uri,
		to:         to,
		from:       from,
		contact:    contactHeader,
		referDone:  make(chan error), // Do not buffer the channel to avoid reading a result for an old request
		nextCSeq:   1,
		getHeaders: getHeaders,
	}
}

type sipOutbound struct {
	log          logger.Logger
	cli          *Client
	closing      *core.Fuse
	id           LocalTag
	uri          *sip.Uri
	from         *sip.FromHeader
	to           *sip.ToHeader
	contact      *sip.ContactHeader
	routeHeaders []string
	preferSRV    bool

	mu         sync.RWMutex
	tag        RemoteTag
	callID     string
	invite     *sip.Request
	inviteOk   *sip.Response
	nextCSeq   uint32
	getHeaders setHeadersFunc

	referCseq        uint32
	referDone        chan error
	latestInviteCSeq uint32
	remoteSDP        []byte // SDP of the last accepted re-INVITE
	localSDP         []byte // SDP this side answered the last accepted re-INVITE with
	remoteTarget     string // Contact of the last accepted re-INVITE that had one

	emit        func(SignalingEvent)    // reports signaling events; nil if not set
	provisional map[sip.StatusCode]bool // 1xx codes already reported
	finalStatus int                     // final response to the INVITE, 0 if none
}

func (c *sipOutbound) emitEvent(ev SignalingEvent) {
	if c.emit != nil {
		c.emit(ev)
	}
}

// finalStatusCode returns the final response to the INVITE: 200 if answered,
// the failure status if it failed, or 0 if none arrived.
func (c *sipOutbound) finalStatusCode() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.finalStatus
}

func (c *sipOutbound) From() sip.Uri {
	return c.from.Address
}

func (c *sipOutbound) To() sip.Uri {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.to == nil {
		return sip.Uri{}
	}
	return c.to.Address
}

func (c *sipOutbound) Address() sip.Uri {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.invite == nil {
		return sip.Uri{}
	}
	return c.invite.Recipient
}

func (c *sipOutbound) ID() LocalTag {
	return c.id
}

func (c *sipOutbound) Tag() RemoteTag {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.tag
}

func (c *sipOutbound) SIPCallID() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.callID
}

func (c *sipOutbound) InviteCSeq() uint32 {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.latestInviteCSeq
}

func (c *sipOutbound) RecordInvite(cseq uint32) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if cseq > c.latestInviteCSeq {
		c.latestInviteCSeq = cseq
	}
}

// Returns the original SDP offer.
func (c *sipOutbound) OwnSDP() []byte {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.invite == nil {
		return nil
	}
	body := c.invite.Body()
	if len(body) == 0 {
		return nil
	}
	out := make([]byte, len(body))
	copy(out, body)
	return out
}

func (c *sipOutbound) RemoteHeaders() Headers {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.inviteOk == nil {
		return nil
	}
	return c.inviteOk.Headers()
}

func (c *sipOutbound) Invite(ctx context.Context, user, pass string, headers map[string]string, sdpOffer []byte, setState sipRespFunc, onProvisional provisionalRespFunc) (_ *sip.Response, retErr error) {
	ctx, span := Tracer.Start(ctx, "sip.outbound.Invite")
	defer span.End()
	c.mu.Lock()
	defer c.mu.Unlock()

	var (
		sipHeaders         Headers
		authHeader         = ""
		authHeaderRespName string
		req                *sip.Request
		resp               *sip.Response
		respAt             time.Time
		err                error
	)
	// A final non-2xx response fails the INVITE, and so does a 401/407 we
	// can't answer. resp is nil when no final response arrived; it is the 200
	// when the call fails after the answer.
	defer func() {
		if retErr == nil || resp == nil || resp.StatusCode == sip.StatusOK {
			return
		}
		c.finalStatus = int(resp.StatusCode)
		if resp.StatusCode < 300 {
			// TODO: an unexpected 2xx sets up a dialog on the remote side, but we
			// neither ACK nor hang it up. ACK and BYE it, or treat it as a 200.
			return // we reject an unexpected 2xx; the remote side didn't fail the call
		}
		c.emitEvent(SignalingEvent{
			Type:       EventFailed,
			Time:       respAt,
			SIPMethod:  string(sip.INVITE),
			StatusCode: int(resp.StatusCode),
			CSeq:       requestCSeq(req),
			Reason:     messageCause(resp),
		})
	}()
	if keys := maps.Keys(headers); len(keys) != 0 {
		sort.Strings(keys)
		for _, key := range keys {
			sipHeaders = append(sipHeaders, sip.NewHeader(key, headers[key]))
		}
	}

	dest := c.resolveDest(ctx, headers)

authLoop:
	for try := 0; ; try++ {
		if try >= 5 {
			return nil, authError(ErrAuthMaxRetry, resp)
		}
		req, resp, err = c.attemptInvite(ctx, sip.CallIDHeader(c.callID), dest, sdpOffer, authHeaderRespName, authHeader, sipHeaders, setState, onProvisional)
		if err != nil {
			return nil, err
		}
		respAt = time.Now()
		switch resp.StatusCode {
		case sip.StatusOK:
			c.finalStatus = int(resp.StatusCode)
			c.emitEvent(SignalingEvent{Type: EventAnsweredReceived, Time: respAt, SIPMethod: string(sip.INVITE), StatusCode: int(resp.StatusCode), CSeq: requestCSeq(req)})
		case sip.StatusUnauthorized, sip.StatusProxyAuthRequired:
			c.emitEvent(SignalingEvent{Type: EventAuthChallenged, Time: respAt, SIPMethod: string(sip.INVITE), StatusCode: int(resp.StatusCode), CSeq: requestCSeq(req)})
		}
		var authHeaderName string
		switch resp.StatusCode {
		case sip.StatusOK:
			break authLoop
		default:
			st := sipStatusFromResponse(resp)
			if blocked := carrierBlockFromResponse(resp, st); blocked != nil {
				return nil, fmt.Errorf("INVITE blocked by carrier: %w", blocked)
			}
			return nil, fmt.Errorf("unexpected status from INVITE response: %w", st)
		case sip.StatusBadRequest,
			sip.StatusNotFound,
			sip.StatusTemporarilyUnavailable,
			sip.StatusNotAcceptableHere,
			sip.StatusBusyHere:
			st := sipStatusFromResponse(resp)
			if blocked := carrierBlockFromResponse(resp, st); blocked != nil {
				return nil, fmt.Errorf("INVITE blocked by carrier: %w", blocked)
			}
			return nil, fmt.Errorf("INVITE failed: %w", st)
		case sip.StatusUnauthorized:
			authHeaderName = "WWW-Authenticate"
			authHeaderRespName = "Authorization"
		case sip.StatusProxyAuthRequired:
			authHeaderName = "Proxy-Authenticate"
			authHeaderRespName = "Proxy-Authorization"
		}
		c.log.Infow("auth requested", "status", resp.StatusCode, "body", string(resp.Body()))
		// auth required
		if user == "" || pass == "" {
			return nil, authError(ErrAuthMissingCreds, resp)
		}
		headerVal := resp.GetHeader(authHeaderName)
		if headerVal == nil {
			return nil, authError(ErrAuthNoHeader, resp)
		}
		challengeStr := headerVal.Value()
		challenge, err := digest.ParseChallenge(challengeStr)
		if err != nil {
			return nil, psrpc.NewErrorf(psrpc.Internal, "invalid challenge %q: %v", challengeStr, err)
		}
		toHeader := resp.To()
		if toHeader == nil {
			return nil, psrpc.NewErrorf(psrpc.Internal, "no 'To' header on Response")
		}

		cred, err := digest.Digest(challenge, digest.Options{
			Method:   req.Method.String(),
			URI:      toHeader.Address.String(),
			Username: user,
			Password: pass,
		})
		if err != nil {
			return nil, err
		}
		authHeader = cred.String()
		// Try again with a computed digest
	}

	c.invite, c.inviteOk = req, resp
	toHeader := resp.To()
	if toHeader == nil {
		return nil, psrpc.NewErrorf(psrpc.Internal, "no To header in INVITE response")
	}
	var ok bool
	c.tag, ok = getTagFrom(toHeader.Params)
	if !ok {
		return nil, psrpc.NewErrorf(psrpc.Internal, "no tag in To header in INVITE response")
	}

	applyInviteResponse(req, resp)
	return resp, nil
}

// applyInviteResponse rewrites the INVITE request in place so ACK/BYE built from
// it reach the answering party: recipient from Contact, route set from
// Record-Route, and the cached destination flushed when either changed. We don't
// plumb the request back to the caller, so we mutate it to update the route set.
func applyInviteResponse(req *sip.Request, resp *sip.Response) {
	flushDestinationCache := false
	if cont := resp.Contact(); cont != nil {
		newContact := cont.Address
		if newContact.Port == 0 {
			newContact.Port = 5060
		}
		oldRecipient := req.Recipient
		if oldRecipient.Port == 0 {
			oldRecipient.Port = 5060
		}
		flushDestinationCache = !strings.EqualFold(oldRecipient.Host, newContact.Host) || oldRecipient.Port != newContact.Port
		req.Recipient = newContact
	}

	// We currently don't plumb the request back to caller to construct the ACK with.
	// Thus, we need to modify the request to update any route sets.
	for req.RemoveHeader("Route") {
		flushDestinationCache = true
	}
	for _, hdr := range resp.GetHeaders("Record-Route") {
		flushDestinationCache = true
		req.PrependHeader(&sip.RouteHeader{Address: hdr.(*sip.RecordRouteHeader).Address})
	}

	if flushDestinationCache {
		req.MessageData.SetDestination("") // Undo destination fixing
	}
}

func (c *sipOutbound) AcceptBye(req *sip.Request, tx sip.ServerTransaction) {
	_ = tx.Respond(newResponse(req, 200, "", nil))
	c.mu.Lock()
	defer c.mu.Unlock()
	c.drop() // mark as closed
}

func (c *sipOutbound) AckInviteOK(ctx context.Context) error {
	ctx, span := Tracer.Start(ctx, "sip.outbound.AckInviteOK")
	defer span.End()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.invite == nil || c.inviteOk == nil {
		return psrpc.NewErrorf(psrpc.Canceled, "call already closed")
	}
	if err := c.cli.sipCli.WriteRequest(sip.NewAckRequest(c.invite, c.inviteOk, nil)); err != nil {
		return err
	}
	c.emitEvent(SignalingEvent{Type: EventAckSent, Time: time.Now(), SIPMethod: string(sip.ACK), CSeq: requestCSeq(c.invite)})
	return nil
}

// resolveDest resolves the request URI up front so the INVITE carries an
// address rather than a hostname. Only calls whose project enables SRV go
// through this; everyone else gets an empty address and the transport layer
// resolves as it always has.
//
// Resolution has to happen here rather than in the transport layer because the
// SRV choice is per project, and the layer is shared by every call in the
// process.
func (c *sipOutbound) resolveDest(ctx context.Context, headers map[string]string) string {
	if !c.preferSRV {
		return ""
	}
	// With a Route header the request goes to the proxy, not to the request URI,
	// so resolving the request URI picks the wrong host.
	if len(c.routeHeaders) != 0 {
		return ""
	}
	for k := range headers {
		if strings.EqualFold(k, "Route") {
			return ""
		}
	}

	addr, err := c.cli.sipCli.ResolveAddrPreferSRV(ctx, uriTransport(c.uri), c.uri.Host, c.uri.Port, c.uri.Scheme)
	if err != nil {
		// Leave the address empty and let the transport layer try its own way.
		c.log.Warnw("could not resolve destination, falling back to transport resolution", err,
			"host", c.uri.Host, "port", c.uri.Port)
		return ""
	}
	return addr.String()
}

// uriTransport returns the transport a request to uri will use, matching how
// sipgo derives it from the request.
func uriTransport(uri *sip.Uri) string {
	if uri.UriParams != nil {
		if v, ok := uri.UriParams.Get("transport"); ok && v != "" {
			return strings.ToLower(v)
		}
	}
	if strings.EqualFold(uri.Scheme, "sips") {
		return "tls"
	}
	return "udp"
}

func (c *sipOutbound) attemptInvite(ctx context.Context, callID sip.CallIDHeader, dest string, offer []byte, authHeaderName, authHeader string, headers Headers, setState sipRespFunc, onProvisional provisionalRespFunc) (*sip.Request, *sip.Response, error) {
	ctx, span := Tracer.Start(ctx, "sip.outbound.attemptInvite")
	defer span.End()
	req := sip.NewRequest(sip.INVITE, *c.uri)
	if dest != "" {
		// Send to the address we resolved, keeping the request URI as configured.
		// The port belongs to this address and must not come from anywhere else.
		req.SetDestination(dest)
	}
	c.setCSeq(req)
	req.RemoveHeader("Call-ID")
	req.AppendHeader(&callID)

	req.SetBody(offer)
	req.AppendHeader(c.to)
	req.AppendHeader(c.from)
	req.AppendHeader(c.contact)

	req.AppendHeader(sip.NewHeader("Content-Type", "application/sdp"))
	req.AppendHeader(sip.NewHeader("Allow", "INVITE, ACK, CANCEL, BYE, NOTIFY, REFER, MESSAGE, OPTIONS, INFO, SUBSCRIBE"))

	if authHeader != "" {
		req.AppendHeader(sip.NewHeader(authHeaderName, authHeader))
	}
	for _, h := range headers {
		req.AppendHeader(h)
	}

	for _, route := range c.routeHeaders {
		req.PrependHeader(sip.NewHeader("Route", route))
	}

	cseq := requestCSeq(req)
	tx, err := c.cli.sipCli.TransactionRequest(req)
	if err != nil {
		return nil, nil, err
	}
	// Timed after TransactionRequest, which may first connect over TCP/TLS.
	c.emitEvent(SignalingEvent{Type: EventInviteSent, Time: time.Now(), SIPMethod: string(sip.INVITE), CSeq: cseq, Transport: Transport(strings.ToLower(req.Transport()))})
	handedOff := false
	defer func() {
		if !handedOff {
			tx.Terminate()
		}
	}()

	// Log the actual local port used for TCP connections from the DialPort range
	if req.Transport() == "TCP" {
		// Type-assert to *sipgo.Client to access the embedded UserAgent
		if sipClient, ok := c.cli.sipCli.(*sipgo.Client); ok {
			if tpl := sipClient.TransportLayer(); tpl != nil {
				// Try to get the connection using the destination address
				// The connection should be available after TransactionRequest creates it
				if dest := req.Destination(); dest != "" {
					if conn, err := tpl.GetConnection("tcp", dest); err == nil && conn != nil {
						if tcpAddr, ok := conn.LocalAddr().(*net.TCPAddr); ok && tcpAddr != nil {
							c.log.Debugw("TCP connection using port on cloud-sip side", "port", tcpAddr.Port)
						}
					}
				}
			}
		}
	}

	// Report the first response with each 1xx code; the caller holds c.mu.
	onResponse := func(code sip.StatusCode, hdrs Headers) {
		if code < 200 && !c.provisional[code] {
			if c.provisional == nil {
				c.provisional = make(map[sip.StatusCode]bool)
			}
			c.provisional[code] = true
			c.emitEvent(SignalingEvent{Type: EventProvisionalReceived, Time: time.Now(), SIPMethod: string(sip.INVITE), StatusCode: int(code), CSeq: cseq})
		}
		if setState != nil {
			setState(code, hdrs)
		}
	}
	resp, cancelled, err := sipResponse(ctx, tx, c.closing.Watch(), onResponse, onProvisional)
	if cancelled != "" {
		c.emitEvent(SignalingEvent{Type: EventCancelSent, Time: time.Now(), SIPMethod: string(sip.CANCEL), CSeq: cseq, Reason: cancelled})
		// Cancelled: return now, but watch for a racing 2xx in the background.
		handedOff = true
		go watchCancelledInvite(c.log, c.cli.sipCli, c.getHeaders, req, tx, func(res *sip.Response) {
			c.emitEvent(SignalingEvent{Type: EventLateAnswerReceived, Time: time.Now(), SIPMethod: string(sip.INVITE), StatusCode: int(res.StatusCode), CSeq: cseq})
		})
	}
	return req, resp, err
}

func (c *sipOutbound) WriteRequest(req *sip.Request) error {
	return c.cli.sipCli.WriteRequest(req)
}

func (c *sipOutbound) Transaction(req *sip.Request) (sip.ClientTransaction, error) {
	return c.cli.sipCli.TransactionRequest(req)
}

func (c *sipOutbound) setCSeq(req *sip.Request) {
	setCSeq(req, c.nextCSeq)

	c.nextCSeq++
}

func (c *sipOutbound) sendBye(ctx context.Context, headers map[string]string) {
	ctx = context.WithoutCancel(ctx)
	if c.invite == nil || c.inviteOk == nil {
		return // call wasn't established
	}
	ctx, span := Tracer.Start(ctx, "sip.outbound.sendBye")
	defer span.End()
	r := sip.NewByeRequest(c.invite, c.inviteOk, nil)
	r.AppendHeader(sip.NewHeader("User-Agent", "LiveKit"))
	if c.getHeaders != nil {
		for k, v := range c.getHeaders(nil) {
			r.AppendHeader(sip.NewHeader(k, v))
		}
	}
	for k, v := range headers {
		r.AppendHeader(sip.NewHeader(k, v))
	}
	ev := SignalingEvent{Type: EventByeSent, Time: time.Now(), SIPMethod: string(sip.BYE)}
	if c.closing.IsBroken() {
		// do not wait for a response
		_ = c.WriteRequest(r)
		ev.CSeq = requestCSeq(r)
		c.emitEvent(ev)
		return
	}
	c.setCSeq(r)
	c.drop()
	ev.CSeq = requestCSeq(r)
	res, err := sendBye(ctx, c.log, c, r)
	ev.Duration = time.Since(ev.Time)
	ev.Result = byeOutcome(res, err)
	if res != nil {
		ev.StatusCode = int(res.StatusCode)
	}
	c.emitEvent(ev)
}

func (c *sipOutbound) sendCancel(ctx context.Context, headers map[string]string) {
	ctx = context.WithoutCancel(ctx)
	if c.invite == nil {
		return
	}
	ctx, span := Tracer.Start(ctx, "sip.outbound.sendCancel")
	defer span.End()
	r := sip.NewCancelRequest(c.invite)
	r.AppendHeader(sip.NewHeader("User-Agent", "LiveKit"))
	if c.getHeaders != nil {
		for k, v := range c.getHeaders(nil) {
			r.AppendHeader(sip.NewHeader(k, v))
		}
	}
	for k, v := range headers {
		r.AppendHeader(sip.NewHeader(k, v))
	}
	_ = c.WriteRequest(r)
	c.drop()
}

func (c *sipOutbound) drop() {
	c.invite = nil
	c.inviteOk = nil
	c.nextCSeq = 0
}

func (c *sipOutbound) Drop() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.drop()
}

func (c *sipOutbound) transferCall(ctx context.Context, transferTo string, headers map[string]string, callDone <-chan struct{}) error {
	c.mu.Lock()

	if c.invite == nil || c.inviteOk == nil {
		c.mu.Unlock()
		return psrpc.NewErrorf(psrpc.FailedPrecondition, "can't transfer non established call") // call wasn't established
	}

	if c.closing.IsBroken() {
		c.mu.Unlock()
		return psrpc.NewErrorf(psrpc.FailedPrecondition, "can't transfer hung up call")
	}

	if c.getHeaders != nil {
		headers = c.getHeaders(headers)
	}

	req := NewReferRequest(c.invite, c.inviteOk, c.contact, transferTo, headers)
	c.setCSeq(req)
	cseq := req.CSeq()

	if cseq == nil {
		c.mu.Unlock()
		return psrpc.NewErrorf(psrpc.Internal, "missing CSeq header in REFER request")
	}
	c.referCseq = cseq.SeqNo
	c.mu.Unlock()

	sentAt := time.Now()
	res, err := sendRefer(ctx, c, req, c.closing.Watch())
	c.emitEvent(referSentEvent(req, sentAt, res, err))
	if err != nil {
		return err
	}

	return waitReferResult(ctx, c.log, callDone, c.referDone)
}

func (c *sipOutbound) handleNotify(req *sip.Request, tx sip.ServerTransaction) error {
	receivedAt := time.Now()
	info, err := handleNotify(req)
	if err != nil {
		c.log.Infow("error parsing NOTIFY request", "error", err)

		return err
	}

	c.log.Infow("handling NOTIFY", "method", info.Method, "status", info.Status,
		"reason", info.Reason, "cseq", info.CSeq, "subscription", info.Sub.String())

	switch info.Method {
	default:
		return nil
	case sip.REFER:
		// Read referCseq under the lock, then release it before handing the
		// result over. That handoff can park on the unbuffered channel for
		// notifyAckTimeout, and while we hold the read lock every caller of
		// c.mu.Lock() waits: AcceptBye and Close among them, so an arriving BYE
		// would be what we blocked.
		c.mu.RLock()
		referCseq := c.referCseq
		c.mu.RUnlock()
		// Emit before the handoff: the handoff can end the transfer.
		if isNotifyForRefer(info, referCseq) {
			c.emitEvent(referNotifyEvent(req, receivedAt, info))
		}
		handleReferNotify(info, referCseq, c.referDone)
		return nil
	}
}

func (c *sipOutbound) Close(ctx context.Context, headers map[string]string) {
	ctx = context.WithoutCancel(ctx)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.inviteOk != nil {
		c.sendBye(ctx, headers)
	} else if c.invite != nil {
		c.sendCancel(ctx, headers)
	} else {
		c.drop()
	}
}
