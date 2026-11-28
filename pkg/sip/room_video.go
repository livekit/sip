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
	"strconv"
	"sync"
	"sync/atomic"

	"github.com/pion/rtcp"
	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"

	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
	lksdk "github.com/livekit/server-sdk-go/v2"

	"github.com/livekit/sip/pkg/config"
	"github.com/livekit/sip/pkg/videomix"
)

// h264TrackCodec is how the SIP endpoint's video is published: H.264 packetization mode 1,
// the format LiveKit and browsers negotiate. The endpoint's bitstream is forwarded as is;
// browsers decode Baseline, Main and High profiles alike.
var h264TrackCodec = webrtc.RTPCodecCapability{
	MimeType:    webrtc.MimeTypeH264,
	ClockRate:   h264ClockRate,
	SDPFmtpLine: "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=" + defaultProfileLevelID,
}

// NewVideoTrack publishes the SIP endpoint's camera video into the room, without transcoding.
// onKeyframe is called when room subscribers ask for a keyframe (PLI or FIR from the SFU).
func (r *Room) NewVideoTrack(onKeyframe func()) (VideoWriter, error) {
	track, err := lksdk.NewLocalTrack(h264TrackCodec, lksdk.WithRTCPHandler(func(p rtcp.Packet) {
		switch p.(type) {
		case *rtcp.PictureLossIndication, *rtcp.FullIntraRequest:
			if onKeyframe != nil {
				onKeyframe()
			}
		}
	}))
	if err != nil {
		return nil, err
	}
	room := r.room.Load()
	if room == nil {
		return nil, errRoomClosed
	}
	p := room.LocalParticipant
	pub, err := p.PublishTrack(track, &lksdk.TrackPublicationOptions{
		Name:   p.Identity() + " video",
		Source: livekit.TrackSource_CAMERA,
	})
	if err != nil {
		return nil, err
	}
	r.log.Infow("published SIP video track", "trackID", pub.SID())
	return &videoTrackWriter{log: r.log, track: track, lp: p, sid: pub.SID()}, nil
}

type videoTrackWriter struct {
	log   logger.Logger
	track *lksdk.LocalTrack
	lp    *lksdk.LocalParticipant
	sid   string
	once  sync.Once
}

func (w *videoTrackWriter) WriteRTP(p *rtp.Packet) error {
	return w.track.WriteRTP(p, nil)
}

func (w *videoTrackWriter) Close() error {
	var err error
	w.once.Do(func() {
		err = w.lp.UnpublishTrack(w.sid)
		if err != nil {
			w.log.Debugw("cannot unpublish SIP video track", "error", err)
		}
	})
	return err
}

// videoOptions returns the video options for a call, or nil if video is off.
// The "sip.video" feature flag overrides the static config either way.
func videoOptions(conf *config.Config, flags map[string]string) *VideoOptions {
	enabled := conf.Video.Enabled
	if v, ok := flags[videoFeatureFlag]; ok {
		if b, err := strconv.ParseBool(v); err == nil {
			enabled = b
		}
	}
	if !enabled {
		return nil
	}
	layout := VideoLayout(conf.Video.Layout)
	switch layout {
	case "":
		layout = VideoLayoutAuto
	case VideoLayoutSpeaker, VideoLayoutGrid, VideoLayoutAuto:
	default:
		layout = VideoLayoutSpeaker
	}
	c := conf.Video.Composite
	return &VideoOptions{
		MaxBitrateKbps: conf.Video.MaxBitrateKbps,
		Layout:         layout,
		Mixer: videomix.Config{
			Width:    c.Width,
			Height:   c.Height,
			FPS:      c.FPS,
			HWAccel:  videomix.HWAccel(c.HWAccel),
			MaxTiles: c.MaxTiles,
		},
	}
}

// videoPublisher is a room that can publish SIP video and send room video to SIP. *Room implements it.
type videoPublisher interface {
	NewVideoTrack(onKeyframe func()) (VideoWriter, error)
	SetVideoOutput(out videoRTPWriter, quality livekit.VideoQuality, composite compositeStarter, gridWhenGroup bool) *videoForwarder
	videoHubTarget() (videoHubTarget, bool)
	// localIdentity is the call's participant identity: composed pictures sent to the call leave it out.
	localIdentity() string
}

var _ videoPublisher = (*Room)(nil)

func (r *Room) localIdentity() string {
	if room := r.room.Load(); room != nil {
		return room.LocalParticipant.Identity()
	}
	return ""
}

func (r *Room) videoHubTarget() (videoHubTarget, bool) {
	t := r.hubTarget.Load()
	if t == nil || t.WsURL == "" || t.Room == "" {
		return videoHubTarget{}, false
	}
	return *t, true
}

