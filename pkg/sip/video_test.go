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
	"encoding/base64"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pion/rtp"
	psdp "github.com/pion/sdp/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/livekit/media-sdk/sdp"
	"github.com/livekit/protocol/logger"

	"github.com/livekit/sip/pkg/config"
)

// Shaped like a Cisco CE (DX80/RoomOS) offer: mode 0 and mode 1 H.264 as separate payload types,
// FIR and PLI feedback, no rtcp-mux, a slides stream and BFCP.
const ciscoVideoOffer = `v=0
o=tandberg 3 1 IN IP4 127.0.0.1
s=-
c=IN IP4 127.0.0.1
b=AS:6000
t=0 0
m=audio 5004 RTP/AVP 8 101
a=rtpmap:8 PCMA/8000
a=rtpmap:101 telephone-event/8000
a=fmtp:101 0-15
a=sendrecv
m=video 5006 RTP/AVP 97 126
b=TIAS:6000000
a=rtpmap:97 H264/90000
a=fmtp:97 profile-level-id=428016;max-mbps=245000;max-fs=8160;max-smbps=245000
a=rtpmap:126 H264/90000
a=fmtp:126 profile-level-id=428016;packetization-mode=1;max-mbps=245000;max-fs=8160
a=rtcp-fb:* nack pli
a=rtcp-fb:* ccm fir
a=rtcp-fb:* ccm tmmbr
a=content:main
a=label:11
a=sendrecv
m=video 5008 RTP/AVP 97 126
a=rtpmap:97 H264/90000
a=rtpmap:126 H264/90000
a=fmtp:126 profile-level-id=428016;packetization-mode=1
a=content:slides
a=label:12
a=sendrecv
m=application 5070 UDP/BFCP *
a=floorctrl:c-s
a=floorid:2 mstrm:12
`

func crlfSDP(s string) []byte {
	return []byte(strings.ReplaceAll(s, "\n", "\r\n"))
}

func newVideoTestPort(t *testing.T, enc sdp.Encryption) *mediaPort {
	return newTestPort(t, logger.NewTestLogger(t), newTestConn(1), &MediaOptions{
		IP:         newIP("127.0.0.1"),
		Encryption: enc,
		Video:      &VideoOptions{MaxBitrateKbps: 1500},
	}, RoomSampleRate)
}

func parseSDP(t *testing.T, data []byte) *psdp.SessionDescription {
	t.Helper()
	var s psdp.SessionDescription
	require.NoError(t, s.Unmarshal(data))
	return &s
}

func attrValues(m *psdp.MediaDescription, key string) []string {
	var out []string
	for _, a := range m.Attributes {
		if a.Key == key {
			out = append(out, a.Value)
		}
	}
	return out
}

func TestParseH264Fmtp(t *testing.T) {
	sps := []byte{0x67, 0x42, 0xe0, 0x1f}
	pps := []byte{0x68, 0xce, 0x3c, 0x80}
	p := parseH264Fmtp("profile-level-id=42E01F; packetization-mode=1;level-asymmetry-allowed=1;max-fs=8160;max-mbps=245000;max-br=2000;sprop-parameter-sets=" +
		base64.StdEncoding.EncodeToString(sps) + "," + base64.StdEncoding.EncodeToString(pps))
	assert.Equal(t, "42e01f", p.ProfileLevelID)
	assert.Equal(t, 1, p.PacketizationMode)
	assert.True(t, p.LevelAsymmetry)
	assert.Equal(t, 8160, p.MaxFS)
	assert.Equal(t, 245000, p.MaxMBPS)
	assert.Equal(t, 2000, p.MaxBR)
	assert.Equal(t, [][]byte{sps, pps}, p.SPropParameterSets)
	assert.Equal(t, byte(0x1f), p.Level())
	assert.True(t, p.IsBaselineCompatible())

	def := parseH264Fmtp("")
	assert.Equal(t, "420010", def.ProfileLevelID, "RFC 6184 default")
	assert.Equal(t, 0, def.PacketizationMode)

	assert.False(t, parseH264Fmtp("profile-level-id=640028").IsBaselineCompatible(), "High")
	assert.True(t, parseH264Fmtp("profile-level-id=4d401f").IsBaselineCompatible(), "Main with constraint_set1 is Constrained Baseline")
}

