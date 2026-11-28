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

package call

import (
	"context"
	"net/netip"
	"time"

	"github.com/livekit/sip/pkg/h323/h245"
)

// H.264 video in H.245: one channel each way, negotiated next to audio and never blocking it.
//
// We open our channel once the remote's capability set says it receives H.264 and master/slave
// determination is done, in packetization mode 1 when it receives it (mode 0 otherwise, or when it
// refuses mode 1). Its channel is accepted when it carries H.264; others (H.263, H.239 content)
// are refused, and the call goes on without them.

const (
	// videoChannel is the number of the logical channel we send video on (+1 when reopened).
	videoChannel = 201
	// videoPayloadType is the dynamic RTP payload type of the H.264 we send.
	videoPayloadType = 97
	// DefaultVideoGrace is how long video may take to settle once audio is up.
	DefaultVideoGrace = 10 * time.Second
)

// LocalVideo is our side of H.264 video.
type LocalVideo struct {
	RTP, RTCP netip.AddrPort
	// Receive is what we announce we receive.
	Receive h245.H264
	// Send caps what we send (profile, level, bit rate), below what the remote receives.
	Send h245.H264
}

// VideoMedia is the negotiated video of a call.
type VideoMedia struct {
	// Sends reports that we send video (our channel was accepted), to Remote and RemoteRTCP.
	Sends bool
	// Receives reports that the remote sends us video (we accepted its channel).
	Receives   bool
	Remote     netip.AddrPort
	RemoteRTCP netip.AddrPort
	// SendPT and ReceivePT are the RTP payload types of each direction.
	SendPT    int
	ReceivePT int
	// PacketizationMode is the H.264 packetization mode of what we send.
	PacketizationMode int
	// PeerReceive is what the remote receives, which caps what we send.
	PeerReceive h245.H264
	// PeerSends is what the remote's channel carries.
	PeerSends h245.H264
	// MaxBitRate is the most we may send in bit/s: the remote's limits (0: none).
	MaxBitRate int
}

type videoState struct {
	ourChannel uint16
	ourMode    int
	ourSent    h245.H264
	retried    bool
	gaveUp     bool
	ourAck     *h245.OpenLogicalChannelAck
	remoteOLC  *h245.OpenLogicalChannel
	flowLimit  int
	settled    chan struct{}
}

func (s *h245Session) isVideoChannel(ch uint16) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return ch != 0 && ch == s.video.ourChannel
}

// remoteH264Locked is the H.264 the remote receives, if its capability set says.
func (s *h245Session) remoteH264Locked() (h245.H264, bool) {
	if s.remoteTCS == nil || len(s.remoteTCS.Video) == 0 {
		return h245.H264{}, false
	}
	return s.remoteTCS.Video[0], true
}

// maybeOpenVideoLocked opens our video channel once we know the remote receives H.264.
func (s *h245Session) maybeOpenVideoLocked() [][]byte {
	if s.local == nil || s.local.Video == nil || s.video.ourChannel != 0 || s.video.gaveUp || !s.msdDone {
		return nil
	}
	if _, ok := s.remoteH264Locked(); !ok {
		s.checkVideoSettledLocked()
		return nil
	}
	mode := 1
	if mode0, mode1, known := s.remoteTCS.H264PacketizationModes(); known && !mode1 && mode0 {
		mode = 0
	}
	return [][]byte{s.openVideoLocked(videoChannel, mode)}
}

// openVideoLocked opens our video channel: what we send, within what the remote receives.
func (s *h245Session) openVideoLocked(channel uint16, mode int) []byte {
	peer, _ := s.remoteH264Locked()
	send := s.local.Video.Send
	send.Profiles = h245.H264ProfileBaseline
	if peer.Level > 0 && peer.Level < send.Level {
		send.Level = peer.Level
	}
	if peer.MaxFS > 0 && (send.MaxFS == 0 || peer.MaxFS < send.MaxFS) {
		send.MaxFS = peer.MaxFS
	}
	if peer.MaxMBPS > 0 && (send.MaxMBPS == 0 || peer.MaxMBPS < send.MaxMBPS) {
		send.MaxMBPS = peer.MaxMBPS
	}
	if peer.MaxBitRate > 0 && (send.MaxBitRate == 0 || peer.MaxBitRate < send.MaxBitRate) {
		send.MaxBitRate = peer.MaxBitRate
	}
	s.video.ourChannel, s.video.ourMode, s.video.ourSent, s.video.ourAck = channel, mode, send, nil
	s.log.Debugw("opening our video channel", "channel", channel, "packetizationMode", mode, "h264", send.String())
	return h245.EncodeOLC(&h245.OpenLogicalChannel{
		Channel: channel,
		Forward: h245.DataType{Video: &h245.Video{H264: &send}},
		ForwardParams: &h245.ChannelParams{
			SessionID:           h245.VideoSession,
			MediaControlChannel: s.local.Video.RTCP,
			DynamicPayloadType:  videoPayloadType,
			MediaPacketization:  h245.H264Packetization(mode, videoPayloadType),
		},
	})
}

