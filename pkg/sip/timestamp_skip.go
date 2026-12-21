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
	"sync/atomic"
	"time"

	msdk "github.com/livekit/media-sdk"
	"github.com/livekit/media-sdk/rtp"
)

// A timestamp that goes back by more than this is a reset, less is a late packet.
// A carrier clock that is ahead of the wall clock by more than this is also a reset.
// The media timeout is 30 seconds, so this must be well below it to have an effect.
const timestampResetDur = 15 * time.Second

// TimestampSkip is time missing from the inbound SIP audio that the outbound audio
// has not skipped yet. The timestamp skipper adds to it and the outbound writer takes
// from it.
type TimestampSkip struct {
	ns atomic.Int64
}

func (s *TimestampSkip) Add(d time.Duration) {
	if s != nil {
		s.ns.Add(int64(d))
	}
}

func (s *TimestampSkip) take() time.Duration {
	if s == nil {
		return 0
	}
	return time.Duration(s.ns.Swap(0))
}

type TimestampSkipStatsSnapshot struct {
	// Count of received frames
	ReceivedFrames uint64 `json:"received_frames"`
	// Cumulative duration in ms of all the samples received
	// so far.
	ReceivedMsTotal uint64 `json:"received_ms_total"`
	// Duration in ms of the samples in the last packet
	// received. Useful to calculate how far behind
	// the ticks or the wallclock are.
	ReceivedMsLast uint64 `json:"received_ms_last"`
	// Count of skips.
	Skips uint64 `json:"skips"`
	// Total duration skipped in ms
	SkippedMs uint64 `json:"skipped_ms"`
	// Count of resets
	Resets uint64 `json:"resets"`
	// Total duration of ticks in ms, as of the start of the
	// current packet.
	TicksDurTotal int64 `json:"ticks_dur_total_ms"`
	// Total duration of wall clock in ms, as of the start of
	// the current packet.
	WallClockDurTotal int64 `json:"wall_clock_dur_total_ms"`
}

type TimestampSkipStats struct {
	ReceivedFrames    atomic.Uint64
	ReceivedMsTotal   atomic.Uint64
	ReceivedMsLast    atomic.Uint64
	Skips             atomic.Uint64
	SkippedMs         atomic.Uint64
	Resets            atomic.Uint64
	TicksDurTotal     atomic.Int64
	WallClockDurTotal atomic.Int64
}

func (s *TimestampSkipStats) Load() TimestampSkipStatsSnapshot {
	return TimestampSkipStatsSnapshot{
		ReceivedFrames:    s.ReceivedFrames.Load(),
		ReceivedMsTotal:   s.ReceivedMsTotal.Load(),
		ReceivedMsLast:    s.ReceivedMsLast.Load(),
		Skips:             s.Skips.Load(),
		SkippedMs:         s.SkippedMs.Load(),
		Resets:            s.Resets.Load(),
		TicksDurTotal:     s.TicksDurTotal.Load(),
		WallClockDurTotal: s.WallClockDurTotal.Load(),
	}
}

// sampleCounter counts the samples written to the wrapped writer.
// This is needed to know how far ahead or behind the ticks or the
// wall clock are.
type sampleCounter struct {
	msdk.PCM16Writer
	samples int64
}

func (c *sampleCounter) WriteSample(sample msdk.PCM16Sample) error {
	c.samples += int64(len(sample))
	return c.PCM16Writer.WriteSample(sample)
}

// timestampSkipper finds time that is missing from the inbound audio, such as silence suppression
// or packet loss, and reports it to skip, so that the outbound audio stays on the real timeline.
//
// It compares three positions, all from the first packet:
//   - ticksDurTotal: by the RTP timestamps
//   - wallClockDurTotal: by the arrival time
//   - sentSamplesDur: the audio decoded so far, plus the skips
type timestampSkipper struct {
	next      rtp.HandlerCloser
	audio     *sampleCounter
	clockRate int
	skip      *TimestampSkip
	stats     *TimestampSkipStats
	now       func() time.Time

	started       bool
	start         time.Time
	tsLast        uint32 // RTP timestamp of the previous packet
	ticksDurTotal time.Duration

	receivedFrames     uint64
	receivedSamplesDur time.Duration // audio decoded from the packets
	skippedDur         time.Duration
}

