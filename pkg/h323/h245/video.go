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

package h245

import (
	"fmt"

	"github.com/livekit/sip/pkg/h323/per"
)

// Video: H.264 as H.245 signals it (H.241), the other video capabilities only to skip them, the
// H.264 packetization of logical channels, and the video commands (fast update, flow control).

const (
	// VideoSession is the RTP session of main video.
	VideoSession = 2
	ub32         = 4294967295
)

var (
	// OIDH264 identifies H.264 as a genericVideoCapability (H.241 §8.3).
	OIDH264 = per.ParseOID("0.0.8.241.0.0.1")
	// OIDH264SingleNAL and OIDH264NonInterleaved are the H.264 RTP packetization modes 0 and 1
	// (RFC 6184), as mediaPacketization payload descriptors (H.241 Annex A).
	OIDH264SingleNAL      = per.ParseOID("0.0.8.241.0.0.0.0")
	OIDH264NonInterleaved = per.ParseOID("0.0.8.241.0.0.0.1")
)

// H.241 generic parameters of H.264.
const (
	h264ParamCustomMaxMBPS = 3
	h264ParamCustomMaxFS   = 4
	h264ParamMaxStaticMBPS = 7
	h264ParamMaxNALSize    = 9
	h264ParamProfile       = 41
	h264ParamLevel         = 42
)

// H.241 profile bits (generic parameter 41).
const (
	H264ProfileBaseline = 64
	H264ProfileMain     = 32
	H264ProfileExtended = 16
	H264ProfileHigh     = 8
)

// h241Levels maps H.241 level values to H.264 level_idc.
var h241Levels = []struct{ h241, idc int }{
	{15, 10}, {19, 9}, {22, 11}, {29, 12}, {36, 13}, {43, 20}, {50, 21}, {57, 22}, {64, 30},
	{71, 31}, {78, 32}, {85, 40}, {92, 41}, {99, 42}, {106, 50}, {113, 51}, {120, 52},
}

// LevelIDC returns the H.264 level_idc of an H.241 level value (level 1 when unknown).
func LevelIDC(h241 int) int {
	best := 10
	for _, l := range h241Levels {
		if l.h241 <= h241 && l.h241 != 19 {
			best = l.idc
		}
		if l.h241 == h241 {
			return l.idc
		}
	}
	return best
}

// H241Level returns the H.241 level value of an H.264 level_idc.
func H241Level(idc int) int {
	best := 15
	for _, l := range h241Levels {
		if l.idc == idc {
			return l.h241
		}
		if l.idc <= idc && l.h241 != 19 {
			best = l.h241
		}
	}
	return best
}

// H264 is an H.264 video capability: what an endpoint receives (capability sets) or what a
// channel carries (logical channels).
type H264 struct {
	Profiles int // H.241 profile bits
	Level    int // H.241 level value
	// MaxMBPS and MaxFS are in macroblocks per second and macroblocks (0: the level's).
	MaxMBPS int
	MaxFS   int
	// MaxStaticMBPS is in macroblocks per second (0: none).
	MaxStaticMBPS int
	// MaxNALSize is in bytes (0: none).
	MaxNALSize int
	// MaxBitRate is in bit/s (0: none given).
	MaxBitRate int
}

func (h H264) String() string {
	return fmt.Sprintf("H.264 profiles=%d level=%d (%d.%d) maxFS=%d maxMBPS=%d maxBitRate=%d",
		h.Profiles, h.Level, LevelIDC(h.Level)/10, LevelIDC(h.Level)%10, h.MaxFS, h.MaxMBPS, h.MaxBitRate)
}

// ProfileIDC is the H.264 profile_idc and constraint flags matching the profile bits, preferring
// the most constrained profile.
func (h H264) ProfileIDC() (idc, constraints byte) {
	switch {
	case h.Profiles&H264ProfileBaseline != 0:
		return 66, 0xe0 // Constrained Baseline
	case h.Profiles&H264ProfileMain != 0:
		return 77, 0x40
	case h.Profiles&H264ProfileHigh != 0:
		return 100, 0
	}
	return 66, 0xe0
}