// onVideoOLC answers the remote's video channel: H.264 is accepted, anything else refused.
func (s *h245Session) onVideoOLC(o *h245.OpenLogicalChannel) [][]byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	v := o.Forward.Video
	if s.local == nil || s.local.Video == nil || v.H264 == nil || o.ForwardParams == nil {
		s.log.Infow("remote video channel refused", "channel", o.Channel, "kind", v.Kind, "h264", v.H264 != nil, "videoEnabled", s.local != nil && s.local.Video != nil)
		return [][]byte{h245.EncodeOLCReject(o.Channel, h245.OLCRejectDataTypeNotSupported)}
	}
	if s.video.remoteOLC != nil && s.video.remoteOLC.Channel != o.Channel {
		return [][]byte{h245.EncodeOLCReject(o.Channel, h245.OLCRejectUnspecified)}
	}
	s.video.remoteOLC = o
	s.log.Debugw("remote video channel accepted", "channel", o.Channel, "h264", v.H264.String())
	session := o.ForwardParams.SessionID
	if session == 0 {
		session = h245.VideoSession
	}
	s.checkVideoSettledLocked()
	return [][]byte{h245.EncodeOLCAck(&h245.OpenLogicalChannelAck{
		Channel:             o.Channel,
		SessionID:           session,
		MediaChannel:        s.local.Video.RTP,
		MediaControlChannel: s.local.Video.RTCP,
	})}
}

func (s *h245Session) onVideoOLCAck(a *h245.OpenLogicalChannelAck) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.video.ourAck = a
	s.log.Debugw("our video channel accepted", "channel", a.Channel, "remote", a.MediaChannel.String())
	s.checkVideoSettledLocked()
}

// onVideoOLCReject: refused in mode 1, we try mode 0 once; then we send no video.
func (s *h245Session) onVideoOLCReject(r *h245.OpenLogicalChannelReject) [][]byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.video.ourMode == 1 && !s.video.retried {
		s.video.retried = true
		s.log.Infow("remote refused our video channel in packetization mode 1, trying mode 0", "cause", r.Cause)
		return [][]byte{s.openVideoLocked(s.video.ourChannel+1, 0)}
	}
	s.log.Infow("remote refused our video channel", "cause", r.Cause)
	s.video.gaveUp = true
	s.checkVideoSettledLocked()
	return nil
}

func (s *h245Session) onFlowControl(channel uint16, fc *h245.FlowControl) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.log.Debugw("flow control", "channel", channel, "maxBitRate", fc.MaxBitRate)
	if channel == s.video.ourChannel {
		s.video.flowLimit = fc.MaxBitRate
	}
}

// checkVideoSettledLocked closes settled once both directions are resolved.
func (s *h245Session) checkVideoSettledLocked() {
	ours := s.video.ourAck != nil || s.video.gaveUp
	if s.remoteTCS != nil && !s.remoteTCS.Partial && len(s.remoteTCS.Video) == 0 {
		ours = true // it receives no H.264
	}
	if !ours || s.video.remoteOLC == nil {
		return
	}
	select {
	case <-s.video.settled:
	default:
		close(s.video.settled)
	}
}

// waitVideo waits until video settles, at most grace, and returns what was agreed (nil: none).
func (s *h245Session) waitVideo(ctx context.Context, grace time.Duration) *VideoMedia {
	s.mu.Lock()
	enabled := s.local != nil && s.local.Video != nil
	s.mu.Unlock()
	if !enabled {
		return nil
	}
	t := time.NewTimer(grace)
	defer t.Stop()
	select {
	case <-s.video.settled:
	case <-t.C:
	case <-ctx.Done():
	}
	return s.videoMedia()
}

func (s *h245Session) videoMedia() *VideoMedia {
	s.mu.Lock()
	defer s.mu.Unlock()
	v := &s.video
	m := &VideoMedia{
		Sends:             v.ourAck != nil && v.ourAck.MediaChannel.IsValid(),
		Receives:          v.remoteOLC != nil,
		SendPT:            videoPayloadType,
		PacketizationMode: v.ourMode,
	}
	if !m.Sends && !m.Receives {
		return nil
	}
	if peer, ok := s.remoteH264Locked(); ok {
		m.PeerReceive = peer
	}
	m.MaxBitRate = v.ourSent.MaxBitRate
	if v.flowLimit > 0 && (m.MaxBitRate == 0 || v.flowLimit < m.MaxBitRate) {
		m.MaxBitRate = v.flowLimit
	}
	if m.Sends {
		m.Remote, m.RemoteRTCP = v.ourAck.MediaChannel, v.ourAck.MediaControlChannel
	}
	if o := v.remoteOLC; o != nil {
		m.PeerSends = *o.Forward.Video.H264
		p := o.ForwardParams
		m.ReceivePT = p.DynamicPayloadType
		if m.ReceivePT == 0 && p.MediaPacketization != nil && p.MediaPacketization.PayloadType >= 0 {
			m.ReceivePT = p.MediaPacketization.PayloadType
		}
		if m.ReceivePT == 0 {
			m.ReceivePT = videoPayloadType
		}
		if !m.RemoteRTCP.IsValid() {
			m.RemoteRTCP = p.MediaControlChannel
		}
		if m.PeerReceive.Level == 0 {
			m.PeerReceive = m.PeerSends // its capability set was not readable: assume it receives what it sends
		}
	}
	return m
}

// fastUpdate is the command asking the remote for a full picture on its channel, or nil.
func (s *h245Session) fastUpdate() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.video.remoteOLC == nil {
		return nil
	}
	return h245.EncodeVideoFastUpdate(s.video.remoteOLC.Channel)
}