// newTimestampSkipper wraps the decoder. The audio counter must sit on the decoder's output.
func newTimestampSkipper(next rtp.HandlerCloser, audio *sampleCounter, rtpClockRate int, skip *TimestampSkip, stats *TimestampSkipStats) *timestampSkipper {
	if stats == nil {
		stats = &TimestampSkipStats{}
	}
	// A skip left by the skipper of an earlier pipeline does not apply to this one.
	skip.take()
	return &timestampSkipper{
		next:      next,
		audio:     audio,
		clockRate: rtpClockRate,
		skip:      skip,
		stats:     stats,
		now:       time.Now,
	}
}

func (h *timestampSkipper) Close() {
	h.next.Close()
}

func (h *timestampSkipper) String() string {
	return "TimestampSkipper -> " + h.next.String()
}

func (h *timestampSkipper) HandleRTP(header *rtp.Header, payload []byte) error {
	now := h.now()

	// Initialize the timestamps on the first packet. By design, i.e. since this is
	// our first point of reference, this means we're never adding time to skip on
	// the first packet, even if it's late
	if !h.started {
		h.started = true
		h.start = now
	} else {
		// Number of ticks on the RTP clock from this packet. Converting to int32 from uint32 such that
		// a late packet (out-of-order) gives a negative step.
		ticks := int32(header.Timestamp - h.tsLast)

		// Convert the ticks to a duration in ns.
		ticksDur := time.Duration(ticks) * time.Second / time.Duration(h.clockRate)
		// RTP timestamps always mark the start of a packet, without including the
		// audio that it carries, so this step just brings h.ticksDurTotal to the start of
		// the current packet, and the audio duration is added to h.receivedSamplesDur below.
		h.ticksDurTotal += ticksDur

		// Wall clock duration since the first packet, which should be the same as h.ticksDurTotal
		// if there is no packet loss or silence suppression.
		wallClockDurTotal := now.Sub(h.start)

		// Carriers can reset their timestamp. We detect this by looking for a jump backwards in
		// the RTP timestamp, or an RTP position that is far ahead of the arrival time, which a
		// real clock cannot be. If we see one, we reset h.ticksDurTotal to the wall clock duration, and count
		// a reset. Resetting makes sure the next packet properly moves forward h.ticksDurTotal.
		if ticksDur < -timestampResetDur || h.ticksDurTotal-wallClockDurTotal > timestampResetDur {
			h.ticksDurTotal = wallClockDurTotal
			h.stats.Resets.Add(1)
		}

		// By default, we're always moving forward starting from the previous position (sentSamplesDur), and
		// adding the audio length of the current packet to it. However, if h.ticksDurTotal and wallClockDurTotal
		// are ahead of sentSamplesDur, it could mean there's been a silence or an other event for which we need
		// to skip time to catch up. We take the min of the two such that we don't skip if packets are
		// arriving late. We round this difference to the nearest frame duration (rtp.DefFrameDur) to
		// ensure we skip whole frames.
		sentSamplesDur := h.receivedSamplesDur + h.skippedDur
		if skipDur := (min(h.ticksDurTotal, wallClockDurTotal) - sentSamplesDur).Round(rtp.DefFrameDur); skipDur > 0 {
			h.skip.Add(skipDur)
			h.skippedDur += skipDur
			h.stats.Skips.Add(1)
			h.stats.SkippedMs.Store(uint64(h.skippedDur.Milliseconds()))
		}
		h.stats.TicksDurTotal.Store(h.ticksDurTotal.Milliseconds())
		h.stats.WallClockDurTotal.Store(wallClockDurTotal.Milliseconds())
	}
	h.tsLast = header.Timestamp

	// The audio counter sits after the decoder, so the difference between the sample counts
	// is the audio decoded from this packet.
	samplesBefore := h.audio.samples
	err := h.next.HandleRTP(header, payload)
	h.receivedFrames++
	currentSamplesDur := time.Duration(h.audio.samples-samplesBefore) * time.Second / time.Duration(h.audio.SampleRate())
	h.receivedSamplesDur += currentSamplesDur
	h.stats.ReceivedMsLast.Store(uint64(currentSamplesDur.Milliseconds()))
	h.stats.ReceivedFrames.Store(h.receivedFrames)
	h.stats.ReceivedMsTotal.Store(uint64(h.receivedSamplesDur.Milliseconds()))
	return err
}