// ProfileLevelID is the RFC 6184 profile-level-id (6 hex digits).
func (h H264) ProfileLevelID() string {
	idc, c := h.ProfileIDC()
	return fmt.Sprintf("%02x%02x%02x", idc, c, LevelIDC(h.Level))
}

// genericParam is one H.245 GenericParameter with a standard identifier and a numeric value.
type genericParam struct {
	id    int
	value uint32
	kind  int // ParameterValue alternative
}

const (
	paramLogical      = 0
	paramBooleanArray = 1
	paramUnsignedMin  = 2
	paramUnsigned32   = 4
)

func decodeGenericParams(r *per.Reader, out map[int]uint32) {
	n := r.Length()
	for i := 0; i < n && r.Err() == nil; i++ {
		decodeGenericParam(r, out)
	}
}

func decodeParameterIdentifier(r *per.Reader) int {
	idx, ext := r.Choice(4, true)
	switch {
	case ext:
		r.OpenType()
	case idx == 0:
		return int(r.Constrained(0, 127))
	case idx == 1:
		skipNonStandard(r)
	case idx == 2:
		r.OctetString(16, 16)
	default:
		r.IA5String(1, 64, "")
	}
	return -1
}

func decodeGenericParam(r *per.Reader, out map[int]uint32) {
	ext := r.Bit()
	opt := r.Preamble(1)
	id := decodeParameterIdentifier(r)
	var v uint32
	idx, vext := r.Choice(8, true)
	switch {
	case vext:
		r.OpenType()
	case idx == 0:
		v = 1
	case idx == 1:
		v = uint32(r.Constrained(0, 255))
	case idx == 2, idx == 3:
		v = uint32(r.Constrained(0, 65535))
	case idx == 4, idx == 5:
		v = uint32(r.Constrained(0, ub32))
	case idx == 6:
		r.OctetString(0, per.Unbounded)
	default:
		decodeGenericParams(r, map[int]uint32{})
	}
	if opt[0] { // supersedes
		n := r.Length()
		for i := 0; i < n && r.Err() == nil; i++ {
			decodeParameterIdentifier(r)
		}
	}
	if ext {
		r.SkipExtensions()
	}
	if id >= 0 && out != nil {
		out[id] = v
	}
}

func (p genericParam) encode(w *per.Writer) {
	w.Bit(false)
	w.Bit(false) // supersedes
	w.Choice(0, 4, true)
	w.Constrained(int64(p.id), 0, 127)
	w.Choice(p.kind, 8, true)
	switch p.kind {
	case paramLogical:
	case paramBooleanArray:
		w.Constrained(int64(p.value), 0, 255)
	case paramUnsignedMin:
		w.Constrained(int64(min(p.value, 65535)), 0, 65535)
	default:
		w.Constrained(int64(p.value), 0, ub32)
	}
}

// decodeGenericCapability decodes a GenericCapability. It returns its identifier (nil when not a
// standard one), its maxBitRate (in 100 bit/s) and its standard numeric parameters.
func decodeGenericCapability(r *per.Reader) (per.OID, uint32, map[int]uint32) {
	ext := r.Bit()
	opt := r.Preamble(5)
	var oid per.OID
	idx, cext := r.Choice(4, true)
	switch {
	case cext:
		r.OpenType()
	case idx == 0:
		oid = r.OID()
	case idx == 1:
		skipNonStandard(r)
	case idx == 2:
		r.OctetString(16, 16)
	default:
		r.IA5String(1, 64, "")
	}
	var maxBitRate uint32
	if opt[0] {
		maxBitRate = uint32(r.Constrained(0, ub32))
	}
	params := make(map[int]uint32)
	if opt[1] {
		decodeGenericParams(r, params)
	}
	if opt[2] {
		decodeGenericParams(r, params)
	}
	if opt[3] {
		r.OctetString(0, per.Unbounded)
	}
	if opt[4] {
		r.Fail(fmt.Errorf("%w: generic capability transport", ErrUnsupported))
	}
	if ext {
		r.SkipExtensions()
	}
	return oid, maxBitRate, params
}

