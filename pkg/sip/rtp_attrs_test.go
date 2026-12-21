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
	"testing"
	"time"

	prtp "github.com/pion/rtp"
	"github.com/stretchr/testify/require"

	"github.com/livekit/media-sdk/rtp"

	"github.com/livekit/sip/pkg/config"
)

const (
	testAudioType = 0   // PCMU
	testDTMFType  = 101 // telephone-event
	testClockRate = 8000
	testFrame     = 20 * time.Millisecond
	testFrameTS   = testClockRate * 20 / 1000
)

// rtpFeed sends packets to a stream stats handler with a controlled arrival clock.
type rtpFeed struct {
	t     *testing.T
	stats *rtpCountingStats
	h     *rtpStreamStats
	now   time.Time
}

func newRTPFeed(t *testing.T) *rtpFeed {
	f := &rtpFeed{t: t, stats: &rtpCountingStats{}, now: time.Unix(1_700_000_000, 0)}
	f.h = newRTPStreamStats(rtp.HandlerFunc(nil), f.stats).withJitter(testAudioType, testClockRate)
	f.h.now = func() time.Time { return f.now }
	return f
}

// send delivers a packet of payload type typ with sequence number seq and timestamp ts after a delay of after.
func (f *rtpFeed) send(after time.Duration, typ uint8, seq uint16, ts uint32) {
	f.sendFrom(1234, after, typ, seq, ts)
}

// sendFrom is send for source ssrc.
func (f *rtpFeed) sendFrom(ssrc uint32, after time.Duration, typ uint8, seq uint16, ts uint32) {
	f.now = f.now.Add(after)
	hdr := &prtp.Header{PayloadType: typ, SequenceNumber: seq, Timestamp: ts, SSRC: ssrc}
	require.NoError(f.t, f.h.HandleRTP(hdr, []byte{0}))
}

func (f *rtpFeed) jitterMs() float64    { return float64(f.stats.jitterUs.Load()) / 1000 }
func (f *rtpFeed) jitterMaxMs() float64 { return float64(f.stats.jitterMaxUs.Load()) / 1000 }

func TestRTPStreamStatsSteadyStream(t *testing.T) {
	f := newRTPFeed(t)
	for i := range 100 {
		f.send(testFrame, testAudioType, uint16(i), uint32(i*testFrameTS))
	}
	require.EqualValues(t, 100, f.stats.packets.Load())
	require.EqualValues(t, 100, f.stats.expected.Load())
	require.Zero(t, f.stats.lost())
	require.Zero(t, f.jitterMs())
	require.Equal(t, 99*testFrame, f.stats.duration())
}

func TestRTPStreamStatsLoss(t *testing.T) {
	f := newRTPFeed(t)
	for i := range 100 {
		if i == 10 || i == 11 || i == 50 {
			continue
		}
		f.send(testFrame, testAudioType, uint16(i), uint32(i*testFrameTS))
	}
	require.EqualValues(t, 97, f.stats.packets.Load())
	require.EqualValues(t, 100, f.stats.expected.Load())
	require.EqualValues(t, 3, f.stats.lost())
}

func TestRTPStreamStatsLatePacketIsNotLost(t *testing.T) {
	f := newRTPFeed(t)
	for _, seq := range []uint16{0, 1, 2, 4, 3, 5, 6} {
		f.send(testFrame, testAudioType, seq, uint32(seq)*testFrameTS)
	}
	require.EqualValues(t, 7, f.stats.packets.Load())
	require.EqualValues(t, 7, f.stats.expected.Load())
	require.Zero(t, f.stats.lost())
	require.EqualValues(t, 1, f.stats.late.Load())
	require.EqualValues(t, 1, f.stats.reordered.Load())
}

