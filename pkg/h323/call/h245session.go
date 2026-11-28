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
	"crypto/rand"
	"encoding/binary"
	"net/netip"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/livekit/protocol/logger"

	"github.com/livekit/sip/pkg/h323/h245"
)

// h245Session runs the H.245 procedures of one call, answering or calling: capability exchange,
// master/slave determination and one audio channel each way. The media port has one codec both
// ways, so our channel always carries the codec of the remote's channel.
//
// It only builds replies: its owner sends them, tunnelled or on the H.245 connection.
type h245Session struct {
	log    logger.Logger
	ourMSD h245.MasterSlaveDetermination
	// openOnCaps opens our channel as soon as the remote's capabilities are known and
	// master/slave determination is done (the calling side), choosing among our codecs those it
	// can receive. Otherwise our channel opens when the remote opens its own (the answering side,
	// as h323plus does).
	openOnCaps bool
	onEnd      func() // the remote ended the session
	onDTMF     func(digits string)
	// onFastUpdate is called when the remote asks us for a full video picture.
	onFastUpdate atomic.Pointer[func()]

	mu         sync.Mutex
	tcsSeq     uint8
	used       bool
	local      *localMedia
	remoteTCS  *h245.TerminalCapabilitySet
	msdDone    bool
	remoteOLC  *h245.OpenLogicalChannel // their audio channel
	ourChannel uint16                   // our channel's number, 0 until opened
	ourAudio   h245.Audio
	ourOLCAck  *h245.OpenLogicalChannelAck
	negotiated chan struct{}
	video      videoState
}

// localMedia is our side of the media.
type localMedia struct {
	RTP, RTCP netip.AddrPort
	// Codecs we accept, in order of preference, with the largest packet we send (ms).
	Codecs []h245.Audio
	// Video is our side of H.264 video; nil for audio-only calls.
	Video *LocalVideo
}

func newH245Session(log logger.Logger, openOnCaps bool) *h245Session {
	var sdn [4]byte
	_, _ = rand.Read(sdn[:])
	return &h245Session{
		log:        log,
		openOnCaps: openOnCaps,
		ourMSD:     h245.MasterSlaveDetermination{TerminalType: h245.TerminalTypeOurs, StatusDeterminationNumber: binary.BigEndian.Uint32(sdn[:]) & 0xffffff},
		negotiated: make(chan struct{}),
		video:      videoState{settled: make(chan struct{})},
	}
}

func audioOf(codecs []h245.AudioCodec, frames int) []h245.Audio {
	out := make([]h245.Audio, 0, len(codecs))
	for _, c := range codecs {
		out = append(out, h245.Audio{Codec: c, Frames: frames})
	}
	return out
}

// setLocal sets our side of the media: from then on the remote's channel can be accepted.
func (s *h245Session) setLocal(m *localMedia) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.local = m
}

// isUsed reports whether H.245 was started (a capability set sent).
func (s *h245Session) isUsed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.used
}

// start returns our opening messages: our capabilities, and our master/slave determination.
func (s *h245Session) start(codecs []h245.AudioCodec) [][]byte {
	return [][]byte{s.tcs(codecs), h245.EncodeMSD(s.ourMSD)}
}

// tcs returns our capability set.
func (s *h245Session) tcs(codecs []h245.AudioCodec) []byte {
	s.mu.Lock()
	s.tcsSeq++
	seq := s.tcsSeq
	s.used = true
	local := s.local
	s.mu.Unlock()
	tcs := &h245.TerminalCapabilitySet{SeqNum: seq, TelephoneEventPT: telephoneEventPT, Audio: audioOf(codecs, 30)}
	if local != nil && local.Video != nil {
		tcs.Video = []h245.H264{local.Video.Receive}
	}
	return h245.EncodeTCS(tcs)
}

func (s *h245Session) done() <-chan struct{} { return s.negotiated }

func (s *h245Session) negotiationDoneLocked() {
	select {
	case <-s.negotiated:
	default:
		close(s.negotiated)
	}
}