func h264FromGeneric(maxBitRate uint32, params map[int]uint32) *H264 {
	h := &H264{
		Profiles:      int(params[h264ParamProfile]),
		Level:         int(params[h264ParamLevel]),
		MaxMBPS:       int(params[h264ParamCustomMaxMBPS]) * 500,
		MaxFS:         int(params[h264ParamCustomMaxFS]) * 256,
		MaxStaticMBPS: int(params[h264ParamMaxStaticMBPS]) * 500,
		MaxNALSize:    int(params[h264ParamMaxNALSize]),
		MaxBitRate:    int(maxBitRate) * 100,
	}
	if h.Profiles == 0 {
		h.Profiles = H264ProfileBaseline
	}
	if h.Level == 0 {
		h.Level = 15
	}
	return h
}

func (h H264) encode(w *per.Writer) {
	// genericVideoCapability: an extension alternative of VideoCapability.
	w.ChoiceExt(0, per.Encode(func(w *per.Writer) {
		params := []genericParam{
			{id: h264ParamProfile, value: uint32(h.Profiles), kind: paramBooleanArray},
			{id: h264ParamLevel, value: uint32(h.Level), kind: paramUnsignedMin},
		}
		// Parameters with a zero value are not sent (h323plus); the collapsing order is H.241's.
		if h.MaxFS > 0 {
			params = append(params, genericParam{id: h264ParamCustomMaxFS, value: uint32((h.MaxFS + 255) / 256), kind: paramUnsignedMin})
		}
		if h.MaxMBPS > 0 {
			params = append(params, genericParam{id: h264ParamCustomMaxMBPS, value: uint32((h.MaxMBPS + 499) / 500), kind: paramUnsignedMin})
		}
		if h.MaxStaticMBPS > 0 {
			params = append(params, genericParam{id: h264ParamMaxStaticMBPS, value: uint32((h.MaxStaticMBPS + 499) / 500), kind: paramUnsignedMin})
		}
		w.Bit(false)
		w.Bit(h.MaxBitRate > 0) // maxBitRate
		w.Bit(true)             // collapsing
		w.Bit(false)            // nonCollapsing
		w.Bit(false)            // nonCollapsingRaw
		w.Bit(false)            // transport
		w.Choice(0, 4, true)
		w.OID(OIDH264)
		if h.MaxBitRate > 0 {
			w.Constrained(int64((h.MaxBitRate+99)/100), 0, ub32)
		}
		w.Length(len(params))
		for _, p := range params {
			p.encode(w)
		}
	}))
}

// Video is a VideoCapability: H.264, or another one we only skip.
type Video struct {
	H264 *H264
	// Kind names a capability that is not H.264 ("h261", "h263", "extended" for H.239...).
	Kind string
}

