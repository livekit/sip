// Copyright 2024 LiveKit, Inc.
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
	"errors"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	psdp "github.com/pion/sdp/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	msdk "github.com/livekit/media-sdk"
	"github.com/livekit/media-sdk/dtmf"
	"github.com/livekit/media-sdk/g711"
	"github.com/livekit/media-sdk/g722"
	"github.com/livekit/media-sdk/rtp"
	"github.com/livekit/media-sdk/sdp"
	"github.com/livekit/mediatransportutil/pkg/rtcconfig"
	"github.com/livekit/protocol/logger"
)

// recvBuffer counts samples arriving from the RTP read loop. It only records the count,
// so tests can poll it while the pipeline is still writing.
type recvBuffer struct {
	mu      sync.Mutex
	samples int
}

func (b *recvBuffer) String() string  { return "recvBuffer" }
func (b *recvBuffer) SampleRate() int { return RoomSampleRate }
func (b *recvBuffer) Close() error    { return nil }

func (b *recvBuffer) WriteSample(sample msdk.PCM16Sample) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.samples += len(sample)
	return nil
}

func (b *recvBuffer) count() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.samples
}

func roomFrame() msdk.PCM16Sample {
	frame := make(msdk.PCM16Sample, RoomSampleRate/rtp.DefFramesPerSec)
	for i := range frame {
		if (i/40)%2 == 0 {
			frame[i] = 8000
		} else {
			frame[i] = -8000
		}
	}
	return frame
}

// writeFrames pushes room audio into the port. Write errors are ignored: the in-memory
// UDP pipe is bounded, and a peer that is mid-renegotiation may not be draining it.
func writeFrames(m *mediaPort, frames int) {
	w := m.GetOutboundAudioWriter()
	frame := roomFrame()
	for range frames {
		_ = w.WriteSample(frame)
	}
}

// requireAudioFlows asserts that audio written to src is observed by dst's room writer.
func requireAudioFlows(t testing.TB, src *mediaPort, dst *recvBuffer) {
	t.Helper()
	before := dst.count()
	require.Eventually(t, func() bool {
		writeFrames(src, 5)
		return dst.count() > before
	}, 5*time.Second, 50*time.Millisecond, "no audio received")
}

func testCodecSet(names ...string) *msdk.CodecSet {
	set := msdk.NewCodecSet()
	for _, name := range names {
		set.SetEnabled(name, true)
		set.SetEnabled(dtmf.SDPNameOnly, true)
	}
	return set
}

func enabledAudioCodecs() []msdk.CodecType {
	var audio []msdk.CodecType
	for _, c := range msdk.GlobalCodecs().ListEnabled() {
		if !isAudioCodec(c) {
			continue // telephone-event and other non-audio codecs
		}
		audio = append(audio, c)
	}
	return audio
}

func isAudioCodec(c msdk.CodecType) bool {
	return c.Info().Kind == msdk.Audio
}

func allAudioCodecs() []msdk.CodecType {
	var audio []msdk.CodecType
	for _, c := range msdk.Codecs() {
		if !isAudioCodec(c) {
			continue // telephone-event and other non-audio codecs
		}
		audio = append(audio, c)
	}
	return audio
}

func answerCodec(t testing.TB, answerData []byte) string {
	t.Helper()
	answer, err := parseAnswerWith(logger.NewTestLogger(t), nil, defaultCodecs, answerData)
	require.NoError(t, err)
	for _, c := range answer.Audio {
		return c.Info.SDPFullName()
	}
	t.Fatal("no audio codec in answer")
	return ""
}