// A delayed burst that is in order within itself: every packet of it is behind the highest sequence number.
func TestRTPStreamStatsReorderedBurst(t *testing.T) {
	f := newRTPFeed(t)
	for _, seq := range []uint16{100, 104, 101, 102, 103, 105} {
		f.send(testFrame, testAudioType, seq, uint32(seq)*testFrameTS)
	}
	require.EqualValues(t, 3, f.stats.reordered.Load())
	require.EqualValues(t, 1, f.stats.late.Load(), "the last-arrival counter is unchanged")
	require.EqualValues(t, 6, f.stats.expected.Load())
	require.Zero(t, f.stats.lost())
}

func TestRTPStreamStatsDuplicate(t *testing.T) {
	f := newRTPFeed(t)
	for _, seq := range []uint16{0, 1, 1, 2} {
		f.send(testFrame, testAudioType, seq, uint32(seq)*testFrameTS)
	}
	require.EqualValues(t, 3, f.stats.expected.Load())
	require.Zero(t, f.stats.reordered.Load())
	require.Zero(t, f.stats.lost())
}

// Two sources with their own sequence numbers and timestamps, interleaved (A:1000, B:60000, A:1001, B:60001, …):
// no loss, and source A keeps its jitter estimate across B's packets. A arrives 5 ms late every other frame (5 ms
// jitter, as in TestRTPStreamStatsJitter); B is steady.
func TestRTPStreamStatsInterleavedSources(t *testing.T) {
	f := newRTPFeed(t)
	start := f.now
	for i := range 200 {
		late := time.Duration(i%2) * 5 * time.Millisecond
		f.now = start.Add(time.Duration(i)*testFrame + late)
		f.sendFrom(1, 0, testAudioType, uint16(1000+i), uint32(5000+i*testFrameTS))
		f.now = start.Add(time.Duration(i)*testFrame + 10*time.Millisecond)
		f.sendFrom(2, 0, testAudioType, uint16(60000+i), uint32(900000+i*testFrameTS))
	}
	require.EqualValues(t, 400, f.stats.packets.Load())
	require.EqualValues(t, 400, f.stats.expected.Load())
	require.Zero(t, f.stats.lost())
	require.Zero(t, f.stats.reordered.Load())
	require.InDelta(t, 5, f.jitterMaxMs(), 0.01, "A's estimate is not reset by B's packets")
	require.Zero(t, f.jitterMs(), "the current jitter is the source heard last (B)")
}

func TestRTPStreamStatsSourceLimit(t *testing.T) {
	f := newRTPFeed(t)
	for ssrc := range uint32(3 * maxRTPSources) {
		f.sendFrom(ssrc, testFrame, testAudioType, uint16(ssrc), 0)
	}
	require.Len(t, f.h.srcs, maxRTPSources)
	require.Contains(t, f.h.srcs, uint32(3*maxRTPSources-1), "the newest source is kept")
	require.NotContains(t, f.h.srcs, uint32(0), "the oldest source made room")
}

func TestRTPStreamStatsSequenceWrap(t *testing.T) {
	f := newRTPFeed(t)
	seq := uint16(65530)
	for i := range 12 {
		f.send(testFrame, testAudioType, seq, uint32(i*testFrameTS))
		seq++
	}
	require.EqualValues(t, 12, f.stats.expected.Load())
	require.Zero(t, f.stats.lost())
	require.Zero(t, f.stats.resets.Load())
}

func TestRTPStreamStatsSequenceRestart(t *testing.T) {
	f := newRTPFeed(t)
	for i := range 10 {
		f.send(testFrame, testAudioType, uint16(i), uint32(i*testFrameTS))
	}
	// The sender restarts with an unrelated sequence number and timestamp.
	for i := range 10 {
		f.send(testFrame, testAudioType, uint16(30000+i), uint32(900000+i*testFrameTS))
	}
	require.EqualValues(t, 1, f.stats.resets.Load())
	require.EqualValues(t, 20, f.stats.expected.Load())
	require.Zero(t, f.stats.lost())
	require.Zero(t, f.jitterMaxMs(), "a restart must not count as one huge transit change")
}