// decodeVideo decodes a VideoCapability. Capabilities other than H.264 are skipped when they can
// be; H.262 and IS 11172 cannot, and fail.
func decodeVideo(r *per.Reader) (Video, error) {
	idx, ext := r.Choice(5, true)
	if ext {
		enc := r.OpenType()
		switch idx - 5 {
		case 0: // genericVideoCapability
			var v Video
			r.Sub(enc, func(s *per.Reader) {
				oid, br, params := decodeGenericCapability(s)
				if oid.Equal(OIDH264) {
					v.H264 = h264FromGeneric(br, params)
				} else {
					v.Kind = "generic " + oid.String()
				}
			})
			return v, r.Err()
		case 1:
			return Video{Kind: "extended"}, nil // H.239 roles
		}
		return Video{Kind: "unknown"}, nil
	}
	switch idx {
	case 0:
		skipNonStandard(r)
		return Video{Kind: "non-standard"}, nil
	case 1: // H261VideoCapability
		sext := r.Bit()
		opt := r.Preamble(2)
		if opt[0] {
			r.Constrained(1, 4)
		}
		if opt[1] {
			r.Constrained(1, 4)
		}
		r.Boolean()
		r.Constrained(1, 19200)
		r.Boolean()
		if sext {
			r.SkipExtensions()
		}
		return Video{Kind: "h261"}, r.Err()
	case 3: // H263VideoCapability
		sext := r.Bit()
		opt := r.Preamble(7)
		for i := 0; i < 5; i++ {
			if opt[i] {
				r.Constrained(1, 32)
			}
		}
		r.Constrained(1, 192400)
		r.Bits(5) // five BOOLEANs
		if opt[5] {
			r.Constrained(0, 524287)
		}
		if opt[6] {
			r.Constrained(0, 65535)
		}
		if sext {
			r.SkipExtensions()
		}
		return Video{Kind: "h263"}, r.Err()
	}
	return Video{}, fmt.Errorf("%w: video capability %d", ErrUnsupported, idx)
}

func (v Video) encode(w *per.Writer) {
	if v.H264 == nil {
		panic("h245: only H.264 video can be encoded")
	}
	v.H264.encode(w)
}

// ----------------------------------------------------------------------------------------------
// Packetization

// RTPPayloadType is a mediaPacketization rtpPayloadType: a payload format, by OID or RFC number,
// with an optional payload type.
type RTPPayloadType struct {
	OID         per.OID
	RFC         int
	PayloadType int // -1 when absent
}

// PacketizationMode is the H.264 packetization mode it names, or -1.
func (p RTPPayloadType) PacketizationMode() int {
	switch {
	case p.OID.Equal(OIDH264NonInterleaved):
		return 1
	case p.OID.Equal(OIDH264SingleNAL):
		return 0
	}
	return -1
}

func decodeRTPPayloadType(r *per.Reader) RTPPayloadType {
	ext := r.Bit()
	opt := r.Preamble(1)
	p := RTPPayloadType{PayloadType: -1}
	idx, cext := r.Choice(3, true)
	switch {
	case cext:
		r.OpenType()
	case idx == 0:
		skipNonStandard(r)
	case idx == 1:
		if r.Bit() { // outside the root range
			p.RFC = int(r.Integer())
		} else {
			p.RFC = int(r.Constrained(1, 32768))
		}
	default:
		p.OID = r.OID()
	}
	if opt[0] {
		p.PayloadType = int(r.Constrained(0, 127))
	}
	if ext {
		r.SkipExtensions()
	}
	return p
}

func (p RTPPayloadType) encode(w *per.Writer) {
	w.Bit(false)
	w.Bit(p.PayloadType >= 0)
	if p.OID != nil {
		w.Choice(2, 3, true)
		w.OID(p.OID)
	} else {
		w.Choice(1, 3, true)
		w.Bit(false)
		w.Constrained(int64(p.RFC), 1, 32768)
	}
	if p.PayloadType >= 0 {
		w.Constrained(int64(p.PayloadType), 0, 127)
	}
}

// H264Packetization is the payload descriptor of an H.264 channel in packetization mode 0 or 1.
func H264Packetization(mode, pt int) *RTPPayloadType {
	oid := OIDH264NonInterleaved
	if mode == 0 {
		oid = OIDH264SingleNAL
	}
	return &RTPPayloadType{OID: oid, PayloadType: pt}
}