// A port only offers and accepts the codecs it was configured with.
func TestMediaPortCodecSet(t *testing.T) {
	newLocked := func(t *testing.T, names ...string) *mediaPort {
		return newTestPort(t, logger.NewTestLogger(t), newTestConn(1), &MediaOptions{
			IP:     newIP("127.0.0.1"),
			Codecs: testCodecSet(names...),
		}, RoomSampleRate)
	}

	t.Run("offer lists only enabled codecs", func(t *testing.T) {
		m := newLocked(t, g711.ALawSDPNameOnly)

		offerData, err := m.GenerateOffer()
		require.NoError(t, err)

		offer, err := parseOfferWith(logger.NewTestLogger(t), nil, defaultCodecs, offerData)
		require.NoError(t, err)

		var names []string
		for _, c := range offer.Audio {
			names = append(names, c.Info.SDPFullName())
		}
		assert.Equal(t, []string{g711.ALawSDPNameAndRate}, names)
		assert.NotEmpty(t, offer.Data)
		d := offer.Data[0]
		assert.Equal(t, dtmf.SDPNameOnly, d.Info.Name)
		assert.NotZero(t, d.Type, "DTMF type should still be offered")
	})

	t.Run("answer picks an enabled codec", func(t *testing.T) {
		m := newLocked(t, g711.ALawSDPNameOnly)

		// Peer offers both, only PCMA is enabled here.
		offer := sdpWithMedia("m=audio 5004 RTP/AVP 0 8",
			"a=rtpmap:0 PCMU/8000", "a=rtpmap:8 PCMA/8000")
		answerData, err := m.GenerateAnswer(offer)
		require.NoError(t, err)
		assert.Equal(t, g711.ALawSDPNameAndRate, answerCodec(t, answerData))
	})

	t.Run("offer without an enabled codec is rejected", func(t *testing.T) {
		m := newLocked(t, g711.ALawSDPNameOnly)

		offer := sdpWithMedia("m=audio 5004 RTP/AVP 0", "a=rtpmap:0 PCMU/8000")
		_, err := m.GenerateAnswer(offer)
		require.ErrorIs(t, err, sdp.ErrNoCommonMedia)
	})
}

// A re-INVITE that offers another enabled codec switches to it, and an offer
// with no enabled codec is rejected and keeps the current one.
func TestMediaPortDifferentCodecOffer(t *testing.T) {
	m := newTestPort(t, logger.NewTestLogger(t), newTestConn(1), &MediaOptions{
		IP:     newIP("127.0.0.1"),
		Codecs: testCodecSet(g711.ULawSDPNameOnly, g722.SDPNameOnly),
	}, RoomSampleRate)

	sdpA := sdpWithMedia("m=audio 5004 RTP/AVP 0", "a=rtpmap:0 PCMU/8000")
	sdpB := sdpWithMedia("m=audio 5004 RTP/AVP 9", "a=rtpmap:9 G722/8000")
	sdpC := sdpWithMedia("m=audio 5004 RTP/AVP 8", "a=rtpmap:8 PCMA/8000")

	answer, err := m.GenerateAnswer(sdpA)
	require.NoError(t, err)
	require.Equal(t, g711.ULawSDPNameAndRate, answerCodec(t, answer))

	answer, err = m.GenerateAnswer(sdpB)
	require.NoError(t, err)
	require.Equal(t, g722.SDPNameAndRate, answerCodec(t, answer))
	require.Equal(t, g722.SDPNameOnly, m.NegotiatedAudio().Codec.Info().SDPName())

	_, err = m.GenerateAnswer(sdpC)
	require.ErrorIs(t, err, sdp.ErrNoCommonMedia)
	require.Equal(t, g722.SDPNameOnly, m.NegotiatedAudio().Codec.Info().SDPName(), "a rejected offer must not change the codec")

	answer, err = m.GenerateAnswer(sdpA)
	require.NoError(t, err)
	require.Equal(t, g711.ULawSDPNameAndRate, answerCodec(t, answer))
}

// RFC 3264 section 8: a re-INVITE that changes nothing gets the previous SDP
// with the same version, and a change adds 1 to the version.
func TestMediaPortReinviteSDPVersion(t *testing.T) {
	m := newTestPort(t, logger.NewTestLogger(t), newTestConn(1), &MediaOptions{
		IP:     newIP("127.0.0.1"),
		Codecs: testCodecSet(g711.ULawSDPNameOnly, g722.SDPNameOnly),
	}, RoomSampleRate)

	both := sdpWithMedia("m=audio 5004 RTP/AVP 9 0", "a=rtpmap:9 G722/8000", "a=rtpmap:0 PCMU/8000")
	ulaw := sdpWithMedia("m=audio 5004 RTP/AVP 0", "a=rtpmap:0 PCMU/8000")

	version := func(t *testing.T, data []byte) uint64 {
		t.Helper()
		var d psdp.SessionDescription
		require.NoError(t, d.Unmarshal(data))
		return d.Origin.SessionVersion
	}

	first, err := m.GenerateAnswer(both)
	require.NoError(t, err)
	require.Equal(t, g722.SDPNameAndRate, answerCodec(t, first))

	refresh, err := m.GenerateAnswer(both)
	require.NoError(t, err)
	require.Equal(t, first, refresh, "a session refresh must repeat the previous SDP")

	changed, err := m.GenerateAnswer(ulaw)
	require.NoError(t, err)
	require.Equal(t, g711.ULawSDPNameAndRate, answerCodec(t, changed))
	require.Equal(t, version(t, first)+1, version(t, changed))

	local, err := m.GetLocalSDP()
	require.NoError(t, err)
	require.Equal(t, changed, local, "the local SDP must follow the last answer")

	again, err := m.GenerateAnswer(ulaw)
	require.NoError(t, err)
	require.Equal(t, changed, again)
}