// media returns the negotiated media once done() is closed.
func (s *h245Session) media() (*Media, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ourOLCAck == nil || s.remoteOLC == nil || s.ourAudio.Codec != s.remoteOLC.Forward.Audio.Codec {
		return nil, ErrNoMedia
	}
	return &Media{Codec: s.ourAudio.Codec, Frames: s.remoteOLC.Forward.Audio.Frames, Remote: s.ourOLCAck.MediaChannel}, nil
}

// handle runs the procedures for received messages and returns the replies.
func (s *h245Session) handle(msgs []*h245.Message) [][]byte {
	var out [][]byte
	for _, m := range msgs {
		s.log.Debugw("H.245 received", "message", m.String())
		switch {
		case m.Kind == h245.Request && m.Type == h245.ReqTCS && m.TCS != nil:
			out = append(out, h245.EncodeTCSAck(m.TCS.SeqNum))
			s.mu.Lock()
			if !m.TCS.Empty {
				s.remoteTCS = m.TCS
			}
			out = append(out, s.maybeOpenLocked()...)
			s.mu.Unlock()
		case m.Kind == h245.Request && m.Type == h245.ReqMSD && m.MSD != nil:
			master, ok := h245.Determine(s.ourMSD, *m.MSD)
			if !ok {
				master = false // identical numbers: yield
			}
			out = append(out, h245.EncodeMSDAck(!master))
			s.mu.Lock()
			s.msdDone = true
			out = append(out, s.maybeOpenLocked()...)
			s.mu.Unlock()
		case m.Kind == h245.Response && m.Type == h245.RespMSDAck:
			s.mu.Lock()
			s.msdDone = true
			out = append(out, s.maybeOpenLocked()...)
			s.mu.Unlock()
		case m.Kind == h245.Request && m.Type == h245.ReqOLC && m.OLC != nil && m.OLC.Forward.Video != nil:
			out = append(out, s.onVideoOLC(m.OLC)...)
		case m.Kind == h245.Request && m.Type == h245.ReqOLC && m.OLC != nil:
			out = append(out, s.onOLC(m.OLC)...)
		case m.Kind == h245.Request && m.Type == h245.ReqOLC:
			// Not decodable (a data channel, an encrypted one...): refuse the channel it names.
			out = append(out, h245.EncodeOLCReject(max(m.Channel, 1), h245.OLCRejectDataTypeNotSupported))
		case m.Kind == h245.Request && m.Type == h245.ReqCLC:
			out = append(out, h245.EncodeCLCAck(m.Channel))
		case m.Kind == h245.Request && m.Type == h245.ReqRoundTripDelay:
			out = append(out, h245.EncodeRoundTripDelayResponse(m.SeqNum))
		case m.Kind == h245.Response && m.Type == h245.RespOLCAck && m.OLCAck != nil && s.isVideoChannel(m.OLCAck.Channel):
			s.onVideoOLCAck(m.OLCAck)
		case m.Kind == h245.Response && m.Type == h245.RespOLCAck && m.OLCAck != nil:
			s.onOLCAck(m.OLCAck)
		case m.Kind == h245.Response && m.Type == h245.RespOLCReject && m.OLCReject != nil && s.isVideoChannel(m.OLCReject.Channel):
			out = append(out, s.onVideoOLCReject(m.OLCReject)...)
		case m.Kind == h245.Response && m.Type == h245.RespOLCReject:
			s.mu.Lock()
			if m.OLCReject == nil || m.OLCReject.Channel == s.ourChannel {
				s.log.Infow("remote refused our audio channel")
				s.negotiationDoneLocked()
			}
			s.mu.Unlock()
		case m.Kind == h245.Command && m.VideoFastUpdate:
			if fn := s.onFastUpdate.Load(); fn != nil {
				(*fn)()
			}
		case m.Kind == h245.Command && m.FlowControl != nil:
			s.onFlowControl(m.Channel, m.FlowControl)
		case m.Kind == h245.Command && m.EndSession:
			if s.onEnd != nil {
				go s.onEnd()
			}
		case m.Kind == h245.Indication && m.Type == h245.IndUserInput:
			if s.onDTMF != nil {
				s.onDTMF(m.UserInput)
			}
		case m.Kind == h245.Request:
			if fnu, ok := h245.EncodeFunctionNotUnderstood(m); ok {
				out = append(out, fnu)
			}
		}
	}
	return out
}