// decodeH2250Capability decodes the H2250Capability of a capability set, for the payload formats
// the endpoint receives (mediaPacketizationCapability).
func decodeH2250Capability(r *per.Reader) []RTPPayloadType {
	ext := r.Bit()
	r.Constrained(0, 1023)
	for i := 0; i < 3; i++ { // multipoint capabilities
		mext := r.Bit()
		r.Bits(2)
		n := r.Length()
		for j := 0; j < n && r.Err() == nil; j++ {
			dext := r.Bit()
			dopt := r.Preamble(2)
			r.Bits(6)
			if dopt[0] || dopt[1] {
				r.Fail(fmt.Errorf("%w: data distribution capability", ErrUnsupported))
				return nil
			}
			if dext {
				r.SkipExtensions()
			}
		}
		if mext {
			r.SkipExtensions()
		}
	}
	cext := r.Bit() // mcCapability
	r.Bits(2)
	if cext {
		r.SkipExtensions()
	}
	r.Boolean() // rtcpVideoControlCapability
	var out []RTPPayloadType
	pext := r.Bit() // mediaPacketizationCapability
	r.Boolean()
	if pext {
		r.Extensions(func(i int, s *per.Reader) {
			if i != 0 {
				return
			}
			n := s.ConstrainedLength(1, 256)
			for j := 0; j < n && s.Err() == nil; j++ {
				out = append(out, decodeRTPPayloadType(s))
			}
		})
	}
	if ext {
		r.SkipExtensions()
	}
	return out
}

// ----------------------------------------------------------------------------------------------
// Commands

const (
	CmdFlowControl   = 4
	CmdMiscellaneous = 6
	// miscVideoFastUpdatePicture is the MiscellaneousCommand type asking for a picture refresh.
	miscVideoFastUpdatePicture = 5
	miscRoot                   = 10
)

// EncodeVideoFastUpdate asks the sender of a channel for a full picture (a keyframe).
func EncodeVideoFastUpdate(channel uint16) []byte {
	return encodeMessage(Command, CmdMiscellaneous, func(w *per.Writer) {
		w.Bit(false)
		w.Constrained(int64(channel), 1, 65535)
		w.Choice(miscVideoFastUpdatePicture, miscRoot, true)
	})
}

// EncodeFlowControl limits the bit rate of a channel (in bit/s; 0 lifts the limit).
func EncodeFlowControl(channel uint16, bitrate int) []byte {
	return encodeMessage(Command, CmdFlowControl, func(w *per.Writer) {
		w.Bit(false)
		w.Choice(0, 3, false)
		w.Constrained(int64(channel), 1, 65535)
		if bitrate <= 0 {
			w.Choice(1, 2, false)
			return
		}
		w.Choice(0, 2, false)
		w.Constrained(int64(min(bitrate/100, 16777215)), 0, 16777215)
	})
}

// decodeMiscellaneousCommand reads a MiscellaneousCommand: its channel, and whether it asks for a
// fast update. It reports false for complete when the command's type was not read to its end.
func decodeMiscellaneousCommand(r *per.Reader, m *Message) bool {
	ext := r.Bit()
	m.Channel = uint16(r.Constrained(1, 65535))
	idx, cext := r.Choice(miscRoot, true)
	switch {
	case cext:
		r.OpenType()
	case idx == miscVideoFastUpdatePicture:
		m.VideoFastUpdate = true
	case idx == 6: // videoFastUpdateGOB
		r.Constrained(0, 17)
		r.Constrained(1, 18)
	case idx == 7: // videoTemporalSpatialTradeOff
		r.Constrained(0, 31)
	}
	if ext {
		r.SkipExtensions()
	}
	return true
}

// decodeFlowControl reads a FlowControlCommand limiting a logical channel.
func decodeFlowControl(r *per.Reader, m *Message) {
	ext := r.Bit()
	switch idx, _ := r.Choice(3, false); idx {
	case 0:
		m.Channel = uint16(r.Constrained(1, 65535))
	case 1:
		r.Constrained(0, 65535)
	}
	fc := &FlowControl{}
	if idx, _ := r.Choice(2, false); idx == 0 {
		fc.MaxBitRate = int(r.Constrained(0, 16777215)) * 100
	}
	m.FlowControl = fc
	if ext {
		r.SkipExtensions()
	}
}

// FlowControl is a FlowControlCommand: the most a channel may send, in bit/s (0: no limit).
type FlowControl struct {
	MaxBitRate int
}