// Packets arrive alternately 25 ms and 15 ms apart instead of every 20 ms: every transit difference is 5 ms, so the
// RFC 3550 estimate converges to 5 ms (J_n = 5 * (1 - (15/16)^n)).
func TestRTPStreamStatsJitter(t *testing.T) {
	f := newRTPFeed(t)
	f.send(0, testAudioType, 0, 0)
	for i := 1; i < 200; i++ {
		after := testFrame + 5*time.Millisecond
		if i%2 == 0 {
			after = testFrame - 5*time.Millisecond
		}
		f.send(after, testAudioType, uint16(i), uint32(i*testFrameTS))
	}
	require.InDelta(t, 5, f.jitterMs(), 0.01)
	require.InDelta(t, 5, f.jitterMaxMs(), 0.01)
}

// telephone-event packets keep the timestamp of the event start; they must not move the audio jitter.
func TestRTPStreamStatsJitterIgnoresDTMF(t *testing.T) {
	f := newRTPFeed(t)
	ts := uint32(0)
	seq := uint16(0)
	for range 20 {
		f.send(testFrame, testAudioType, seq, ts)
		seq++
		ts += testFrameTS
	}
	for range 5 {
		f.send(testFrame, testDTMFType, seq, ts) // same timestamp for the whole event
		seq++
	}
	for range 20 {
		ts += testFrameTS
		f.send(testFrame, testAudioType, seq, ts+5*testFrameTS) // the audio clock moved on during the event
		seq++
	}
	require.EqualValues(t, 45, f.stats.packets.Load())
	require.Zero(t, f.stats.lost())
	require.Less(t, f.jitterMaxMs(), 10.0)
}

func TestRTPStreamStatsWithoutJitter(t *testing.T) {
	stats := &rtpCountingStats{}
	h := newRTPStreamStats(rtp.HandlerFunc(nil), stats)
	for i := range 10 {
		require.NoError(t, h.HandleRTP(&prtp.Header{SequenceNumber: uint16(i), Timestamp: uint32(i * 7)}, nil))
	}
	require.Zero(t, stats.jitterUs.Load())
	require.EqualValues(t, 10, stats.expected.Load())
}

func TestRTPAttributes(t *testing.T) {
	var empty PortStatsSnapshot
	require.Nil(t, empty.RTPAttributes())

	s := PortStatsSnapshot{MuxPackets: 1500, MuxLost: 12, MuxLate: 9, MuxReordered: 3, MuxDurMs: 30000, MuxJitterMs: 2.345,
		MuxJitterMaxMs: 17}
	require.Equal(t, map[string]string{
		"sip.rtp.packets":     "1500",
		"sip.rtp.lost":        "12",
		"sip.rtp.late":        "3",
		"sip.rtp.jitterMs":    "2.3",
		"sip.rtp.jitterMaxMs": "17.0",
		"sip.rtp.durationMs":  "30000",
	}, s.RTPAttributes())
}

func TestRTPStatsAttributesInterval(t *testing.T) {
	require.Zero(t, rtpStatsAttributesInterval(nil))
	require.Zero(t, rtpStatsAttributesInterval(&config.Config{}))
	require.Equal(t, time.Second, rtpStatsAttributesInterval(&config.Config{RTPStatsAttributesInterval: time.Millisecond}))
	require.Equal(t, 10*time.Second, rtpStatsAttributesInterval(&config.Config{RTPStatsAttributesInterval: 10 * time.Second}))

	var ps PortStats
	ps.MuxStats.packets.Store(10)
	require.Nil(t, rtpStatsAttributes(&config.Config{}, &ps), "off by default")
	require.Equal(t, "10", rtpStatsAttributes(&config.Config{RTPStatsAttributesInterval: time.Second}, &ps)[AttrSIPRTPPackets])

	c, stop := rtpStatsTicker(&config.Config{})
	require.Nil(t, c)
	stop()
}
