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

package videomix

import (
	"math/rand/v2"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/rtp/codecs"
)

const (
	// rtpMTU leaves room for IP/UDP, SRTP auth tags and tunnels on the SIP leg.
	rtpMTU    = 1200
	clockRate = 90000
)

// splitAnnexB returns the NAL units of an H.264 Annex-B access unit, without start codes.
func splitAnnexB(au []byte) [][]byte {
	var nals [][]byte
	start := -1
	for i := 0; i+2 < len(au); {
		if au[i] == 0 && au[i+1] == 0 && au[i+2] == 1 {
			if start >= 0 {
				end := i
				if end > start && au[end-1] == 0 {
					end-- // 4-byte start code
				}
				if end > start {
					nals = append(nals, au[start:end])
				}
			}
			i += 3
			start = i
			continue
		}
		i++
	}
	if start >= 0 && start < len(au) {
		nals = append(nals, au[start:])
	}
	return nals
}

// h264Packetizer turns encoded access units into RTP packets of one output group.
type h264Packetizer struct {
	mode      int
	payloader codecs.H264Payloader
	seq       uint16
	tsBase    uint32
	dropped   uint64 // NAL units too large for mode 0
}

func newH264Packetizer(mode int) *h264Packetizer {
	return &h264Packetizer{
		mode:   mode,
		seq:    uint16(rand.Uint32()),
		tsBase: rand.Uint32(),
	}
}

// packetize returns the RTP packets of one access unit presented at pts.
// The marker bit is set on the last packet of the access unit (RFC 6184 §5.1).
func (p *h264Packetizer) packetize(au []byte, pts time.Duration, out []*rtp.Packet) []*rtp.Packet {
	ts := p.tsBase + uint32(pts.Seconds()*clockRate)
	var payloads [][]byte
	if p.mode == 0 {
		// Single NAL unit mode: one NAL per packet. The encoder limits slice size to fit.
		for _, nal := range splitAnnexB(au) {
			if len(nal) > rtpMTU {
				p.dropped++
				continue
			}
			payloads = append(payloads, nal)
		}
	} else {
		// FU-A fragmentation; SPS and PPS are aggregated in a STAP-A by the payloader.
		payloads = p.payloader.Payload(rtpMTU, au)
	}
	out = out[:0]
	for i, pl := range payloads {
		out = append(out, &rtp.Packet{
			Header: rtp.Header{
				Version:        2,
				SequenceNumber: p.seq,
				Timestamp:      ts,
				Marker:         i == len(payloads)-1,
			},
			Payload: pl,
		})
		p.seq++
	}
	return out
}
