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
	"net/netip"
	"time"

	psdp "github.com/pion/sdp/v3"

	"github.com/livekit/protocol/logger"

	"github.com/livekit/sip/pkg/h323/call"
	"github.com/livekit/sip/pkg/h323/h245"
)

// H.323 video. The endpoint's video is negotiated in H.245 (pkg/h323/call) instead of SDP; the
// result is turned into the VideoConfig SIP video uses, and from there the video port, room
// publishing, speaker forwarding and the grid are SIP's. Keyframe requests go to the endpoint as
// H.245 fast update commands (and RTCP PLI), and its fast update commands reach the room as
// keyframe requests.

const (
	// h323VideoReceiveLevel is the H.264 level we receive from endpoints: 4.0 (1080p30). Room
	// subscribers decode it; the bit rate is capped by video.max_bitrate_kbps.
	h323VideoReceiveLevel = 40
	// h323VideoSendLevel is the most we send: 3.1 (720p30), what room cameras and the grid are.
	h323VideoSendLevel = 31
)

// h323LocalVideo is our side of an H.323 call's video, or nil when the call has no video port
// (video disabled, or no port could be allocated).
func (cm *callManager) h323LocalVideo(media MediaPort) *call.LocalVideo {
	dv, ok := media.(DirectVideoPort)
	if !ok {
		return nil
	}
	port, opts, ok := dv.DirectVideo()
	if !ok {
		return nil
	}
	bitrate := opts.bitrateKbps() * 1000
	rtp := netip.AddrPortFrom(cm.sconf.MediaIP, uint16(port))
	return &call.LocalVideo{
		RTP:  rtp,
		RTCP: netip.AddrPortFrom(rtp.Addr(), rtp.Port()+1),
		Receive: h245.H264{
			Profiles:   h245.H264ProfileBaseline | h245.H264ProfileHigh,
			Level:      h245.H241Level(h323VideoReceiveLevel),
			MaxBitRate: bitrate,
		},
		Send: h245.H264{
			Profiles:   h245.H264ProfileBaseline,
			Level:      h245.H241Level(h323VideoSendLevel),
			MaxBitRate: bitrate,
		},
	}
}

// h323VideoConfig is the VideoConfig of negotiated H.323 video.
func h323VideoConfig(vm *call.VideoMedia) *VideoConfig {
	if vm == nil || !vm.Sends && !vm.Receives {
		return nil
	}
	conf := &VideoConfig{
		PayloadType:        uint8(vm.SendPT),
		ReceivePayloadType: uint8(vm.ReceivePT),
		Params: H264Params{
			ProfileLevelID:    vm.PeerReceive.ProfileLevelID(),
			PacketizationMode: vm.PacketizationMode,
			MaxFS:             vm.PeerReceive.MaxFS,
			MaxMBPS:           vm.PeerReceive.MaxMBPS,
		},
		Remote:      vm.Remote,
		RemoteRTCP:  vm.RemoteRTCP,
		PeerBitrate: uint64(max(vm.MaxBitRate, 0)),
	}
	switch {
	case vm.Sends && vm.Receives:
		conf.PeerDirection = psdp.DirectionSendRecv
	case vm.Receives: // the endpoint only sends
		conf.PeerDirection = psdp.DirectionSendOnly
	default: // the endpoint only receives
		conf.PeerDirection = psdp.DirectionRecvOnly
	}
	return conf
}

// h323Video is the video side of an H.323 call, answering or calling.
type h323Video interface {
	Video(ctx context.Context, grace time.Duration) *call.VideoMedia
	RequestVideoFastUpdate()
	OnVideoFastUpdate(fn func())
}

// h323StartVideo waits for the call's video to be negotiated, then connects it to the room as
// SIP video is: published, and room video sent back forwarded or composed. Video problems never
// end the call. Run it once the call's audio is connected to the room.
func h323StartVideo(ctx context.Context, log logger.Logger, media MediaPort, room RoomInterface, cv *callVideo, c h323Video) {
	dv, ok := media.(DirectVideoPort)
	if !ok {
		return
	}
	if _, _, ok := dv.DirectVideo(); !ok {
		return
	}
	vm := c.Video(ctx, call.DefaultVideoGrace)
	if ctx.Err() != nil {
		return // the call ended
	}
	conf := h323VideoConfig(vm)
	if conf == nil {
		log.Infow("H.323 call without video")
		return
	}
	if err := dv.ConfigureDirectVideo(conf); err != nil {
		log.Warnw("cannot start H.323 video, continuing audio-only", err)
		return
	}
	log.Infow("H.323 video",
		"sends", vm.Sends, "receives", vm.Receives,
		"peerReceives", vm.PeerReceive.String(), "peerSends", vm.PeerSends.String(),
		"packetizationMode", vm.PacketizationMode, "maxBitRate", vm.MaxBitRate)
	c.OnVideoFastUpdate(func() {
		if v := media.Video(); v != nil {
			v.KeyframeRequested()
		}
	})
	cv.connect(log, media, room, c.RequestVideoFastUpdate)
}