func TestSelectH264(t *testing.T) {
	f, ok := selectH264([]h264Format{
		{pt: 97, params: H264Params{ProfileLevelID: "428016", PacketizationMode: 0}},
		{pt: 126, params: H264Params{ProfileLevelID: "428016", PacketizationMode: 1}},
	})
	require.True(t, ok)
	assert.Equal(t, uint8(126), f.pt, "mode 1 preferred over mode 0")

	f, ok = selectH264([]h264Format{
		{pt: 100, params: H264Params{ProfileLevelID: "640028", PacketizationMode: 1}},
		{pt: 101, params: H264Params{ProfileLevelID: "42e01f", PacketizationMode: 1}},
	})
	require.True(t, ok)
	assert.Equal(t, uint8(101), f.pt, "baseline-compatible preferred")

	_, ok = selectH264([]h264Format{{pt: 99, params: H264Params{PacketizationMode: 2}}})
	assert.False(t, ok, "interleaved mode is not supported")
}

func TestVideoAnswerCiscoOffer(t *testing.T) {
	m := newVideoTestPort(t, sdp.EncryptionNone)

	answerData, err := m.GenerateAnswer(crlfSDP(ciscoVideoOffer))
	require.NoError(t, err)
	ans := parseSDP(t, answerData)
	require.Len(t, ans.MediaDescriptions, 4, "RFC 3264: one answer m-line per offered m-line")

	audio, video, slides, bfcp := ans.MediaDescriptions[0], ans.MediaDescriptions[1], ans.MediaDescriptions[2], ans.MediaDescriptions[3]
	assert.Equal(t, "audio", audio.MediaName.Media)
	assert.NotZero(t, audio.MediaName.Port.Value)

	assert.Equal(t, "video", video.MediaName.Media)
	assert.Equal(t, m.video.Port(), video.MediaName.Port.Value)
	assert.Equal(t, []string{"126"}, video.MediaName.Formats, "mode 1 payload type chosen")
	assert.Equal(t, []string{"126 profile-level-id=428016;packetization-mode=1"}, attrValues(video, "fmtp"),
		"profile and level echoed as offered; peer's max-* receive caps are not echoed")
	assert.ElementsMatch(t, []string{"126 ccm fir", "126 nack pli", "126 ccm tmmbr"}, attrValues(video, "rtcp-fb"))
	assert.Empty(t, attrValues(video, "rtcp-mux"), "not offered, not answered")
	assert.Equal(t, []string{"main"}, attrValues(video, "content"))
	_, sendrecv := video.Attribute("sendrecv")
	assert.True(t, sendrecv)
	assert.Contains(t, string(answerData), "b=TIAS:1500000")

	assert.Equal(t, 0, slides.MediaName.Port.Value, "presentation stream rejected")
	assert.Equal(t, 0, bfcp.MediaName.Port.Value, "BFCP rejected")

	vp := m.Video()
	require.NotNil(t, vp)
	conf := vp.Config()
	assert.Equal(t, uint8(126), conf.PayloadType)
	assert.Equal(t, "127.0.0.1:5006", conf.Remote.String())
	assert.Equal(t, "127.0.0.1:5007", conf.RemoteRTCP.String(), "RTCP on port+1 without rtcp-mux")
	assert.True(t, conf.Feedback.FIR)
	assert.True(t, conf.Feedback.PLI)
	assert.Equal(t, uint64(6_000_000), conf.PeerBitrate)
	assert.Equal(t, 8160, conf.Params.MaxFS)
	assert.True(t, conf.PeerSends())
	assert.True(t, conf.PeerReceives())
}

func TestVideoAnswerSRTPAndRTCPMux(t *testing.T) {
	// Poly-style: SAVP video with SDES, rtcp-mux and explicit per-PT feedback.
	key := base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcd"))
	offer := `v=0
o=- 1 1 IN IP4 127.0.0.1
s=-
c=IN IP4 127.0.0.1
t=0 0
m=audio 5004 RTP/SAVP 0
a=rtpmap:0 PCMU/8000
a=crypto:1 AES_CM_128_HMAC_SHA1_80 inline:` + key + `
m=video 5010 RTP/SAVP 109
a=rtpmap:109 H264/90000
a=fmtp:109 profile-level-id=42e01f;packetization-mode=1
a=rtcp-fb:109 nack pli
a=rtcp-mux
a=crypto:1 AES_CM_128_HMAC_SHA1_80 inline:` + key + `
a=sendonly
`
	m := newVideoTestPort(t, sdp.EncryptionRequire)
	answerData, err := m.GenerateAnswer(crlfSDP(offer))
	require.NoError(t, err)
	ans := parseSDP(t, answerData)
	require.Len(t, ans.MediaDescriptions, 2)
	video := ans.MediaDescriptions[1]
	assert.Equal(t, []string{"RTP", "SAVP"}, video.MediaName.Protos)
	assert.NotZero(t, video.MediaName.Port.Value)
	assert.Len(t, attrValues(video, "crypto"), 1)
	_, mux := video.Attribute("rtcp-mux")
	assert.True(t, mux)
	_, recvonly := video.Attribute("recvonly")
	assert.True(t, recvonly, "peer sendonly -> we answer recvonly")
	assert.Equal(t, []string{"109 nack pli"}, attrValues(video, "rtcp-fb"))

	conf := m.Video().Config()
	require.NotNil(t, conf.Crypto)
	assert.True(t, conf.RTCPMux)
	assert.Equal(t, conf.Remote, conf.RemoteRTCP)
	assert.True(t, conf.PeerSends())
	assert.False(t, conf.PeerReceives())
}

