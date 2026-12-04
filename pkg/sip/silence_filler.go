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
	"fmt"
	"sync/atomic"
	"time"

	msdk "github.com/livekit/media-sdk"
	"github.com/livekit/media-sdk/rtp"
	"github.com/livekit/protocol/logger"
)

// TimestampSkip is time missing from the inbound SIP audio that the room track has not skipped yet.
// The silence filler adds to it and the room track writer takes from it.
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

// silenceFiller detects RTP timestamp discontinuities (silence suppression)
// and generates silence samples to fill the gaps before passing packets to the decoder.
// Gaps too long to fill are reported to skip instead.
type silenceFiller struct {
	maxGapSize         int
	encodedSink        rtp.HandlerCloser
	pcmSink            msdk.PCM16Writer
	rtpSamplesPerFrame int // For gap detection (based on RTP clock rate)
	pcmSamplesPerFrame int // For silence generation (based on PCM output rate)
	log                logger.Logger
	lastTS             atomic.Uint64
	lastSeq            atomic.Uint64
	packets            atomic.Uint64
	gapCount           atomic.Uint64
	gapSizeSum         atomic.Uint64
	lastPrintTime      time.Time
	skip               *TimestampSkip
	now                func() time.Time
	lastArrival        time.Time
}

type SilenceSuppressionOption func(*silenceFiller)

func WithMaxGapSize(maxGapSize int) SilenceSuppressionOption {
	return func(h *silenceFiller) {
		if maxGapSize > 0 {
			h.maxGapSize = maxGapSize
		}
	}
}

func WithTimestampSkip(skip *TimestampSkip) SilenceSuppressionOption {
	return func(h *silenceFiller) {
		h.skip = skip
	}
}

func newSilenceFiller(encodedSink rtp.HandlerCloser, pcmSink msdk.PCM16Writer, rtpClockRate int, pcmSampleRate int, log logger.Logger, options ...SilenceSuppressionOption) rtp.HandlerCloser {
	// TODO: We assume 20ms frame. We would need to adjust this when:
	// - When we add support for other frame durations.
	// - When we add support for re-INVITE sdp renegotiation (maybe, if we don't destroy this and start over).
	h := &silenceFiller{
		maxGapSize:         25, // Default max gap size
		encodedSink:        encodedSink,
		pcmSink:            pcmSink,
		rtpSamplesPerFrame: rtpClockRate / rtp.DefFramesPerSec,
		pcmSamplesPerFrame: pcmSampleRate / rtp.DefFramesPerSec,
		log:                log,
		packets:            atomic.Uint64{},
		lastSeq:            atomic.Uint64{},
		lastTS:             atomic.Uint64{},
		gapCount:           atomic.Uint64{},
		gapSizeSum:         atomic.Uint64{},
		lastPrintTime:      time.Time{},
		now:                time.Now,
	}
	for _, option := range options {
		option(h)
	}
	return h
}

func (h *silenceFiller) Close() {
	h.encodedSink.Close()
}

func (h *silenceFiller) String() string {
	return fmt.Sprintf("SilenceFiller(%d) -> %s", h.maxGapSize, h.encodedSink.String())
}

// step returns how many frames the timestamp moved since the previous packet,
// and whether the sequence numbers are contiguous.
func (h *silenceFiller) step(header *rtp.Header) (contiguous bool, frames int) {
	packets := h.packets.Add(1)
	lastSeq := uint16(h.lastSeq.Swap(uint64(header.SequenceNumber)))
	lastTS := uint32(h.lastTS.Swap(uint64(header.Timestamp)))
	if packets == 1 {
		return true, 1
	}
	// Signed, so that a timestamp going back is not taken for a gap.
	frames = int(int32(header.Timestamp-lastTS)) / h.rtpSamplesPerFrame
	return header.SequenceNumber == lastSeq+1, frames
}

func (h *silenceFiller) fillWithSilence(framesToFill int) error {
	for ; framesToFill > 0; framesToFill-- {
		silence := make(msdk.PCM16Sample, h.pcmSamplesPerFrame)
		if err := h.pcmSink.WriteSample(silence); err != nil {
			return err
		}
	}
	return nil
}

func (h *silenceFiller) HandleRTP(header *rtp.Header, payload []byte) error {
	contiguous, frames := h.step(header)
	now := h.now()
	elapsed := now.Sub(h.lastArrival)
	h.lastArrival = now
	missingFrameCount := frames - 1

	// A key characteristic of DTX or silence supression is no sequence gaps, but >1 frame TS gaps
	if contiguous && missingFrameCount > 0 && missingFrameCount <= h.maxGapSize*100 {
		//  <= h.maxGapSize * 100 done to filter out what is most likely an RTP reset
		count := h.gapCount.Add(1)
		sum := h.gapSizeSum.Add(uint64(missingFrameCount))
		if time.Since(h.lastPrintTime) > 15*time.Second {
			h.lastPrintTime = time.Now()
			h.log.Infow("timestamp gap",
				"rtpSeq", header.SequenceNumber,
				"rtpTimestamp", header.Timestamp,
				"rtpMarker", header.Marker,
				"gapCount", count,
				"gapSize", missingFrameCount,
				"gapSizeSum", sum, // Used to get averages and figure out outliers between prints
			)
		}
	}

	if contiguous && missingFrameCount > 0 && missingFrameCount <= h.maxGapSize {
		if err := h.fillWithSilence(missingFrameCount); err != nil {
			return err
		}
	} else {
		// Don't cause a flood of silence packets on too large of a gap: skip the time on the room track.
		//
		// Wallframes represents how much real time passed between the two arrivals, whereas frames represents
		// how much the carrier’s timestamp moved.
		//
		// For normal packets arrival, wallFrames = 1, frames = 1, and n = 0, so no skip is added.
		// For silences, wallFrames is large, frames is large, and n is large, so a skip is added.
		// For bursts, wallFrames is large, frames = 1, and n = 0, so no skip is added.
		wallFrames := int((elapsed + rtp.DefFrameDur/2) / rtp.DefFrameDur)
		if n := min(frames, wallFrames) - 1; n > 0 {
			h.skip.Add(time.Duration(n) * rtp.DefFrameDur)
		}
	}
	return h.encodedSink.HandleRTP(header, payload)
}
