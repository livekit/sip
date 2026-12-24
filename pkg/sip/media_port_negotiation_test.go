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
	"bytes"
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

// A re-INVITE that changes the codec gets a new answer: the same o= session ID,
// one version higher. One that changes nothing gets the last answer unchanged.
func TestMediaPortReinviteCodecChange(t *testing.T) {
	m := newTestPort(t, logger.NewTestLogger(t), newTestConn(1), &MediaOptions{
		IP:     newIP("127.0.0.1"),
		Codecs: testCodecSet(g711.ULawSDPNameOnly, g722.SDPNameOnly),
	}, RoomSampleRate)

	sdpA := sdpWithMedia("m=audio 5004 RTP/AVP 0", "a=rtpmap:0 PCMU/8000")
	sdpB := sdpWithMedia("m=audio 5004 RTP/AVP 9", "a=rtpmap:9 G722/8000")
	origin := func(answer []byte) psdp.Origin {
		var d psdp.SessionDescription
		require.NoError(t, d.Unmarshal(answer))
		return d.Origin
	}

	answerA, err := m.GenerateAnswer(sdpA)
	require.NoError(t, err)
	require.Equal(t, g711.ULawSDPNameAndRate, answerCodec(t, answerA))
	first := origin(answerA)
	pipeline := m.pipeline

	// The same offer again, as in a session refresh.
	again, err := m.GenerateAnswer(sdpA)
	require.NoError(t, err)
	require.Equal(t, answerA, again)
	require.Same(t, pipeline, m.pipeline, "an unchanged offer must not rebuild the pipeline")

	// Only G722: renegotiate.
	answerB, err := m.GenerateAnswer(sdpB)
	require.NoError(t, err)
	require.Equal(t, g722.SDPNameAndRate, answerCodec(t, answerB))
	require.Equal(t, g722.SDPNameAndRate, m.NegotiatedAudio().Info.SDPFullName())
	require.NotSame(t, pipeline, m.pipeline, "a codec change must rebuild the pipeline")
	require.Equal(t, first.SessionID, origin(answerB).SessionID)
	require.Equal(t, first.SessionVersion+1, origin(answerB).SessionVersion)
	local, err := m.GetLocalSDP()
	require.NoError(t, err)
	require.Equal(t, answerB, local)

	// And back.
	answerA, err = m.GenerateAnswer(sdpA)
	require.NoError(t, err)
	require.Equal(t, g711.ULawSDPNameAndRate, answerCodec(t, answerA))
	require.Equal(t, first.SessionID, origin(answerA).SessionID)
	require.Equal(t, first.SessionVersion+2, origin(answerA).SessionVersion)

	// An offer with no common codec is rejected, and the session stays as it was.
	_, err = m.GenerateAnswer(sdpWithMedia("m=audio 5004 RTP/AVP 8", "a=rtpmap:8 PCMA/8000"))
	require.ErrorIs(t, err, sdp.ErrNoCommonMedia)
	require.Equal(t, g711.ULawSDPNameAndRate, m.NegotiatedAudio().Info.SDPFullName())
}

// With IgnoreLocalAddrInSDP, symmetric RTP follows the address of each SDP, for
// an address-only change and for one that rebuilds the pipeline alike.
func TestMediaPortSymmetricFollowsRemote(t *testing.T) {
	m := newTestPort(t, logger.NewTestLogger(t), newTestConn(1), &MediaOptions{
		IP:                   newIP("127.0.0.1"),
		Codecs:               testCodecSet(g711.ULawSDPNameOnly, g722.SDPNameOnly),
		IgnoreLocalAddrInSDP: true,
	}, RoomSampleRate)
	ulaw := []string{"m=audio 5004 RTP/AVP 0", "a=rtpmap:0 PCMU/8000"}
	g722Media := []string{"m=audio 5004 RTP/AVP 9", "a=rtpmap:9 G722/8000"}
	for _, step := range []struct {
		addr      string
		media     []string
		symmetric bool
	}{
		{"203.0.113.5", ulaw, false},
		{"10.0.0.8", ulaw, true},      // address only
		{"203.0.113.5", ulaw, false},  // address only
		{"10.0.0.8", g722Media, true}, // rebuild
		{"203.0.113.5", g722Media, false},
	} {
		offer := bytes.Replace(sdpWithMedia(step.media[0], step.media[1:]...), []byte("c=IN IP4 127.0.0.1"), []byte("c=IN IP4 "+step.addr), 1)
		_, err := m.GenerateAnswer(offer)
		require.NoError(t, err)
		require.Equal(t, step.symmetric, m.port.symmetric.Load(), "remote %s", step.addr)
	}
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

// A renegotiation whose pipeline cannot be built fails, and the call keeps its media.
func TestMediaPortRenegotiationBuildFailure(t *testing.T) {
	m1, m2 := newMediaPair(t, nil, nil, g711.ULawSDPNameOnly, RoomSampleRate)
	recv1 := &recvBuffer{}
	m1.WriteInboundAudioTo(recv1)
	recv2 := &recvBuffer{}
	m2.WriteInboundAudioTo(recv2)
	requireAudioFlows(t, m1, recv2)
	requireAudioFlows(t, m2, recv1)

	local, err := m2.GetLocalSDP()
	require.NoError(t, err)
	var desc psdp.SessionDescription
	require.NoError(t, desc.Unmarshal(local))

	// A new payload type with a config the codec rejects: no decoder can be built.
	mc := *m2.negotiated
	mc.Audio.Type = 96
	mc.Audio.Info.CodecConfig.SampleRate = 16000 // G.711 is 8 kHz only
	require.Error(t, m2.configure(&mc, &desc))

	requireAudioFlows(t, m1, recv2)
	requireAudioFlows(t, m2, recv1)
}

// A peer that will not receive (RFC 3264 a=sendonly, or the legacy c=0.0.0.0) stops our
// media without stopping theirs, and resumes on the next offer.
func TestMediaPortHold(t *testing.T) {
	t.Skip("hold is not supported yet (holdEnabled)")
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