// callVideo connects a call's video to the room once: when media is connected at call setup,
// or later, when a re-INVITE adds video to a call that started audio-only.
type callVideo struct {
	ready     atomic.Bool // the call's audio is connected to the room
	connected atomic.Bool
	mu        sync.Mutex
	release   func()
	closed    bool // the call ended: video is never connected again
}

// connect is called when the call's media is connected to the room.
func (cv *callVideo) connect(log logger.Logger, media MediaPort, room RoomInterface, infoKeyframe func()) {
	cv.ready.Store(true)
	cv.try(log, media, room, infoKeyframe)
}

// renegotiated is called after a re-INVITE, which may have added video.
func (cv *callVideo) renegotiated(log logger.Logger, media MediaPort, room RoomInterface, infoKeyframe func()) {
	if cv.ready.Load() {
		cv.try(log, media, room, infoKeyframe)
	}
}

func (cv *callVideo) try(log logger.Logger, media MediaPort, room RoomInterface, infoKeyframe func()) {
	if media == nil || room == nil || media.Video() == nil {
		return
	}
	if cv.connected.CompareAndSwap(false, true) {
		release := connectVideo(log, media, room, infoKeyframe)
		cv.mu.Lock()
		if cv.closed {
			// The call ended while video was being connected.
			cv.mu.Unlock()
			if release != nil {
				release()
			}
			return
		}
		cv.release = release
		cv.mu.Unlock()
	}
}

// close releases what the call holds on the room's video (its composition hub, if any).
func (cv *callVideo) close() {
	cv.mu.Lock()
	release := cv.release
	cv.release = nil
	cv.closed = true
	cv.mu.Unlock()
	if release != nil {
		release()
	}
}

// connectVideo connects the call's video to the room in both directions, as negotiated:
// the SIP endpoint's camera is published into the room, and room video is sent to the endpoint,
// forwarded or composed depending on the layout. infoKeyframe sends SIP INFO keyframe requests to
// endpoints without RTCP feedback. It returns a release function, or nil. Video problems never
// fail the call.
func connectVideo(log logger.Logger, media MediaPort, room RoomInterface, infoKeyframe func()) func() {
	v := media.Video()
	if v == nil {
		return nil
	}
	pub, ok := room.(videoPublisher)
	if !ok {
		return nil
	}
	v.SetSignalingKeyframeRequest(infoKeyframe)
	conf := v.Config()
	if conf.PeerSends() {
		w, err := pub.NewVideoTrack(v.RequestKeyframe)
		if err != nil {
			log.Warnw("cannot publish SIP video", err)
		} else if old := v.WriteInboundVideoTo(w); old != nil {
			_ = old.Close()
		}
	}
	if !conf.PeerReceives() {
		return nil
	}
	opts := v.Options()
	mode1 := conf.Params.PacketizationMode == 1
	wantGrid := opts != nil && opts.Layout == VideoLayoutGrid || !mode1
	if wantGrid {
		if release, err := connectComposite(log, v, pub, opts); err == nil {
			return release
		} else if mode1 {
			log.Infow("composed video unavailable, forwarding the active speaker", "reason", err)
		} else {
			// Room video uses FU-A/STAP-A packets, which a mode 0 endpoint cannot receive.
			log.Infow("SIP endpoint only accepts H.264 packetization mode 0 and composed video is unavailable, not sending room video", "reason", err)
			return nil
		}
	}
	quality := videoQualityFor(conf)
	var composite compositeStarter
	if videomix.Available() {
		// Screen shares, VP8/VP9 cameras and rooms with no camera on are sent transcoded.
		composite = func(view videomix.View, onPacket func(*rtp.Packet)) (func(), func(), error) {
			if view.Solo == "" {
				view.Exclude = pub.localIdentity()
			}
			out, release, err := subscribeComposite(log, v, pub, opts, view, onPacket)
			if err != nil {
				return nil, nil, err
			}
			return out.RequestKeyframe, release, nil
		}
	}
	// With layout auto, the grid is sent while 3 or more people are in the room, and the other
	// side's camera forwarded in a 1:1 call.
	gridWhenGroup := opts != nil && opts.Layout == VideoLayoutAuto && composite != nil
	fw := pub.SetVideoOutput(v, quality, composite, gridWhenGroup)
	v.OnKeyframeRequest(fw.RequestKeyframe)
	log.Infow("forwarding room video to SIP", "quality", quality.String(), "composite", composite != nil, "gridWhenGroup", gridWhenGroup)
	return nil
}

