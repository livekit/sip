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
	"encoding/binary"
	"slices"

	"github.com/pion/rtp"
)

// H.264 NAL unit types (RFC 6184 §5.4, ITU-T H.264 Table 7-1).
const (
	nalSlice  = 1
	nalIDR    = 5
	nalSEI    = 6
	nalSPS    = 7
	nalPPS    = 8
	nalAUD    = 9
	nalSTAPA  = 24
	nalFUA    = 28
	nalTypeOf = 0x1f
)

// h264Info describes what an RTP packet of an H.264 stream carries.
type h264Info struct {
	idrStart bool   // first packet of an IDR picture
	sps, pps []byte // parameter sets carried in this packet, if any
}

// inspectH264 looks at the NAL units in one RTP payload (packetization mode 0 or 1).
func inspectH264(payload []byte) h264Info {
	var info h264Info
	if len(payload) < 1 {
		return info
	}
	nal := payload[0] & nalTypeOf
	switch {
	case nal >= nalSlice && nal <= 23:
		info.note(nal, payload)
	case nal == nalSTAPA:
		// STAP-A: 1 byte header, then (16-bit size, NAL unit)*.
		b := payload[1:]
		for len(b) > 2 {
			size := int(binary.BigEndian.Uint16(b))
			b = b[2:]
			if size == 0 || size > len(b) {
				break
			}
			info.note(b[0]&nalTypeOf, b[:size])
			b = b[size:]
		}
	case nal == nalFUA:
		// FU-A: indicator, header (S|E|R|type), fragment.
		if len(payload) >= 2 && payload[1]&0x80 != 0 && payload[1]&nalTypeOf == nalIDR {
			info.idrStart = true
		}
	}
	return info
}

func (i *h264Info) note(typ byte, nal []byte) {
	switch typ {
	case nalIDR:
		i.idrStart = true
	case nalSPS:
		i.sps = nal
	case nalPPS:
		i.pps = nal
	}
}

// h264Passthrough prepares a SIP endpoint's H.264 RTP stream for forwarding without transcoding.
//
// WebRTC decoders need SPS and PPS before every IDR. Some SIP endpoints send them only once,
// or only in sprop-parameter-sets (RFC 6184 §8.1). The passthrough caches the latest parameter sets
// and injects them as a STAP-A packet ahead of an IDR that arrives without them, shifting the
// sequence numbers of later packets to make room.
//
// Packetization mode 0 packets (single NAL units) are valid mode 1 packets, so they pass unchanged.
type h264Passthrough struct {
	sps, pps []byte
	// paramsTS is the RTP timestamp of the last access unit that carried SPS and PPS.
	paramsTS     uint32
	haveParamsTS bool
	seqOffset    uint16
	injected     uint64
}

func newH264Passthrough(sprop [][]byte) *h264Passthrough {
	p := &h264Passthrough{}
	for _, ps := range sprop {
		if len(ps) == 0 {
			continue
		}
		switch ps[0] & nalTypeOf {
		case nalSPS:
			p.sps = slices.Clone(ps)
		case nalPPS:
			p.pps = slices.Clone(ps)
		}
	}
	return p
}

// process returns the packets to forward for one incoming packet: either the packet itself,
// or an injected parameter-set packet followed by it. The returned packets alias h and payload.
func (p *h264Passthrough) process(h *rtp.Header, payload []byte, out []rtp.Packet) []rtp.Packet {
	info := inspectH264(payload)
	if info.sps != nil {
		p.sps = append(p.sps[:0], info.sps...)
	}
	if info.pps != nil {
		p.pps = append(p.pps[:0], info.pps...)
	}
	if info.sps != nil || info.pps != nil {
		p.paramsTS = h.Timestamp
		p.haveParamsTS = true
	}

	out = out[:0]
	if info.idrStart && len(p.sps) != 0 && len(p.pps) != 0 && !(p.haveParamsTS && p.paramsTS == h.Timestamp) {
		params := rtp.Packet{Header: *h, Payload: p.stapA()}
		params.Marker = false
		params.SequenceNumber = h.SequenceNumber + p.seqOffset
		params.Extension = false
		params.Extensions = nil
		out = append(out, params)
		p.seqOffset++
		p.injected++
		p.paramsTS = h.Timestamp
		p.haveParamsTS = true
	}
	pkt := rtp.Packet{Header: *h, Payload: payload}
	pkt.SequenceNumber = h.SequenceNumber + p.seqOffset
	return append(out, pkt)
}

// stapA packs the cached SPS and PPS into one STAP-A payload (RFC 6184 §5.7.1).
func (p *h264Passthrough) stapA() []byte {
	// NRI of the aggregate is the highest NRI of its units.
	nri := max(p.sps[0]&0x60, p.pps[0]&0x60)
	b := make([]byte, 0, 1+2+len(p.sps)+2+len(p.pps))
	b = append(b, nri|nalSTAPA)
	b = binary.BigEndian.AppendUint16(b, uint16(len(p.sps)))
	b = append(b, p.sps...)
	b = binary.BigEndian.AppendUint16(b, uint16(len(p.pps)))
	b = append(b, p.pps...)
	return b
}
