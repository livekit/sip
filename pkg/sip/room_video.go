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
	return &VideoOptions{MaxBitrateKbps: conf.Video.MaxBitrateKbps}
}

// videoPublisher is a room that can publish SIP video. *Room implements it.
type videoPublisher interface {
	NewVideoTrack(onKeyframe func()) (VideoWriter, error)
	SetVideoOutput(out videoRTPWriter, quality livekit.VideoQuality) *videoForwarder
}

var _ videoPublisher = (*Room)(nil)

// callVideo connects a call's video to the room once: when media is connected at call setup,
// or later, when a re-INVITE adds video to a call that started audio-only.
type callVideo struct {
	ready     atomic.Bool // the call's audio is connected to the room
	connected atomic.Bool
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
		connectVideo(log, media, room, infoKeyframe)
	}
}

// connectVideo connects the call's video to the room in both directions, as negotiated:
// the SIP endpoint's camera is published into the room, and the active speaker's video is
// forwarded to the endpoint. infoKeyframe sends SIP INFO keyframe requests to endpoints without
// RTCP feedback. Video problems never fail the call.
func connectVideo(log logger.Logger, media MediaPort, room RoomInterface, infoKeyframe func()) {
	v := media.Video()
	if v == nil {
		return
	}
	pub, ok := room.(videoPublisher)
	if !ok {
		return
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
	if conf.PeerReceives() {
		if conf.Params.PacketizationMode != 1 {
			// Room video uses FU-A/STAP-A packets, which a mode 0 endpoint cannot receive.
			// Sending to it needs re-encoding (composite mode).
			log.Infow("SIP endpoint only accepts H.264 packetization mode 0, not forwarding room video")
			return
		}
		quality := videoQualityFor(conf)
		fw := pub.SetVideoOutput(v, quality)
		v.OnKeyframeRequest(fw.RequestKeyframe)
		log.Infow("forwarding room video to SIP", "quality", quality.String())
	}
}

// SetVideoOutput starts sending room video to the SIP endpoint through out, following the
// active speaker. It returns the forwarder, whose RequestKeyframe should be called when the
// SIP endpoint asks for a keyframe.
func (r *Room) SetVideoOutput(out videoRTPWriter, quality livekit.VideoQuality) *videoForwarder {
	vo := newRoomVideoOut(r.log, out, quality)
	if old := r.videoOut.Swap(vo); old != nil {
		old.close()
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