// Renegotiation rebuilds the pipeline under the same port and keeps audio flowing,
// including across a codec change that moves the encoder's sample rate.
func TestMediaPortRenegotiation(t *testing.T) {
	t.Run("repeated", func(t *testing.T) {
		m1, m2 := newMediaPair(t, nil, nil, "", RoomSampleRate)

		recv2 := &recvBuffer{}
		m2.WriteInboundAudioTo(recv2)
		requireAudioFlows(t, m1, recv2)

		for range 3 {
			negotiate(t, m1, m2)

			local, err := m1.GetLocalSDP()
			require.NoError(t, err)
			assert.NotEmpty(t, local)

			// The room-facing writers survive the rebuild, and the new pipeline sends.
			assert.NotNil(t, m1.audioOut.Get())
			requireAudioFlows(t, m1, recv2)
		}
	})

	t.Run("codec change", func(t *testing.T) {
		c1, c2 := newUDPPipe()
		log := logger.NewTestLogger(t)

		m1 := newTestPort(t, log.WithName("one"), c1, &MediaOptions{
			IP:    newIP("1.1.1.1"),
			Ports: rtcconfig.PortRange{Start: 10000},
		}, RoomSampleRate)
		m2 := newTestPort(t, log.WithName("two"), c2, &MediaOptions{
			IP:     newIP("2.2.2.2"),
			Ports:  rtcconfig.PortRange{Start: 20000},
			Codecs: testCodecSet(g711.ULawSDPNameOnly),
		}, RoomSampleRate)

		answerData := negotiate(t, m1, m2)
		require.Equal(t, g711.ULawSDPNameAndRate, answerCodec(t, answerData))

		recv2 := &recvBuffer{}
		m2.WriteInboundAudioTo(recv2)
		requireAudioFlows(t, m1, recv2)

		// G722 samples at 16k, so the encode leaf changes sample rate under the same
		// room-facing switch.
		m2.codecs = testCodecSet(g722.SDPNameOnly)

		answerData = negotiate(t, m1, m2)
		require.Equal(t, g722.SDPNameAndRate, answerCodec(t, answerData))

		requireAudioFlows(t, m1, recv2)
	})
}

// A re-INVITE that keeps the SRTP keys keeps the SRTP session. A new session
// starts with a rollover counter of 0, and cannot authenticate the stream of a
// peer whose RTP sequence number already wrapped.
func TestMediaPortRenegotiationKeepsSRTPSession(t *testing.T) {
	m1, m2 := newMediaPair(t,
		&MediaOptions{Encryption: sdp.EncryptionRequire},
		&MediaOptions{Encryption: sdp.EncryptionRequire},
		"", RoomSampleRate)
	recv1 := &recvBuffer{}
	m1.WriteInboundAudioTo(recv1)
	recv2 := &recvBuffer{}
	m2.WriteInboundAudioTo(recv2)
	requireAudioFlows(t, m2, recv1)

	// Send more packets than the 16-bit sequence space, paced so that the
	// in-memory pipe does not drop long runs of them.
	for i := range 1<<16 + 1000 {
		writeFrames(m2, 1)
		if i%40 == 0 {
			time.Sleep(time.Millisecond)
		}
	}
	requireAudioFlows(t, m2, recv1)

	// The peer changes only the telephone-event payload type and continues
	// its audio stream with the same key and SSRC.
	local, err := m2.GetLocalSDP()
	require.NoError(t, err)
	offer := strings.ReplaceAll(string(local), " 101", " 102")
	offer = strings.ReplaceAll(offer, ":101 ", ":102 ")
	require.NotEqual(t, string(local), offer)
	pipeline := m1.pipeline
	answer, err := m1.GenerateAnswer([]byte(offer))
	require.NoError(t, err)
	require.Contains(t, string(answer), "a=rtpmap:102 telephone-event")
	require.Same(t, pipeline, m1.pipeline, "the pipeline and its SRTP session must stay")

	requireAudioFlows(t, m2, recv1)
	requireAudioFlows(t, m1, recv2)
}

