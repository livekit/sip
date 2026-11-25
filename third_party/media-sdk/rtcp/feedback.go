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
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/pion/rtcp"
)

// RTPFB formats for temporary maximum media stream bit rate (RFC 5104 §4.2).
// pion/rtcp does not implement these, so they are decoded from rtcp.RawPacket.
const (
	FormatTMMBR uint8 = 3
	FormatTMMBN uint8 = 4
)

var errBadTMMB = errors.New("rtcp: malformed TMMBR/TMMBN packet")

// TMMBEntry is one FCI tuple of a TMMBR or TMMBN packet (RFC 5104 §4.2.1.1).
type TMMBEntry struct {
	SSRC     uint32
	Bitrate  uint64 // bits per second
	Overhead uint16 // measured per-packet overhead in bytes (9 bits)
}

// TMMB is a TMMBR (request) or TMMBN (notification) packet.
type TMMB struct {
	Format     uint8 // FormatTMMBR or FormatTMMBN
	SenderSSRC uint32
	Entries    []TMMBEntry
}

var _ rtcp.Packet = (*TMMB)(nil)

func (p *TMMB) DestinationSSRC() []uint32 {
	out := make([]uint32, 0, len(p.Entries))
	for _, e := range p.Entries {
		out = append(out, e.SSRC)
	}
	return out
}

func (p *TMMB) MarshalSize() int { return 12 + 8*len(p.Entries) }

func (p *TMMB) Marshal() ([]byte, error) {
	if p.Format != FormatTMMBR && p.Format != FormatTMMBN {
		return nil, fmt.Errorf("rtcp: invalid TMMB format %d", p.Format)
	}
	size := p.MarshalSize()
	b := make([]byte, size)
	h := rtcp.Header{
		Count:  p.Format,
		Type:   rtcp.TypeTransportSpecificFeedback,
		Length: uint16(size/4 - 1),
	}
	hb, err := h.Marshal()
	if err != nil {
		return nil, err
	}
	copy(b, hb)
	binary.BigEndian.PutUint32(b[4:], p.SenderSSRC)
	binary.BigEndian.PutUint32(b[8:], 0) // media source SSRC is unused and must be 0
	for i, e := range p.Entries {
		off := 12 + 8*i
		binary.BigEndian.PutUint32(b[off:], e.SSRC)
		exp, mantissa := encodeBitrate(e.Bitrate)
		binary.BigEndian.PutUint32(b[off+4:], uint32(exp)<<26|mantissa<<9|uint32(e.Overhead&0x1ff))
	}
	return b, nil
}

func (p *TMMB) Unmarshal(b []byte) error {
	var h rtcp.Header
	if err := h.Unmarshal(b); err != nil {
		return err
	}
	if h.Type != rtcp.TypeTransportSpecificFeedback || (h.Count != FormatTMMBR && h.Count != FormatTMMBN) {
		return errBadTMMB
	}
	size := (int(h.Length) + 1) * 4
	if len(b) < size || size < 12 || (size-12)%8 != 0 {
		return errBadTMMB
	}
	p.Format = h.Count
	p.SenderSSRC = binary.BigEndian.Uint32(b[4:])
	p.Entries = p.Entries[:0]
	for off := 12; off+8 <= size; off += 8 {
		w := binary.BigEndian.Uint32(b[off+4:])
		exp := w >> 26
		mantissa := (w >> 9) & 0x1ffff
		p.Entries = append(p.Entries, TMMBEntry{
			SSRC:     binary.BigEndian.Uint32(b[off:]),
			Bitrate:  uint64(mantissa) << exp,
			Overhead: uint16(w & 0x1ff),
		})
	}
	return nil
}

// encodeBitrate splits a bit rate into the 6-bit exponent and 17-bit mantissa used by TMMBR,
// rounding down so the encoded value never exceeds the requested one.
func encodeBitrate(bps uint64) (exp uint8, mantissa uint32) {
	for bps > 0x1ffff && exp < 63 {
		bps >>= 1
		exp++
	}
	return exp, uint32(bps)
}

// Unmarshal parses a (compound) RTCP packet like rtcp.Unmarshal, and also decodes TMMBR/TMMBN.
func Unmarshal(b []byte) ([]rtcp.Packet, error) {
	pkts, err := rtcp.Unmarshal(b)
	if err != nil {
		return nil, err
	}
	for i, p := range pkts {
		raw, ok := p.(*rtcp.RawPacket)
		if !ok {
			continue
		}
		h := raw.Header()
		if h.Type == rtcp.TypeTransportSpecificFeedback && (h.Count == FormatTMMBR || h.Count == FormatTMMBN) {
			t := new(TMMB)
			if err := t.Unmarshal(*raw); err == nil {
				pkts[i] = t
			}
		}
	}
	return pkts, nil
}
