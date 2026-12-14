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
	"github.com/livekit/protocol/logger"
)

// A timestamp that goes back by more than this is a reset, less is a late packet.
// A carrier clock that is ahead of the wall clock by more than this is also a reset.
const timestampResetDur = 10 * time.Minute

// TimestampSkip is time missing from the inbound SIP audio that the room track has not skipped yet.
// The timestamp skipper adds to it and the room track writer takes from it.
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
	Skips     uint64 `json:"skips"`
	SkippedMs uint64 `json:"skipped_ms"`
	Resets    uint64 `json:"resets"`
	// How far the track is behind each clock at the last packet. Negative if the track is ahead.
	BehindCarrierMs int64 `json:"behind_carrier_ms"`
	BehindWallMs    int64 `json:"behind_wall_ms"`
}

type TimestampSkipStats struct {
	Skips           atomic.Uint64
	SkippedMs       atomic.Uint64
	Resets          atomic.Uint64
	BehindCarrierMs atomic.Int64
	BehindWallMs    atomic.Int64
}

func (s *TimestampSkipStats) Load() TimestampSkipStatsSnapshot {
	return TimestampSkipStatsSnapshot{
		Skips:           s.Skips.Load(),
		SkippedMs:       s.SkippedMs.Load(),
		Resets:          s.Resets.Load(),
		BehindCarrierMs: s.BehindCarrierMs.Load(),
		BehindWallMs:    s.BehindWallMs.Load(),
	}
}

// pcmCounter counts the samples written to the wrapped writer.
type pcmCounter struct {
	msdk.PCM16Writer
	samples int64
}

func (c *pcmCounter) WriteSample(sample msdk.PCM16Sample) error {
	c.samples += int64(len(sample))
	return c.PCM16Writer.WriteSample(sample)
}

// timestampSkipper finds time that is missing from the inbound audio, such as silence suppression
// or packet loss, and reports it to skip, so that the room track stays on the real timeline.
//
// It keeps three positions, all from the first packet:
//   - carrier: by the RTP timestamps
//   - wall: by the arrival time
//   - track: the audio decoded so far, plus the skips
//
// Before each packet, the track moves forward to min(carrier, wall).
type timestampSkipper struct {
	next      rtp.HandlerCloser
	audio     *pcmCounter
	clockRate int
	skip      *TimestampSkip
	stats     *TimestampSkipStats
	log       logger.Logger
	now       func() time.Time

	started  bool
	start    time.Time
	lastTS   uint32
	lastSSRC uint32
	carrier  time.Duration
	track    time.Duration
	lastDur  time.Duration // audio decoded from the previous packet
	lastLog  time.Time
}

// newTimestampSkipper wraps the decoder. The audio counter must sit on the decoder's output.
func newTimestampSkipper(next rtp.HandlerCloser, audio *pcmCounter, rtpClockRate int, skip *TimestampSkip, stats *TimestampSkipStats, log logger.Logger) *timestampSkipper {
	if stats == nil {
		stats = &TimestampSkipStats{}
	}
	h := &timestampSkipper{
		next:      next,
		audio:     audio,
		clockRate: rtpClockRate,
		skip:      skip,
		stats:     stats,
		log:       log,
		now:       time.Now,
	}
	// newTimestampSkipper is used by media pipeline. If a new media pipeline initializes a new
	// skipper with an old *TimestampSkip, then we should reset the skip as it does not apply to
	// the new pipeline.
	skip.take()
	return h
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
		h.lastTS = header.Timestamp
		h.lastSSRC = header.SSRC
	}

	// RTP timestamps count samples. Converting to int32 from uint32 such that a that
	// a late packet (out-of-order) gives a negative step.
	samples := int32(header.Timestamp - h.lastTS)
	h.lastTS = header.Timestamp

	// Convert the sample count to a duration.
	step := time.Duration(samples) * time.Second / time.Duration(h.clockRate)
	// Carrier timestamp always mark the start of a packet, without including the
	// audio that it carries, so this step just brings h.carrier to the start of
	// the current packet, and the audio duration is added to h.track below.
	h.carrier += step

	// The wall clock is the time since the first packet, which should be the same as the
	// carrier if there is no packet loss or silence suppression.
	wall := now.Sub(h.start)

	// Carriers can reset their timestamp. We detect this by looking for a new SSRC, a jump
	// backwards in the carrier timestamp, or a carrier clock that is far ahead of the wall clock,
	// which a real clock cannot be. If we see one, we reset the carrier to the wall clock, and
	// count a reset. Resetting makes sure the next packet properly moves forward h.carrier.
	reset := header.SSRC != h.lastSSRC || step < -timestampResetDur || h.carrier-wall > timestampResetDur
	h.lastSSRC = header.SSRC
	if reset {
		h.carrier = wall
		h.stats.Resets.Add(1)
	}

	// By default, we're always moving forward starting from the previous position (h.track), and adding
	// the length of the current packet (h.lastDur) to it. However, if the carrier or wall clock is ahead
	// of h.track, it could mean there's been a silence or an other event for which we need to skip time
	// to catch up. We derive this time to skip by looking at h.carrier and wall. We take the min of the
	// two such that we don't skip if packets are arriving late. We round this difference to the nearest
	// frame duration (rtp.DefFrameDur) to ensure we skip whole frames.
	if n := (min(h.carrier, wall) - h.track).Round(rtp.DefFrameDur); n > 0 {
		h.skip.Add(n)
		skips := h.stats.Skips.Add(1)
		skipped := h.stats.SkippedMs.Add(uint64(n.Milliseconds()))

		// 15 seconds to avoid floodind the logs
		if now.Sub(h.lastLog) > 15*time.Second {
			h.lastLog = now
			h.log.Infow("timestamp skip",
				"rtpSeq", header.SequenceNumber,
				"rtpTimestamp", header.Timestamp,
				"skip", n,
				"step", step,
				"carrier", h.carrier,
				"wall", wall,
				"track", h.track,
				"reset", reset,
				"skips", skips,
				"skippedMs", skipped, // Used to get averages and figure out outliers between prints
			)
		}
		h.track += n
	}
	h.stats.BehindCarrierMs.Store((h.carrier - h.track).Milliseconds())
	h.stats.BehindWallMs.Store((wall - h.track).Milliseconds())

	// Above we compare header timestamps; here we compute the actual audio duration.
	before := h.audio.samples
	err := h.next.HandleRTP(header, payload)
	// During decoding, pcmCounter above adds the number of samples decoded to h.audio.samples. The
	// difference between the before and after sample counts is the duration of audio decoded from
	// this packet, which we add to h.track.
	h.lastDur = time.Duration(h.audio.samples-before) * time.Second / time.Duration(h.audio.SampleRate())
	h.track += h.lastDur
	return err
}