func TestVideoRejected(t *testing.T) {
	cases := []struct {
		name  string
		enc   sdp.Encryption
		video string
	}{
		{"VP8 only", sdp.EncryptionNone, "m=video 5006 RTP/AVP 100\r\na=rtpmap:100 VP8/90000\r\n"},
		{"interleaved H.264 only", sdp.EncryptionNone, "m=video 5006 RTP/AVP 100\r\na=rtpmap:100 H264/90000\r\na=fmtp:100 packetization-mode=2\r\n"},
		{"SAVP without crypto", sdp.EncryptionNone, "m=video 5006 RTP/SAVP 100\r\na=rtpmap:100 H264/90000\r\n"},
		{"plain RTP when SRTP is required", sdp.EncryptionRequire, "m=video 5006 RTP/AVP 100\r\na=rtpmap:100 H264/90000\r\n"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			m := newVideoTestPort(t, c.enc)
			audio := "m=audio 5004 RTP/AVP 0\r\na=rtpmap:0 PCMU/8000\r\n"
			if c.enc == sdp.EncryptionRequire {
				key := base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcd"))
				audio = "m=audio 5004 RTP/SAVP 0\r\na=rtpmap:0 PCMU/8000\r\na=crypto:1 AES_CM_128_HMAC_SHA1_80 inline:" + key + "\r\n"
			}
			offer := "v=0\r\no=- 1 1 IN IP4 127.0.0.1\r\ns=-\r\nc=IN IP4 127.0.0.1\r\nt=0 0\r\n" + audio + c.video
			answerData, err := m.GenerateAnswer([]byte(offer))
			require.NoError(t, err, "audio still connects")
			ans := parseSDP(t, answerData)
			require.Len(t, ans.MediaDescriptions, 2)
			assert.Equal(t, 0, ans.MediaDescriptions[1].MediaName.Port.Value)
			assert.Nil(t, m.Video())
		})
	}
}

func TestVideoDisabledKeepsAudioOnlySDP(t *testing.T) {
	m := newTestPort(t, logger.NewTestLogger(t), newTestConn(1), &MediaOptions{IP: newIP("127.0.0.1")}, RoomSampleRate)
	offer, err := m.GenerateOffer()
	require.NoError(t, err)
	assert.NotContains(t, string(offer), "m=video")
	assert.Nil(t, m.Video())

	m2 := newTestPort(t, logger.NewTestLogger(t), newTestConn(2), &MediaOptions{IP: newIP("127.0.0.1")}, RoomSampleRate)
	answer, err := m2.GenerateAnswer(crlfSDP(ciscoVideoOffer))
	require.NoError(t, err)
	assert.Contains(t, string(answer), "m=video 0 RTP/AVP 97 126")
	assert.Nil(t, m2.Video())
}

func TestVideoOffer(t *testing.T) {
	m := newVideoTestPort(t, sdp.EncryptionAllow)
	offerData, err := m.GenerateOffer()
	require.NoError(t, err)
	offer := parseSDP(t, offerData)
	require.Len(t, offer.MediaDescriptions, 2)
	video := offer.MediaDescriptions[1]
	assert.Equal(t, "video", video.MediaName.Media)
	assert.Equal(t, []string{"RTP", "SAVP"}, video.MediaName.Protos)
	assert.Equal(t, []string{"96", "97"}, video.MediaName.Formats)
	assert.Equal(t, 0, m.video.Port()%2, "even RTP port")
	fmtps := attrValues(video, "fmtp")
	require.Len(t, fmtps, 2)
	assert.Contains(t, fmtps[0], "packetization-mode=1")
	assert.Contains(t, fmtps[0], "profile-level-id=42e01f")
	assert.Contains(t, fmtps[1], "packetization-mode=0")
	assert.Contains(t, attrValues(video, "rtcp-fb"), "96 ccm fir")
	_, mux := video.Attribute("rtcp-mux")
	assert.True(t, mux)
	assert.NotEmpty(t, attrValues(video, "crypto"))
	assert.Contains(t, string(offerData), "b=TIAS:1500000")
}