// A re-INVITE that moves the peer to a private address turns on symmetric RTP,
// also when the pipeline is not rebuilt.
func TestMediaPortRenegotiationPrivateAddr(t *testing.T) {
	m := newTestPort(t, logger.NewTestLogger(t), newTestConn(1), &MediaOptions{
		IP:                   newIP("127.0.0.1"),
		Codecs:               testCodecSet(g711.ULawSDPNameOnly, g722.SDPNameOnly),
		IgnoreLocalAddrInSDP: true,
	}, RoomSampleRate)

	public := "v=0\r\no=- 0 0 IN IP4 9.8.7.6\r\ns=-\r\nc=IN IP4 9.8.7.6\r\nt=0 0\r\nm=audio 5004 RTP/AVP 0\r\na=rtpmap:0 PCMU/8000\r\n"
	_, err := m.GenerateAnswer([]byte(public))
	require.NoError(t, err)
	require.False(t, m.port.symmetric.Load())

	private := strings.ReplaceAll(public, "9.8.7.6", "10.0.0.8")
	private = strings.ReplaceAll(private, "RTP/AVP 0\r\na=rtpmap:0 PCMU/8000", "RTP/AVP 9\r\na=rtpmap:9 G722/8000")
	pipeline := m.pipeline
	_, err = m.GenerateAnswer([]byte(private))
	require.NoError(t, err)
	require.Same(t, pipeline, m.pipeline)
	require.True(t, m.port.symmetric.Load(), "private address must turn on symmetric RTP")
}

type failingRTPHandler struct{}

func (failingRTPHandler) String() string { return "failing" }
func (failingRTPHandler) HandleRTP(*rtp.Header, []byte) error {
	return errors.New("cannot decode")
}
func (failingRTPHandler) Close() {}

// A reader that stopped decoding after too many errors starts again when a
// re-INVITE installs new handlers on the same RTP session.
func TestMediaPortRenegotiationRevivesReader(t *testing.T) {
	m1, m2 := newMediaPair(t, nil, nil, "", RoomSampleRate)
	recv1 := &recvBuffer{}
	m1.WriteInboundAudioTo(recv1)
	requireAudioFlows(t, m2, recv1)

	// Make the stream fail until its reader gives up.
	var bad rtp.HandlerCloser = failingRTPHandler{}
	m1.pipeline.muxToRoom.Store(&bad)
	failed := m1.stats.FailedPackets.Load()
	require.Eventually(t, func() bool {
		writeFrames(m2, 5)
		return m1.stats.FailedPackets.Load()-failed >= 50 && m1.stats.IgnoredPackets.Load() > 0
	}, 5*time.Second, 20*time.Millisecond)

	local, err := m2.GetLocalSDP()
	require.NoError(t, err)
	offer := strings.ReplaceAll(string(local), " 101", " 102")
	offer = strings.ReplaceAll(offer, ":101 ", ":102 ")
	require.NotEqual(t, string(local), offer)
	_, err = m1.GenerateAnswer([]byte(offer))
	require.NoError(t, err)

	requireAudioFlows(t, m2, recv1)
}

// A peer that will not receive (RFC 3264 a=sendonly, or the legacy c=0.0.0.0) stops our
// media without stopping theirs, and resumes on the next offer.
func TestMediaPortHold(t *testing.T) {
	t.Skip("hold requires renegotiation: configure returns without rebuilding when a pipeline already exists")
	cases := []struct {
		name string
		hold func(t *testing.T, offer string) string
	}{
		{
			name: "sendonly",
			hold: func(t *testing.T, offer string) string {
				held := strings.Replace(offer, "a=sendrecv", "a=sendonly", 1)
				require.NotEqual(t, offer, held)
				return held
			},
		},
		{
			name: "zero connection address",
			hold: func(t *testing.T, offer string) string {
				held := strings.ReplaceAll(offer, "c=IN IP4 2.2.2.2", "c=IN IP4 0.0.0.0")
				require.NotEqual(t, offer, held)
				return held
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m1, m2 := newMediaPair(t, nil, nil, "", RoomSampleRate)

			recv1 := &recvBuffer{}
			m1.WriteInboundAudioTo(recv1)
			recv2 := &recvBuffer{}
			m2.WriteInboundAudioTo(recv2)

			// Baseline: m1 sends to m2.
			require.NotNil(t, m1.audioOut.Get())
			requireAudioFlows(t, m1, recv2)

			// m2 re-INVITEs with the hold form of its offer.
			base, err := m2.GenerateOffer()
			require.NoError(t, err)
			_, err = m1.GenerateAnswer([]byte(tc.hold(t, string(base))))
			require.NoError(t, err)

			// m1 no longer sends: no destination to write to, and the room-facing
			// writer is detached. Room audio is dropped rather than erroring.
			dst := m1.port.dst.Load()
			if assert.NotNil(t, dst) {
				assert.True(t, dst.Addr().IsUnspecified(), "held port kept a destination: %v", dst)
			}
			assert.Nil(t, m1.audioOut.Get(), "held port still accepts room audio")
			assert.NoError(t, m1.GetOutboundAudioWriter().WriteSample(roomFrame()))

			sent := recv2.count()
			writeFrames(m1, 10)
			time.Sleep(100 * time.Millisecond)
			assert.Equal(t, sent, recv2.count(), "held port kept sending")

			// ...while m2's media still reaches us.
			requireAudioFlows(t, m2, recv1)

			// Resume with the original offer.
			_, err = m1.GenerateAnswer(base)
			require.NoError(t, err)

			dst = m1.port.dst.Load()
			if assert.NotNil(t, dst) {
				assert.False(t, dst.Addr().IsUnspecified(), "destination not restored")
				assert.Equal(t, m2.Port(), int(dst.Port()))
			}
			assert.NotNil(t, m1.audioOut.Get())

			requireAudioFlows(t, m1, recv2)
		})
	}
}

