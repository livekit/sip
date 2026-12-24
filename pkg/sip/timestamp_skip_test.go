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

	"github.com/livekit/media-sdk/rtp"
)

// Stands in for the decoder.
type timestampSkipTester struct {
	packets int
}

func (s *timestampSkipTester) String() string { return "timestampSkipTester" }
func (s *timestampSkipTester) Close()         {}

func (s *timestampSkipTester) HandleRTP(h *rtp.Header, payload []byte) error {
	s.packets++
	return nil
}

func TestTimestampSkipper(t *testing.T) {
	const frame = rtp.DefFrameDur
	// Positions are since the first packet.
	type packet struct {
		ticksDurTotal     time.Duration // RTP timestamp, before any reset correction
		wallClockDurTotal time.Duration // arrival time
		skipDur           time.Duration // expected skip before this packet
	}
	// n packets, each one frame after the previous one on both clocks.
	run := func(ticksDurStart, wallClockDurStart time.Duration, n int) []packet {
		out := make([]packet, n)
		for i := range out {
			d := time.Duration(i) * frame
			out[i] = packet{ticksDurTotal: ticksDurStart + d, wallClockDurTotal: wallClockDurStart + d}
		}
		return out
	}
	// n packets with consecutive timestamps that all arrive at the same time.
	burst := func(ticksDurStart, wallClockDurTotal time.Duration, n int) []packet {
		out := run(ticksDurStart, wallClockDurTotal, n)
		for i := range out {
			out[i].wallClockDurTotal = wallClockDurTotal
		}
		return out
	}
	join := func(parts ...[]packet) []packet { return slices.Concat(parts...) }
	cases := []struct {
		name      string
		clockRate int // 8000 if not set
		startTS   uint32
		packets   []packet
		stats     TimestampSkipStatsSnapshot
		// How far the track is behind each clock after the last packet. Negative if it is ahead.
		behindRTP     time.Duration
		behindArrival time.Duration
	}{
		{name: "steady stream", packets: run(0, 0, 10)},
		{
			name: "silence suppression",
			packets: join(
				run(0, 0, 5),
				[]packet{{ticksDurTotal: 505 * frame, wallClockDurTotal: 505 * frame, skipDur: 10 * time.Second}},
				run(506*frame, 506*frame, 5),
			),
			stats: TimestampSkipStatsSnapshot{Skips: 1, SkippedMs: 10000},
		},
		{
			name: "short gap",
			packets: join(
				run(0, 0, 5),
				[]packet{{ticksDurTotal: 8 * frame, wallClockDurTotal: 8 * frame, skipDur: 3 * frame}},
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
				[]packet{{ticksDurTotal: 10 * frame, wallClockDurTotal: 54 * frame, skipDur: 5 * frame}},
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
				[]packet{{ticksDurTotal: 6*time.Hour + 4*frame, wallClockDurTotal: 255 * frame, skipDur: 5 * time.Second}},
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
				[]packet{{ticksDurTotal: -time.Hour + 4*frame, wallClockDurTotal: 255 * frame, skipDur: 5 * time.Second}},
				run(-time.Hour+5*frame, 256*frame, 5),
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
					{ticksDurTotal: 6 * frame, wallClockDurTotal: 6 * frame, skipDur: frame},
					{ticksDurTotal: 5 * frame, wallClockDurTotal: 6 * frame},
				},
				run(7*frame, 7*frame, 6),
				[]packet{{ticksDurTotal: 513 * frame, wallClockDurTotal: 513 * frame, skipDur: 10*time.Second - frame}},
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
					{ticksDurTotal: 5 * frame, wallClockDurTotal: 256 * frame},
					{ticksDurTotal: 256 * frame, wallClockDurTotal: 256 * frame, skipDur: 5 * time.Second},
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
					{ticksDurTotal: 5 * frame, wallClockDurTotal: 105 * frame},
					{ticksDurTotal: 256 * frame, wallClockDurTotal: 256 * frame, skipDur: 5 * time.Second},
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
					{ticksDurTotal: 255 * frame, wallClockDurTotal: 205 * frame, skipDur: 4 * time.Second},
					{ticksDurTotal: 256 * frame, wallClockDurTotal: 256 * frame, skipDur: time.Second},
				},
				run(257*frame, 257*frame, 5),
			),
			stats: TimestampSkipStatsSnapshot{Skips: 2, SkippedMs: 5000},
		},
		{
			name:    "timestamp wrap-around",
			startTS: 0xFFFFFF00,
			packets: join(
				run(0, 0, 5),
				[]packet{{ticksDurTotal: 8 * frame, wallClockDurTotal: 8 * frame, skipDur: 3 * frame}},
				run(9*frame, 9*frame, 5),
			),
			stats: TimestampSkipStatsSnapshot{Skips: 1, SkippedMs: 60},
		},
		{
			name:      "Opus",
			clockRate: 48000,
			packets: join(
				run(0, 0, 5),
				[]packet{{ticksDurTotal: 7 * frame, wallClockDurTotal: 7 * frame, skipDur: 2 * frame}},
				run(8*frame, 8*frame, 5),
			),
			stats: TimestampSkipStatsSnapshot{Skips: 1, SkippedMs: 40},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if c.clockRate == 0 {
				c.clockRate = 8000
			}
			tester := &timestampSkipTester{}
			var (
				skip  TimestampSkip
				stats TimestampSkipStats
			)
			h := newTimestampSkipper(tester, c.clockRate, &skip, &stats)
			start := time.Now()
			now := start
			h.now = func() time.Time { return now }

			hdr := rtp.Header{SequenceNumber: 100}
			for i, p := range c.packets {
				hdr.SequenceNumber++
				hdr.Timestamp = c.startTS + uint32(int64(p.ticksDurTotal)*int64(c.clockRate)/int64(time.Second))
				now = start.Add(p.wallClockDurTotal)
				require.NoError(t, h.HandleRTP(&hdr, nil))
				require.Equal(t, p.skipDur, skip.take(), "packet %d", i)
			}
			require.Equal(t, len(c.packets), tester.packets)
			got := stats.Load()
			require.Equal(t, uint64(len(c.packets)), got.ReceivedFrames)
			// The clock positions are the start of the last packet, so its audio does not count here.
			sentMs := int64(got.ReceivedFrames-1)*frame.Milliseconds() + int64(got.SkippedMs)
			require.Equal(t, c.behindRTP.Milliseconds(), got.TicksDurTotal-sentMs, "behind RTP")
			require.Equal(t, c.behindArrival.Milliseconds(), got.WallClockDurTotal-sentMs, "behind arrival")
			got.ReceivedFrames, got.TicksDurTotal, got.WallClockDurTotal = 0, 0, 0
			require.Equal(t, c.stats, got)
		})
	}
}

func TestTimestampSkipperClearsSkip(t *testing.T) {
	tester := &timestampSkipTester{}

	var skip TimestampSkip
	skip.Add(time.Second)
	newTimestampSkipper(tester, 8000, &skip, nil)
	require.Zero(t, skip.take())
}