func TestH264PassthroughInjectsParameterSets(t *testing.T) {
	sps := []byte{0x67, 0x42, 0xe0, 0x1f, 0xaa}
	pps := []byte{0x68, 0xce, 0x3c, 0x80}
	idr := []byte{0x65, 0x88, 0x84}
	pslice := []byte{0x41, 0x9a}

	p := newH264Passthrough([][]byte{sps, pps}) // from sprop-parameter-sets
	hdr := func(seq uint16, ts uint32) *rtp.Header {
		return &rtp.Header{Version: 2, SequenceNumber: seq, Timestamp: ts, Marker: true}
	}

	// IDR without in-band parameter sets: STAP-A(SPS, PPS) is injected first.
	out := p.process(hdr(100, 3000), idr, nil)
	require.Len(t, out, 2)
	assert.Equal(t, uint16(100), out[0].SequenceNumber)
	assert.False(t, out[0].Marker)
	assert.Equal(t, uint32(3000), out[0].Timestamp)
	info := inspectH264(out[0].Payload)
	assert.Equal(t, sps, info.sps)
	assert.Equal(t, pps, info.pps)
	assert.Equal(t, uint16(101), out[1].SequenceNumber, "later packets shift by one")
	assert.Equal(t, idr, out[1].Payload)

	out = p.process(hdr(101, 6000), pslice, out)
	require.Len(t, out, 1)
	assert.Equal(t, uint16(102), out[0].SequenceNumber)

	// The endpoint sends SPS/PPS in-band before the next IDR: nothing injected.
	out = p.process(hdr(102, 9000), sps, out)
	require.Len(t, out, 1)
	out = p.process(hdr(103, 9000), pps, out)
	require.Len(t, out, 1)
	out = p.process(hdr(104, 9000), idr, out)
	require.Len(t, out, 1)
	assert.Equal(t, uint16(105), out[0].SequenceNumber)

	// FU-A start of an IDR without parameter sets in the access unit: injected again.
	fuStart := []byte{0x7c, 0x80 | nalIDR, 0x01}
	out = p.process(hdr(105, 12000), fuStart, out)
	require.Len(t, out, 2)
	assert.Equal(t, uint16(106), out[0].SequenceNumber)
	assert.Equal(t, uint16(107), out[1].SequenceNumber)
	// FU-A continuation is not an IDR start.
	fuMid := []byte{0x7c, nalIDR, 0x02}
	out = p.process(hdr(106, 12000), fuMid, out)
	require.Len(t, out, 1)
}

func TestH264PassthroughWithoutParameterSets(t *testing.T) {
	p := newH264Passthrough(nil)
	out := p.process(&rtp.Header{SequenceNumber: 1}, []byte{0x65, 0x01}, nil)
	require.Len(t, out, 1, "nothing to inject before SPS/PPS are known")
	assert.Equal(t, uint16(1), out[0].SequenceNumber)
}

func TestVideoOptionsFromConfig(t *testing.T) {
	conf := &config.Config{}
	assert.Nil(t, videoOptions(conf, nil), "off by default")
	assert.NotNil(t, videoOptions(conf, map[string]string{videoFeatureFlag: "true"}))
	conf.Video.Enabled = true
	conf.Video.MaxBitrateKbps = 900
	o := videoOptions(conf, nil)
	require.NotNil(t, o)
	assert.Equal(t, 900, o.MaxBitrateKbps)
	assert.Nil(t, videoOptions(conf, map[string]string{videoFeatureFlag: "false"}), "flag turns it off per call")

	for layout, want := range map[string]VideoLayout{"": VideoLayoutAuto, "speaker": VideoLayoutSpeaker, "grid": VideoLayoutGrid, "auto": VideoLayoutAuto, "mosaic": VideoLayoutSpeaker} {
		conf.Video.Layout = layout
		assert.Equal(t, want, videoOptions(conf, nil).Layout, layout)
	}
}