// connectComposite sends the room's composed video to the call, through the room's shared hub.
func connectComposite(log logger.Logger, v VideoPort, pub videoPublisher, opts *VideoOptions) (func(), error) {
	if !videomix.Available() {
		return nil, videomix.ErrUnavailable
	}
	view := videomix.View{Exclude: pub.localIdentity()}
	out, release, err := subscribeComposite(log, v, pub, opts, view, func(p *rtp.Packet) {
		_ = v.WriteRTP(&p.Header, p.Payload)
	})
	if err != nil {
		return nil, err
	}
	v.OnKeyframeRequest(out.RequestKeyframe)
	return func() {
		v.OnKeyframeRequest(nil)
		release()
	}, nil
}

// subscribeComposite subscribes the call to a composed picture of its room's shared hub,
// sized for the endpoint. release unsubscribes it.
func subscribeComposite(log logger.Logger, v VideoPort, pub videoPublisher, opts *VideoOptions, view videomix.View, onPacket func(*rtp.Packet)) (videomix.Output, func(), error) {
	if !videomix.Available() {
		return nil, nil, videomix.ErrUnavailable
	}
	target, ok := pub.videoHubTarget()
	if !ok {
		return nil, nil, errRoomClosed
	}
	var mconf videomix.Config
	maxKbps := defaultVideoBitrateKbps
	if opts != nil {
		mconf = opts.Mixer
		maxKbps = opts.bitrateKbps()
	}
	hub, releaseHub, err := defaultVideoHubs.acquire(log, target, mconf)
	if err != nil {
		return nil, nil, err
	}
	spec := compositeSpec(v.Config(), maxKbps)
	out, err := hub.addOutput(spec, view, onPacket)
	if err != nil {
		releaseHub()
		return nil, nil, err
	}
	log.Infow("sending composed room video to SIP", "spec", out.Spec().String(), "view", view.String())
	return out, func() {
		out.Close()
		releaseHub()
	}, nil
}

// SetVideoOutput starts sending room video to the SIP endpoint through out, following the
// active speaker; composite, if set, provides the composed picture for screen shares and for
// rooms with no H.264 camera on, and with gridWhenGroup, while 3 or more people are in the room. It
// returns the forwarder, whose RequestKeyframe should be called when the SIP endpoint asks for a
// keyframe.
func (r *Room) SetVideoOutput(out videoRTPWriter, quality livekit.VideoQuality, composite compositeStarter, gridWhenGroup bool) *videoForwarder {
	vo := newRoomVideoOut(r.log, out, quality, composite)
	vo.gridWhenGroup = gridWhenGroup
	if old := r.videoOut.Swap(vo); old != nil {
		old.close()
	}
	// Participants already in the room; later ones arrive through participantJoin.
	if room := r.room.Load(); room != nil {
		for _, rp := range room.GetRemoteParticipants() {
			vo.participantJoined(rp.Identity(), countsForLayout(rp.Kind()))
		}
	}
	// Tracks published before this call; later ones arrive through subscribeTo.
	if room := r.room.Load(); room != nil && r.subscribe.Load() {
		for _, rp := range room.GetRemoteParticipants() {
			for _, pub := range rp.TrackPublications() {
				if rpub, ok := pub.(*lksdk.RemoteTrackPublication); ok && rpub.Kind() == lksdk.TrackKindVideo {
					vo.addTrack(rpub, rp.Identity())
				}
			}
		}
	}
	return vo.fw
}

// forwardVideo reads a subscribed room video track and offers its packets to the forwarder.
func (r *Room) forwardVideo(log logger.Logger, track *webrtc.TrackRemote, pub *lksdk.RemoteTrackPublication, rp *lksdk.RemoteParticipant) {
	vo := r.videoOut.Load()
	if vo == nil {
		return
	}
	sid := pub.SID()
	ssrc := track.SSRC()
	vo.trackSubscribed(sid, func() { rp.WritePLI(ssrc) })
	log.Debugw("forwarding room video to SIP", "codec", track.Codec().MimeType)

	buf := make([]byte, videoMaxPacket)
	var pkt rtp.Packet
	for {
		n, _, err := track.Read(buf)
		if err != nil {
			return
		}
		if err := pkt.Unmarshal(buf[:n]); err != nil {
			continue
		}
		if err := vo.fw.WriteRTP(sid, &pkt); err != nil {
			log.Debugw("cannot forward room video", "error", err)
		}
	}
}

// countsForLayout reports whether a participant of this kind is a person for layout auto: SIP and
// H.323 endpoints (which join as SIP participants) and WebRTC users, not agents, egress or ingress.
func countsForLayout(kind lksdk.ParticipantKind) bool {
	return kind == lksdk.ParticipantStandard || kind == lksdk.ParticipantSIP
}
