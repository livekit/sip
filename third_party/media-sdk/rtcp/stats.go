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

package rtcp

import (
	"time"

	"github.com/pion/rtcp"
)

const (
	maxDropout  = 3000 // RFC 3550 A.1
	maxMisorder = 100
)

// ntpEpochOffset is the number of seconds between 1900-01-01 (NTP) and 1970-01-01 (Unix).
const ntpEpochOffset = 2208988800

// ToNTP converts a wall-clock time to a 64-bit NTP timestamp.
func ToNTP(t time.Time) uint64 {
	nsec := uint64(t.UnixNano())
	sec := nsec/1e9 + ntpEpochOffset
	frac := (nsec % 1e9) << 32 / 1e9
	return sec<<32 | frac
}

// middleNTP returns the middle 32 bits of an NTP timestamp, as used by LSR (RFC 3550 §6.4.1).
func middleNTP(ntp uint64) uint32 { return uint32(ntp >> 16) }

// receiverStats tracks one remote RTP source, following RFC 3550 Appendix A.
type receiverStats struct {
	ssrc      uint32
	clockRate uint32
	base      time.Time

	initialized bool
	maxSeq      uint16
	cycles      uint32
	baseSeq     uint32
	received    uint32

	expectedPrior uint32
	receivedPrior uint32

	haveTransit bool
	lastTransit int64
	jitter      float64

	lastSR   uint32    // middle 32 bits of the NTP time in the last SR from this source
	lastSRAt time.Time // when that SR arrived
}

func (s *receiverStats) resetSeq(seq uint16) {
	s.maxSeq = seq
	s.baseSeq = uint32(seq)
	s.cycles = 0
	s.received = 0
	s.expectedPrior = 0
	s.receivedPrior = 0
}

func (s *receiverStats) update(seq uint16, ts uint32, arrival time.Time) {
	if !s.initialized {
		s.initialized = true
		s.resetSeq(seq)
	} else {
		udelta := seq - s.maxSeq
		switch {
		case udelta < maxDropout:
			if seq < s.maxSeq {
				s.cycles += 1 << 16 // wrapped
			}
			s.maxSeq = seq
		case udelta <= 1<<16-maxMisorder:
			// Large jump: the source restarted its sequence.
			s.resetSeq(seq)
		default:
			// Duplicate or reordered packet; counts as received but does not move maxSeq.
		}
	}
	s.received++

	if s.clockRate == 0 {
		return
	}
	// Interarrival jitter (RFC 3550 A.8), in RTP timestamp units.
	arrivalUnits := int64(arrival.Sub(s.base).Seconds() * float64(s.clockRate))
	transit := arrivalUnits - int64(ts)
	if s.haveTransit {
		d := transit - s.lastTransit
		if d < 0 {
			d = -d
		}
		// Ignore wildly out-of-range values from timestamp wraps or source restarts.
		if d < int64(s.clockRate)*10 {
			s.jitter += (float64(d) - s.jitter) / 16
		}
	}
	s.lastTransit = transit
	s.haveTransit = true
}

func (s *receiverStats) report(now time.Time) rtcp.ReceptionReport {
	extMax := s.cycles + uint32(s.maxSeq)
	expected := extMax - s.baseSeq + 1
	lost := int64(expected) - int64(s.received)
	// Cumulative lost is a 24-bit signed field.
	if lost > 0x7fffff {
		lost = 0x7fffff
	} else if lost < -0x800000 {
		lost = -0x800000
	}

	expectedInterval := expected - s.expectedPrior
	receivedInterval := s.received - s.receivedPrior
	s.expectedPrior = expected
	s.receivedPrior = s.received
	var fraction uint8
	if lostInterval := int64(expectedInterval) - int64(receivedInterval); expectedInterval != 0 && lostInterval > 0 {
		fraction = uint8((lostInterval << 8) / int64(expectedInterval))
	}

	var dlsr uint32
	if !s.lastSRAt.IsZero() {
		dlsr = uint32(now.Sub(s.lastSRAt).Seconds() * 65536)
	}
	return rtcp.ReceptionReport{
		SSRC:               s.ssrc,
		FractionLost:       fraction,
		TotalLost:          uint32(lost) & 0xffffff,
		LastSequenceNumber: extMax,
		Jitter:             uint32(s.jitter),
		LastSenderReport:   s.lastSR,
		Delay:              dlsr,
	}
}

// senderStats tracks what we sent, to fill in sender reports.
type senderStats struct {
	packets  uint32
	octets   uint32
	lastTS   uint32
	lastWall time.Time
}

func (s *senderStats) update(ts uint32, payloadLen int, at time.Time) {
	s.packets++
	s.octets += uint32(payloadLen)
	s.lastTS = ts
	s.lastWall = at
}

// rtpTimeAt extrapolates our RTP timestamp at wall-clock time now, for the SR NTP/RTP mapping.
func (s *senderStats) rtpTimeAt(now time.Time, clockRate uint32) uint32 {
	elapsed := now.Sub(s.lastWall)
	return s.lastTS + uint32(int64(elapsed.Seconds()*float64(clockRate)))
}
