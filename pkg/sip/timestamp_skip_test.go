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
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	msdk "github.com/livekit/media-sdk"
	"github.com/livekit/media-sdk/rtp"
	"github.com/livekit/protocol/logger"
)

// Both the decoder and the PCM writer after it. Each packet decodes to dur of audio.
type timestampSkipTester struct {
	sampleRate int
	dur        time.Duration
	audio      *pcmCounter
	packets    int
}

func (s *timestampSkipTester) String() string  { return "timestampSkipTester" }
func (s *timestampSkipTester) SampleRate() int { return s.sampleRate }
func (s *timestampSkipTester) Close()          {}

func (s *timestampSkipTester) WriteSample(sample msdk.PCM16Sample) error { return nil }

func (s *timestampSkipTester) HandleRTP(h *rtp.Header, payload []byte) error {
	s.packets++
	samples := int(s.dur * time.Duration(s.sampleRate) / time.Second)
	return s.audio.WriteSample(make(msdk.PCM16Sample, samples))
}

func TestTimestampSkipper(t *testing.T) {
	const frame = rtp.DefFrameDur
	// Positions are since the first packet.
	type packet struct {
		carrier time.Duration // RTP timestamp
		wall    time.Duration // arrival time
		ssrc    uint32
		skip    time.Duration // expected skip before this packet
	}
	// n packets, each one step after the previous one on both clocks.
	runOf := func(step, carrierStart, wallStart time.Duration, n int) []packet {
		out := make([]packet, n)
		for i := range out {
			d := time.Duration(i) * step
			out[i] = packet{carrier: carrierStart + d, wall: wallStart + d}
		}
		return out
	}
	run := func(carrierStart, wallStart time.Duration, n int) []packet {
		return runOf(frame, carrierStart, wallStart, n)
	}
	// n packets with consecutive timestamps that all arrive at the same time.
	burst := func(carrierStart, wall time.Duration, n int) []packet {
		out := run(carrierStart, wall, n)
		for i := range out {
			out[i].wall = wall
		}
		return out
	}
	withSSRC := func(ssrc uint32, packets []packet) []packet {
		for i := range packets {
			packets[i].ssrc = ssrc
		}
		return packets
	}
	join := func(parts ...[]packet) []packet { return slices.Concat(parts...) }
	cases := []struct {
		name       string
		clockRate  int
		sampleRate int
		startTS    uint32
		dur        time.Duration // audio in each packet, 20 ms if not set
		packets    []packet
		stats      TimestampSkipStatsSnapshot
	}{
		{name: "steady stream", packets: run(0, 0, 10)},
		{
			name: "silence suppression",
			packets: join(
				run(0, 0, 5),
				[]packet{{carrier: 505 * frame, wall: 505 * frame, skip: 10 * time.Second}},
				run(506*frame, 506*frame, 5),
			),
			stats: TimestampSkipStatsSnapshot{Skips: 1, SkippedMs: 10000},
		},
		{
			name: "short gap",
			packets: join(
				run(0, 0, 5),
				[]packet{{carrier: 8 * frame, wall: 8 * frame, skip: 3 * frame}},
				run(9*frame, 9*frame, 5),
			),
			stats: TimestampSkipStatsSnapshot{Skips: 1, SkippedMs: 60},
		},
		{
			name: "stall then burst",
			packets: join(
				run(0, 0, 5),
				burst(5*frame, 54*frame, 50),
				run(55*frame, 55*frame, 5),
			),
		},
		{
			name: "packet loss in a stall",
			packets: join(
				run(0, 0, 5),
				[]packet{{carrier: 10 * frame, wall: 54 * frame, skip: 5 * frame}},
				burst(11*frame, 54*frame, 44),
				run(55*frame, 55*frame, 5),
			),
			stats: TimestampSkipStatsSnapshot{Skips: 1, SkippedMs: 100},
		},
		{
			name: "timestamp reset forward",
			packets: join(
				run(0, 0, 5),
				run(6*time.Hour+4*frame, 5*frame, 6),
			),
			stats: TimestampSkipStatsSnapshot{Resets: 1},
		},
		{
			name: "timestamp reset forward after a pause",
			packets: join(
				run(0, 0, 5),
				[]packet{{carrier: 6*time.Hour + 4*frame, wall: 255 * frame, skip: 5 * time.Second}},
				run(6*time.Hour+5*frame, 256*frame, 5),
			),
			stats: TimestampSkipStatsSnapshot{Skips: 1, SkippedMs: 5000, Resets: 1},
		},
		{
			name: "timestamp reset back",
			packets: join(
				run(0, 0, 5),
				run(-time.Hour+4*frame, 5*frame, 6),
			),
			stats: TimestampSkipStatsSnapshot{Resets: 1},
		},
		{
			name: "timestamp reset back after a pause",
			packets: join(
				run(0, 0, 5),
				[]packet{{carrier: -time.Hour + 4*frame, wall: 255 * frame, skip: 5 * time.Second}},
				run(-time.Hour+5*frame, 256*frame, 5),
			),
			stats: TimestampSkipStatsSnapshot{Skips: 1, SkippedMs: 5000, Resets: 1},
		},
		{
			// A new SSRC keeps the carrier clock in use, even if the timestamp jumps forward.
			name: "new SSRC",
			packets: join(
				run(0, 0, 5),
				withSSRC(1, run(6*time.Hour+4*frame, 5*frame, 6)),
			),
			stats: TimestampSkipStatsSnapshot{Resets: 1},
		},
		{
			name: "new SSRC after a pause",
			packets: join(
				run(0, 0, 5),
				withSSRC(1, join(
					[]packet{{carrier: time.Minute + 4*frame, wall: 255 * frame, skip: 5 * time.Second}},
					run(time.Minute+5*frame, 256*frame, 5),
				)),
			),
			stats: TimestampSkipStatsSnapshot{Skips: 1, SkippedMs: 5000, Resets: 1},
		},
		{
			// Frames 5 and 6 arrive in the wrong order. The slot of 5 is skipped before it arrives,
			// so the track is one frame ahead, until the next skip takes that frame back.
			name: "reordered packets",
			packets: join(
				run(0, 0, 5),
				[]packet{
					{carrier: 6 * frame, wall: 6 * frame, skip: frame},
					{carrier: 5 * frame, wall: 6 * frame},
				},
				run(7*frame, 7*frame, 6),
				[]packet{{carrier: 513 * frame, wall: 513 * frame, skip: 10*time.Second - frame}},
			),
			stats: TimestampSkipStatsSnapshot{Skips: 2, SkippedMs: 10000},
		},
		{
			// The last packet before a 5 s silence is held up until the silence is over.
			// The timestamp gap comes with the next packet, when no time passed.
			name: "delayed packet before silence",
			packets: join(
				run(0, 0, 5),
				[]packet{
					{carrier: 5 * frame, wall: 256 * frame},
					{carrier: 256 * frame, wall: 256 * frame, skip: 5 * time.Second},
				},
				run(257*frame, 257*frame, 5),
			),
			stats: TimestampSkipStatsSnapshot{Skips: 1, SkippedMs: 5000},
		},
		{
			// The last packet before a 5 s silence is 2 s late, so the next packet arrives only 3 s after it.
			name: "stall before silence",
			packets: join(
				run(0, 0, 5),
				[]packet{
					{carrier: 5 * frame, wall: 105 * frame},
					{carrier: 256 * frame, wall: 256 * frame, skip: 5 * time.Second},
				},
				run(257*frame, 257*frame, 5),
			),
			stats: TimestampSkipStatsSnapshot{Skips: 1, SkippedMs: 5000},
		},
		{
			// Only 4 s passed when the first packet after a 5 s silence arrives. The next packet skips the rest.
			name: "skip made up on a later packet",
			packets: join(
				run(0, 0, 5),
				[]packet{
					{carrier: 255 * frame, wall: 205 * frame, skip: 4 * time.Second},
					{carrier: 256 * frame, wall: 256 * frame, skip: time.Second},
				},
				run(257*frame, 257*frame, 5),
			),
			stats: TimestampSkipStatsSnapshot{Skips: 2, SkippedMs: 5000},
		},
		{
			name: "40 ms packets",
			dur:  2 * frame,
			packets: join(
				runOf(2*frame, 0, 0, 5),
				[]packet{{carrier: 60 * frame, wall: 60 * frame, skip: time.Second}},
				runOf(2*frame, 62*frame, 62*frame, 5),
			),
			stats: TimestampSkipStatsSnapshot{Skips: 1, SkippedMs: 1000},
		},
		{
			name: "10 ms packets",
			dur:  frame / 2,
			packets: join(
				runOf(frame/2, 0, 0, 10),
				[]packet{{carrier: 55 * frame, wall: 55 * frame, skip: time.Second}},
				runOf(frame/2, 55*frame+frame/2, 55*frame+frame/2, 10),
			),
			stats: TimestampSkipStatsSnapshot{Skips: 1, SkippedMs: 1000},
		},
		{
			name:    "timestamp wrap-around",
			startTS: 0xFFFFFF00,
			packets: join(
				run(0, 0, 5),
				[]packet{{carrier: 8 * frame, wall: 8 * frame, skip: 3 * frame}},
				run(9*frame, 9*frame, 5),
			),
			stats: TimestampSkipStatsSnapshot{Skips: 1, SkippedMs: 60},
		},
		{
			name:       "Opus",
			clockRate:  48000,
			sampleRate: 48000,
			packets: join(
				run(0, 0, 5),
				[]packet{{carrier: 7 * frame, wall: 7 * frame, skip: 2 * frame}},
				run(8*frame, 8*frame, 5),
			),
			stats: TimestampSkipStatsSnapshot{Skips: 1, SkippedMs: 40},
		},
		{
			name:       "G722",
			clockRate:  8000,
			sampleRate: 16000,
			packets: join(
				run(0, 0, 5),
				[]packet{{carrier: 7 * frame, wall: 7 * frame, skip: 2 * frame}},
				run(8*frame, 8*frame, 5),
			),
			stats: TimestampSkipStatsSnapshot{Skips: 1, SkippedMs: 40},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if c.clockRate == 0 {
				c.clockRate, c.sampleRate = 8000, 8000
			}
			if c.dur == 0 {
				c.dur = frame
			}
			tester := &timestampSkipTester{sampleRate: c.sampleRate, dur: c.dur}
			tester.audio = &pcmCounter{PCM16Writer: msdk.NopCloser[msdk.PCM16Sample](tester)}

			var (
				skip  TimestampSkip
				stats TimestampSkipStats
			)
			h := newTimestampSkipper(tester, tester.audio, c.clockRate, &skip, &stats, logger.NewTestLogger(t))
			start := time.Now()
			now := start
			h.now = func() time.Time { return now }

			hdr := rtp.Header{SequenceNumber: 100}
			for i, p := range c.packets {
				hdr.SequenceNumber++
				hdr.SSRC = p.ssrc
				hdr.Timestamp = c.startTS + uint32(int64(p.carrier)*int64(c.clockRate)/int64(time.Second))
				now = start.Add(p.wall)
				require.NoError(t, h.HandleRTP(&hdr, nil))
				require.Equal(t, p.skip, skip.take(), "packet %d", i)
			}
			require.Equal(t, len(c.packets), tester.packets)
			require.Equal(t, c.stats, stats.Load())
		})
	}
}

func TestTimestampSkipperClearsSkip(t *testing.T) {
	tester := &timestampSkipTester{sampleRate: 8000, dur: rtp.DefFrameDur}
	tester.audio = &pcmCounter{PCM16Writer: msdk.NopCloser[msdk.PCM16Sample](tester)}

	var skip TimestampSkip
	skip.Add(time.Second)
	newTimestampSkipper(tester, tester.audio, 8000, &skip, nil, logger.NewTestLogger(t))
	require.Zero(t, skip.take())
}