// maybeOpenLocked opens our channels once we know what the remote receives: audio on the calling
// side, video on both.
func (s *h245Session) maybeOpenLocked() [][]byte {
	return append(s.maybeOpenAudioLocked(), s.maybeOpenVideoLocked()...)
}

func (s *h245Session) maybeOpenAudioLocked() [][]byte {
	if !s.openOnCaps || s.ourChannel != 0 || s.local == nil || s.remoteTCS == nil || !s.msdDone {
		return nil
	}
	if s.remoteOLC != nil {
		return nil // opened with its codec when its channel came
	}
	for _, a := range s.local.Codecs {
		for _, r := range s.remoteTCS.Audio {
			if r.Codec != a.Codec {
				continue
			}
			if r.Frames > 0 && r.Frames < a.Frames {
				a.Frames = r.Frames
			}
			return [][]byte{s.openLocked(a, sendChannel)}
		}
	}
	if len(s.remoteTCS.Audio) > 0 && !s.remoteTCS.Partial {
		s.log.Infow("remote receives none of our audio codecs", "remote", len(s.remoteTCS.Audio))
		s.negotiationDoneLocked()
	}
	// Otherwise its audio capabilities were not readable: wait for its channel.
	return nil
}

func (s *h245Session) openLocked(a h245.Audio, channel uint16) []byte {
	s.ourChannel, s.ourAudio, s.ourOLCAck = channel, a, nil
	return h245.EncodeOLC(&h245.OpenLogicalChannel{
		Channel: channel,
		Forward: h245.DataType{Audio: &a},
		ForwardParams: &h245.ChannelParams{
			SessionID:           h245.AudioSession,
			MediaControlChannel: s.local.RTCP,
			SilenceSuppression:  true,
		},
	})
}

// onOLC answers the remote's channel: we accept its audio if we support the codec, and our
// channel carries the same codec.
func (s *h245Session) onOLC(o *h245.OpenLogicalChannel) [][]byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.local
	if p == nil || o.Forward.Audio == nil || o.ForwardParams == nil || !slices.ContainsFunc(p.Codecs, func(a h245.Audio) bool { return a.Codec == o.Forward.Audio.Codec }) {
		return [][]byte{h245.EncodeOLCReject(o.Channel, h245.OLCRejectDataTypeNotSupported)}
	}
	if s.remoteOLC != nil && s.remoteOLC.Channel != o.Channel {
		return [][]byte{h245.EncodeOLCReject(o.Channel, h245.OLCRejectUnspecified)}
	}
	s.remoteOLC = o
	out := [][]byte{h245.EncodeOLCAck(&h245.OpenLogicalChannelAck{
		Channel:             o.Channel,
		SessionID:           o.ForwardParams.SessionID,
		MediaChannel:        p.RTP,
		MediaControlChannel: p.RTCP,
	})}
	audio := *o.Forward.Audio
	switch {
	case s.ourChannel == 0:
		out = append(out, s.openLocked(audio, sendChannel))
	case s.ourAudio.Codec != audio.Codec:
		// We opened ours with another codec: reopen it with theirs.
		s.log.Infow("remote chose another codec, reopening our channel", "ours", s.ourAudio.Codec.String(), "theirs", audio.Codec.String())
		out = append(out, h245.EncodeCLC(s.ourChannel), s.openLocked(audio, s.ourChannel+1))
	case s.ourOLCAck != nil:
		s.negotiationDoneLocked()
	}
	return out
}

func (s *h245Session) onOLCAck(a *h245.OpenLogicalChannelAck) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if a.Channel != s.ourChannel {
		return
	}
	s.ourOLCAck = a
	if s.remoteOLC != nil && s.remoteOLC.Forward.Audio.Codec == s.ourAudio.Codec {
		s.negotiationDoneLocked()
	}
}