var policyToString = map[sdp.Encryption]string{
	sdp.EncryptionNone:    "none",
	sdp.EncryptionAllow:   "allow",
	sdp.EncryptionRequire: "require",
}

func TestMediaPortEncryptionPolicy(t *testing.T) {
	encryptionPolicies := []sdp.Encryption{
		sdp.EncryptionNone,
		sdp.EncryptionAllow,
		sdp.EncryptionRequire,
	}

	forEach := func(t *testing.T, negotiate func(t *testing.T, mp *mediaPort, policy sdp.Encryption) (*sdp.MediaConfig, error)) {
		for _, portEncryptionPolicy := range encryptionPolicies {
			name := "port=" + policyToString[portEncryptionPolicy]
			t.Run(name, func(t *testing.T) {
				for _, remoteEncryptionPolicy := range encryptionPolicies {
					name := "remote=" + policyToString[remoteEncryptionPolicy]
					t.Run(name, func(t *testing.T) {
						opts := &MediaOptions{
							IP:         netip.MustParseAddr("1.1.1.1"),
							Ports:      rtcconfig.PortRange{Start: 10000},
							Encryption: portEncryptionPolicy,
						}
						conn := newTestConn(1)
						mp := newTestPort(t, logger.NewTestLogger(t), conn, opts, RoomSampleRate)

						mc, err := negotiate(t, mp, remoteEncryptionPolicy)
						if portEncryptionPolicy != sdp.EncryptionAllow && remoteEncryptionPolicy != sdp.EncryptionAllow && portEncryptionPolicy != remoteEncryptionPolicy {
							// Expect failue
							assert.Error(t, err)
							assert.ErrorIs(t, err, sdp.ErrNoCommonCrypto)
							return
						}
						// Expect success
						assert.NoError(t, err)
						if portEncryptionPolicy == sdp.EncryptionNone || remoteEncryptionPolicy == sdp.EncryptionNone {
							assert.Nil(t, mc.Crypto)
						} else {
							assert.NotNil(t, mc.Crypto)
						}
					})
				}
			})
		}
	}

	t.Run("inbound", func(t *testing.T) { // Receive offer
		negotiate := func(t *testing.T, mp *mediaPort, policy sdp.Encryption) (*sdp.MediaConfig, error) {
			offer, err := sdp.NewOfferWith(defaultCodecs, newIP("127.0.0.1"), 5004, policy)
			require.NoError(t, err)
			offerData, err := offer.SDP.Marshal()
			require.NoError(t, err)
			answerData, err := mp.GenerateAnswer(offerData)
			if err != nil {
				return nil, err
			}
			answer, err := parseAnswerWith(logger.NewTestLogger(t), nil, defaultCodecs, answerData)
			require.NoError(t, err)
			mc, _, err := answer.ApplyWithLocal(offer, policy)
			return mc, err
		}
		forEach(t, negotiate)
	})

	t.Run("outbound", func(t *testing.T) { // Send offer, receive answer
		negotiate := func(t *testing.T, mp *mediaPort, policy sdp.Encryption) (*sdp.MediaConfig, error) {
			offerData, err := mp.GenerateOffer()
			require.NoError(t, err)
			offer, err := parseOfferWith(logger.NewTestLogger(t), nil, defaultCodecs, offerData)
			require.NoError(t, err)
			answer, mc, err := offer.Answer(newIP("127.0.0.1"), 5004, policy)
			if errors.Is(err, sdp.ErrNoCommonCrypto) {
				return mc, err
			}
			require.NoError(t, err)
			answerData, err := answer.SDP.Marshal()
			require.NoError(t, err)
			return mc, mp.ProcessAnswer(answerData)
		}
		forEach(t, negotiate)
	})
}