type recordingVideoWriter struct {
	mu   sync.Mutex
	pkts []rtp.Packet
}

func (w *recordingVideoWriter) WriteRTP(p *rtp.Packet) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	c := rtp.Packet{Header: p.Header, Payload: append([]byte(nil), p.Payload...)}
	w.pkts = append(w.pkts, c)
	return nil
}

func (w *recordingVideoWriter) Close() error { return nil }

func (w *recordingVideoWriter) packets() []rtp.Packet {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]rtp.Packet(nil), w.pkts...)
}

// TestVideoLoopback negotiates video between two media ports over real UDP sockets,
// then checks RTP forwarding in both directions and keyframe requests over RTCP.
func TestVideoLoopback(t *testing.T) {
	cases := []struct {
		name string
		enc  sdp.Encryption
		mux  bool
	}{
		{"RTP rtcp-mux", sdp.EncryptionNone, true},
		{"SRTP rtcp-mux", sdp.EncryptionRequire, true},
		{"RTP separate RTCP port", sdp.EncryptionNone, false},
		{"SRTP separate RTCP port", sdp.EncryptionRequire, false},
	}
	for _, c := range cases {
		enc := c.enc
		t.Run(c.name, func(t *testing.T) {
			a := newTestPort(t, logger.NewTestLogger(t), newTestConn(1), &MediaOptions{
				IP: newIP("127.0.0.1"), Encryption: enc, Video: &VideoOptions{KeyframeMinInterval: time.Millisecond},
			}, RoomSampleRate)
			b := newTestPort(t, logger.NewTestLogger(t), newTestConn(2), &MediaOptions{
				IP: newIP("127.0.0.1"), Encryption: enc, Video: &VideoOptions{KeyframeMinInterval: time.Millisecond},
			}, RoomSampleRate)

			offer, err := a.GenerateOffer()
			require.NoError(t, err)
			if !c.mux {
				// Like Cisco CE: no rtcp-mux, RTCP on RTP port + 1.
				offer = []byte(strings.ReplaceAll(string(offer), "a=rtcp-mux\r\n", ""))
			}
			answer, err := b.GenerateAnswer(offer)
			require.NoError(t, err)
			require.NoError(t, a.ProcessAnswer(answer))

			va, vb := a.Video(), b.Video()
			require.NotNil(t, va)
			require.NotNil(t, vb)
			assert.Equal(t, c.mux, va.Config().RTCPMux)
			assert.Equal(t, c.mux, vb.Config().RTCPMux)
			assert.Equal(t, enc != sdp.EncryptionNone, va.Config().Crypto != nil)

			// The answerer's local SDP for re-INVITE replies keeps both m-lines.
			local, err := a.GetLocalSDP()
			require.NoError(t, err)
			assert.Len(t, parseSDP(t, local).MediaDescriptions, 2)

			var keyframes sync.WaitGroup
			keyframes.Add(1)
			var once sync.Once
			va.OnKeyframeRequest(func() { once.Do(keyframes.Done) })

			sink := &recordingVideoWriter{}
			vb.WriteInboundVideoTo(sink)

			sps := []byte{0x67, 0x42, 0xe0, 0x1f}
			pps := []byte{0x68, 0xce, 0x3c, 0x80}
			idr := make([]byte, 900)
			idr[0] = 0x65
			stap := (&h264Passthrough{sps: sps, pps: pps}).stapA()

			// a sends (LiveKit -> SIP direction from a's point of view); b receives.
			require.Eventually(t, func() bool {
				_ = va.WriteRTP(&rtp.Header{Version: 2, SequenceNumber: 1, Timestamp: 90000}, stap)
				_ = va.WriteRTP(&rtp.Header{Version: 2, SequenceNumber: 2, Timestamp: 90000, Marker: true}, idr)
				return len(sink.packets()) >= 2
			}, 3*time.Second, 50*time.Millisecond)

			pkts := sink.packets()
			assert.Equal(t, stap, pkts[0].Payload)
			assert.Equal(t, idr, pkts[1].Payload)
			assert.Equal(t, va.Config().PayloadType, pkts[1].PayloadType)

			// b asks a for a keyframe over RTCP (FIR or PLI); a's handler fires.
			done := make(chan struct{})
			go func() { keyframes.Wait(); close(done) }()
			require.Eventually(t, func() bool {
				vb.RequestKeyframe()
				select {
				case <-done:
					return true
				default:
					return false
				}
			}, 3*time.Second, 20*time.Millisecond)
		})
	}
}
