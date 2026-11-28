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

// Package h245 encodes and decodes the subset of H.245 (MULTIMEDIA-SYSTEM-CONTROL, h245.asn in
// h323plus) an audio-only H.323 endpoint needs: capability exchange, master/slave
// determination, logical channels for audio, round trip delay, end of session and user input.
//
// Like pkg/h323/h225 it is written field by field over pkg/h323/per. Values we do not model
// (video, data, security capabilities...) cannot always be skipped, because PER has no lengths
// around root components: decoding then fails, and callers drop that message (a fast start
// proposal for video) or answer it generically (a capability set: only its sequence number is
// needed to acknowledge it).
package h245

import (
	"errors"
	"fmt"
	"net/netip"

	"github.com/livekit/sip/pkg/h323/per"
)

// ProtocolID is the H.245 version we announce in our capability set.
var ProtocolID = per.ParseOID("0.0.8.245.0.7")

// Kind is the alternative of MultimediaSystemControlMessage.
type Kind int

const (
	Request Kind = iota
	Response
	Command
	Indication
)

// Message types, by kind. Extension alternatives are numbered after the root ones.
const (
	ReqNonStandard     = 0
	ReqMSD             = 1
	ReqTCS             = 2
	ReqOLC             = 3
	ReqCLC             = 4
	ReqChannelClose    = 5
	ReqRoundTripDelay  = 9
	reqRoot            = 11
	RespMSDAck         = 1
	RespMSDReject      = 2
	RespTCSAck         = 3
	RespTCSReject      = 4
	RespOLCAck         = 5
	RespOLCReject      = 6
	RespCLCAck         = 7
	RespRoundTripDelay = 16
	respRoot           = 19
	CmdEndSession      = 5
	cmdRoot            = 7
	IndFNU             = 1
	IndOLCConfirm      = 4
	IndUserInput       = 13
	indRoot            = 14
)

var roots = [4]int{reqRoot, respRoot, cmdRoot, indRoot}

// Message is one H.245 PDU. Only the field matching its type is set.
type Message struct {
	Kind Kind
	Type int
	// Raw is the PDU as received.
	Raw []byte

	MSD        *MasterSlaveDetermination
	MSDAck     *MasterSlaveDeterminationAck
	TCS        *TerminalCapabilitySet
	SeqNum     uint8 // TCSAck, RoundTripDelay request/response
	OLC        *OpenLogicalChannel
	OLCAck     *OpenLogicalChannelAck
	OLCReject  *OpenLogicalChannelReject
	Channel    uint16 // CloseLogicalChannel, CloseLogicalChannelAck
	EndSession bool
	UserInput  string
}

func (m *Message) String() string {
	names := map[Kind]map[int]string{
		Request:    {ReqNonStandard: "NonStandardRequest", ReqMSD: "MasterSlaveDetermination", ReqTCS: "TerminalCapabilitySet", ReqOLC: "OpenLogicalChannel", ReqCLC: "CloseLogicalChannel", ReqChannelClose: "RequestChannelClose", ReqRoundTripDelay: "RoundTripDelayRequest"},
		Response:   {RespMSDAck: "MasterSlaveDeterminationAck", RespMSDReject: "MasterSlaveDeterminationReject", RespTCSAck: "TerminalCapabilitySetAck", RespTCSReject: "TerminalCapabilitySetReject", RespOLCAck: "OpenLogicalChannelAck", RespOLCReject: "OpenLogicalChannelReject", RespCLCAck: "CloseLogicalChannelAck", RespRoundTripDelay: "RoundTripDelayResponse"},
		Command:    {CmdEndSession: "EndSessionCommand"},
		Indication: {IndFNU: "FunctionNotUnderstood", IndOLCConfirm: "OpenLogicalChannelConfirm", IndUserInput: "UserInputIndication"},
	}
	if n, ok := names[m.Kind][m.Type]; ok {
		return n
	}
	return fmt.Sprintf("%s-%d", [...]string{"request", "response", "command", "indication"}[m.Kind], m.Type)
}

// ----------------------------------------------------------------------------------------------
// Addresses

// decodeTransportAddress decodes H.245's TransportAddress. Non-IP addresses decode to an
// invalid AddrPort.
func decodeTransportAddress(r *per.Reader) netip.AddrPort {
	idx, ext := r.Choice(2, true)
	if ext {
		r.OpenType()
		return netip.AddrPort{}
	}
	if idx == 1 { // multicastAddress
		midx, mext := r.Choice(2, true)
		if mext {
			r.OpenType()
			return netip.AddrPort{}
		}
		sext := r.Bit()
		size := 4
		if midx == 1 {
			size = 16
		}
		r.OctetString(size, size)
		r.Constrained(0, 65535)
		if sext {
			r.SkipExtensions()
		}
		return netip.AddrPort{}
	}
	uidx, uext := r.Choice(5, true)
	if uext {
		r.OpenType()
		return netip.AddrPort{}
	}
	switch uidx {
	case 0, 2: // iPAddress, iP6Address
		sext := r.Bit()
		size := 4
		if uidx == 2 {
			size = 16
		}
		ip := r.OctetString(size, size)
		port := r.Constrained(0, 65535)
		if sext {
			r.SkipExtensions()
		}
		if r.Err() != nil {
			return netip.AddrPort{}
		}
		a, _ := netip.AddrFromSlice(ip)
		return netip.AddrPortFrom(a, uint16(port))
	case 1: // iPXAddress
		sext := r.Bit()
		r.OctetString(6, 6)
		r.OctetString(4, 4)
		r.OctetString(2, 2)
		if sext {
			r.SkipExtensions()
		}
	case 3: // netBios
		r.OctetString(16, 16)
	case 4: // iPSourceRouteAddress
		sext := r.Bit()
		r.Choice(2, false)
		r.OctetString(4, 4)
		r.Constrained(0, 65535)
		n := r.Length()
		for i := 0; i < n && r.Err() == nil; i++ {
			r.OctetString(4, 4)
		}
		if sext {
			r.SkipExtensions()
		}
	}
	return netip.AddrPort{}
}

func encodeTransportAddress(w *per.Writer, a netip.AddrPort) {
	w.Choice(0, 2, true) // unicastAddress
	ip := a.Addr().Unmap()
	if ip.Is4() || !ip.IsValid() {
		b := ip.As4()
		w.Choice(0, 5, true)
		w.Bit(false)
		w.OctetString(b[:], 4, 4)
	} else {
		b := ip.As16()
		w.Choice(2, 5, true)
		w.Bit(false)
		w.OctetString(b[:], 16, 16)
	}
	w.Constrained(int64(a.Port()), 0, 65535)
}

// skipNonStandard skips H.245's NonStandardParameter (whose identifier CHOICE, unlike H.225's,
// is not extensible).
func skipNonStandard(r *per.Reader) {
	if idx, _ := r.Choice(2, false); idx == 0 {
		r.OID()
	} else {
		r.Constrained(0, 255)
		r.Constrained(0, 255)
		r.Constrained(0, 65535)
	}
	r.OctetString(0, per.Unbounded)
}

// ----------------------------------------------------------------------------------------------
// Audio capabilities

// AudioCodec is an AudioCapability alternative.
type AudioCodec int

const (
	AudioNonStandard AudioCodec = 0
	G711Alaw64k      AudioCodec = 1
	G711Ulaw64k      AudioCodec = 3
	G722_64k         AudioCodec = 5
	audioRoot                   = 14
	// AudioOther is any extension alternative (G.722.1, AAC-LD, ... as genericAudioCapability).
	AudioOther AudioCodec = -1
)

func (c AudioCodec) String() string {
	switch c {
	case G711Alaw64k:
		return "G.711 A-law"
	case G711Ulaw64k:
		return "G.711 µ-law"
	case G722_64k:
		return "G.722"
	case AudioNonStandard:
		return "non-standard"
	}
	return fmt.Sprintf("audio-%d", int(c))
}

// Audio is an AudioCapability.
type Audio struct {
	Codec AudioCodec
	// Frames is the INTEGER(1..256) of the G.711/G.722 alternatives: milliseconds of audio per
	// packet (the largest the receiver accepts).
	Frames int
}

// ErrUnsupported is returned for values this package cannot decode.
var ErrUnsupported = errors.New("h245: unsupported value")

func decodeAudio(r *per.Reader) (Audio, error) {
	idx, ext := r.Choice(audioRoot, true)
	if ext {
		r.OpenType()
		return Audio{Codec: AudioOther}, nil
	}
	switch idx {
	case 0:
		skipNonStandard(r)
		return Audio{Codec: AudioNonStandard}, nil
	case 1, 2, 3, 4, 5, 6, 7, 9, 10, 11:
		return Audio{Codec: AudioCodec(idx), Frames: int(r.Constrained(1, 256))}, nil
	case 8: // g7231
		f := r.Constrained(1, 256)
		r.Boolean()
		return Audio{Codec: AudioCodec(idx), Frames: int(f)}, nil
	}
	return Audio{}, ErrUnsupported // IS11172/IS13818 audio
}

func (a Audio) encode(w *per.Writer) {
	w.Choice(int(a.Codec), audioRoot, true)
	w.Constrained(int64(max(1, min(a.Frames, 256))), 1, 256)
}

// DataType of a logical channel.
type DataType struct {
	Null  bool
	Audio *Audio
}

func decodeDataType(r *per.Reader) (DataType, error) {
	idx, ext := r.Choice(6, true)
	if ext {
		r.OpenType()
		return DataType{}, ErrUnsupported
	}
	switch idx {
	case 1:
		return DataType{Null: true}, nil
	case 3:
		a, err := decodeAudio(r)
		if err != nil {
			return DataType{}, err
		}
		return DataType{Audio: &a}, nil
	case 0:
		skipNonStandard(r)
	}
	return DataType{}, ErrUnsupported // video, data, encryption
}

func (d DataType) encode(w *per.Writer) {
	if d.Audio == nil {
		w.Choice(1, 6, true) // nullData
		return
	}
	w.Choice(3, 6, true)
	d.Audio.encode(w)
}

// ----------------------------------------------------------------------------------------------
// Logical channels

// ChannelParams are H2250LogicalChannelParameters: where RTP and RTCP go.
type ChannelParams struct {
	SessionID           int
	MediaChannel        netip.AddrPort // RTP
	MediaControlChannel netip.AddrPort // RTCP
	DynamicPayloadType  int            // 0 when absent
	// SilenceSuppression is sent (FALSE) when set, as h323plus does on transmit channels.
	SilenceSuppression bool
}

func decodeChannelParams(r *per.Reader) ChannelParams {
	ext := r.Bit()
	opt := r.Preamble(10)
	var p ChannelParams
	if opt[0] {
		n := r.Length()
		for i := 0; i < n && r.Err() == nil; i++ {
			skipNonStandard(r)
		}
	}
	p.SessionID = int(r.Constrained(0, 255))
	if opt[1] {
		r.Constrained(1, 255)
	}
	if opt[2] {
		p.MediaChannel = decodeTransportAddress(r)
	}
	if opt[3] {
		r.Boolean()
	}
	if opt[4] {
		p.MediaControlChannel = decodeTransportAddress(r)
	}
	if opt[5] {
		r.Boolean()
	}
	if opt[6] {
		p.SilenceSuppression = true
		r.Boolean()
	}
	if opt[7] { // destination TerminalLabel
		lext := r.Bit()
		r.Constrained(0, 192)
		r.Constrained(0, 192)
		if lext {
			r.SkipExtensions()
		}
	}
	if opt[8] {
		p.DynamicPayloadType = int(r.Constrained(96, 127))
	}
	if opt[9] {
		if _, cext := r.Choice(1, true); cext {
			r.OpenType()
		}
	}
	if ext {
		r.SkipExtensions()
	}
	return p
}

func (p ChannelParams) encode(w *per.Writer) {
	w.Bit(false)
	w.Bit(false)                           // nonStandard
	w.Bit(false)                           // associatedSessionID
	w.Bit(p.MediaChannel.IsValid())        // mediaChannel
	w.Bit(true)                            // mediaGuaranteedDelivery
	w.Bit(p.MediaControlChannel.IsValid()) // mediaControlChannel
	w.Bit(false)                           // mediaControlGuaranteedDelivery
	w.Bit(p.SilenceSuppression)            // silenceSuppression
	w.Bit(false)                           // destination
	w.Bit(p.DynamicPayloadType != 0)       // dynamicRTPPayloadType
	w.Bit(false)                           // mediaPacketization
	w.Constrained(int64(p.SessionID), 0, 255)
	if p.MediaChannel.IsValid() {
		encodeTransportAddress(w, p.MediaChannel)
	}
	w.Boolean(false)
	if p.MediaControlChannel.IsValid() {
		encodeTransportAddress(w, p.MediaControlChannel)
	}
	if p.SilenceSuppression {
		w.Boolean(false)
	}
	if p.DynamicPayloadType != 0 {
		w.Constrained(int64(p.DynamicPayloadType), 96, 127)
	}
}

// OpenLogicalChannel opens a unidirectional media channel (forward), with the parameters of the
// opposite direction (reverse) for bidirectional channels and fast start proposals.
type OpenLogicalChannel struct {
	Channel uint16
	Forward DataType
	// ForwardParams are nil when multiplexParameters is "none" (fast start transmit proposals).
	ForwardParams *ChannelParams
	Reverse       *DataType
	ReverseParams *ChannelParams
}

// DecodeOpenLogicalChannel decodes an OpenLogicalChannel (a fast start element).
func DecodeOpenLogicalChannel(b []byte) (*OpenLogicalChannel, error) {
	r := per.NewReader(b)
	olc, err := decodeOLC(r)
	if err != nil {
		return nil, err
	}
	return olc, r.Err()
}

func decodeOLC(r *per.Reader) (*OpenLogicalChannel, error) {
	ext := r.Bit()
	opt := r.Preamble(1)
	m := &OpenLogicalChannel{Channel: uint16(r.Constrained(1, 65535))}

	fext := r.Bit()
	if r.Bit() { // portNumber
		r.Constrained(0, 65535)
	}
	dt, err := decodeDataType(r)
	if err != nil {
		return nil, err
	}
	m.Forward = dt
	switch idx, cext := r.Choice(3, true); {
	case cext && idx == 3: // h2250LogicalChannelParameters
		r.Sub(r.OpenType(), func(s *per.Reader) {
			p := decodeChannelParams(s)
			m.ForwardParams = &p
		})
	case cext: // none
		r.OpenType()
	default:
		return nil, ErrUnsupported // H.222, H.223, V.76
	}
	if fext {
		r.SkipExtensions()
	}

	if opt[0] {
		rext := r.Bit()
		ropt := r.Preamble(1)
		dt, err := decodeDataType(r)
		if err != nil {
			return nil, err
		}
		m.Reverse = &dt
		if ropt[0] {
			switch idx, cext := r.Choice(2, true); {
			case cext && idx == 2:
				r.Sub(r.OpenType(), func(s *per.Reader) {
					p := decodeChannelParams(s)
					m.ReverseParams = &p
				})
			case cext:
				r.OpenType()
			default:
				return nil, ErrUnsupported
			}
		}
		if rext {
			r.SkipExtensions()
		}
	}
	if ext {
		r.SkipExtensions()
	}
	return m, r.Err()
}

func (m *OpenLogicalChannel) encode(w *per.Writer) {
	w.Bit(false)
	w.Bit(m.Reverse != nil)
	w.Constrained(int64(m.Channel), 1, 65535)

	w.Bit(false) // forward: no extensions
	w.Bit(false) // portNumber
	m.Forward.encode(w)
	if m.ForwardParams != nil {
		w.ChoiceExt(0, per.Encode(m.ForwardParams.encode))
	} else {
		w.ChoiceExt(1, []byte{0}) // none
	}

	if m.Reverse != nil {
		w.Bit(false)
		w.Bit(m.ReverseParams != nil)
		m.Reverse.encode(w)
		if m.ReverseParams != nil {
			w.ChoiceExt(0, per.Encode(m.ReverseParams.encode))
		}
	}
}

// Encode returns the OLC alone, as a fast start element.
func (m *OpenLogicalChannel) Encode() []byte { return per.Encode(m.encode) }

// OpenLogicalChannelAck accepts an OLC, giving where to send its media.
type OpenLogicalChannelAck struct {
	Channel             uint16
	SessionID           int
	MediaChannel        netip.AddrPort
	MediaControlChannel netip.AddrPort
}

func decodeOLCAck(r *per.Reader) *OpenLogicalChannelAck {
	ext := r.Bit()
	opt := r.Preamble(1)
	m := &OpenLogicalChannelAck{Channel: uint16(r.Constrained(1, 65535))}
	if opt[0] { // reverseLogicalChannelParameters
		rext := r.Bit()
		ropt := r.Preamble(2)
		r.Constrained(1, 65535)
		if ropt[0] {
			r.Constrained(0, 65535)
		}
		if ropt[1] {
			if _, cext := r.Choice(1, true); cext {
				r.OpenType()
			} else {
				r.Fail(ErrUnsupported) // H.222
			}
		}
		if rext {
			r.SkipExtensions()
		}
	}
	if ext {
		r.Extensions(func(i int, s *per.Reader) {
			if i != 1 { // forwardMultiplexAckParameters
				return
			}
			if _, cext := s.Choice(1, true); cext {
				return
			}
			aext := s.Bit()
			aopt := s.Preamble(5)
			if aopt[0] {
				n := s.Length()
				for j := 0; j < n && s.Err() == nil; j++ {
					skipNonStandard(s)
				}
			}
			if aopt[1] {
				m.SessionID = int(s.Constrained(1, 255))
			}
			if aopt[2] {
				m.MediaChannel = decodeTransportAddress(s)
			}
			if aopt[3] {
				m.MediaControlChannel = decodeTransportAddress(s)
			}
			if aopt[4] {
				s.Constrained(96, 127)
			}
			if aext {
				s.SkipExtensions()
			}
		})
	}
	return m
}

func (m *OpenLogicalChannelAck) encode(w *per.Writer) {
	ack := per.Encode(func(w *per.Writer) {
		w.Choice(0, 1, true) // h2250LogicalChannelAckParameters
		w.Bit(false)
		w.Bit(false) // nonStandard
		w.Bit(m.SessionID > 0)
		w.Bit(m.MediaChannel.IsValid())
		w.Bit(m.MediaControlChannel.IsValid())
		w.Bit(false) // dynamicRTPPayloadType
		if m.SessionID > 0 {
			w.Constrained(int64(m.SessionID), 1, 255)
		}
		if m.MediaChannel.IsValid() {
			encodeTransportAddress(w, m.MediaChannel)
		}
		if m.MediaControlChannel.IsValid() {
			encodeTransportAddress(w, m.MediaControlChannel)
		}
	})
	w.Bit(true)
	w.Bit(false) // reverseLogicalChannelParameters
	w.Constrained(int64(m.Channel), 1, 65535)
	w.Extensions([][]byte{nil, ack})
}

// OLCReject causes.
const (
	OLCRejectUnspecified          = 0
	OLCRejectDataTypeNotSupported = 2
	olcRejectRoot                 = 6
)

// OpenLogicalChannelReject refuses an OLC.
type OpenLogicalChannelReject struct {
	Channel uint16
	Cause   int
}

func (m *OpenLogicalChannelReject) encode(w *per.Writer) {
	w.Bit(false)
	w.Constrained(int64(m.Channel), 1, 65535)
	w.Choice(m.Cause, olcRejectRoot, true)
}

// ----------------------------------------------------------------------------------------------
// Master/slave determination

// TerminalTypeTerminal is the terminalType of a terminal without an MC. We announce less, so the
// endpoint is master: we never need to resolve conflicts it would care about.
const (
	TerminalTypeTerminal = 50
	TerminalTypeOurs     = 40
)

// MasterSlaveDetermination starts the determination.
type MasterSlaveDetermination struct {
	TerminalType              int
	StatusDeterminationNumber uint32
}

func (m *MasterSlaveDetermination) encode(w *per.Writer) {
	w.Bit(false)
	w.Constrained(int64(m.TerminalType), 0, 255)
	w.Constrained(int64(m.StatusDeterminationNumber&0xffffff), 0, 16777215)
}

// MasterSlaveDeterminationAck gives the decision: Master reports that the receiver of the
// message is the master.
type MasterSlaveDeterminationAck struct {
	Master bool
}

// Determine runs H.245's determination against a received MSD: it reports whether we are
// master, and false for ok when the result is indeterminate.
func Determine(local, remote MasterSlaveDetermination) (master, ok bool) {
	switch {
	case local.TerminalType > remote.TerminalType:
		return true, true
	case local.TerminalType < remote.TerminalType:
		return false, true
	}
	diff := (remote.StatusDeterminationNumber - local.StatusDeterminationNumber) & 0xffffff
	if diff == 0 || diff == 0x800000 {
		return false, false
	}
	return diff < 0x800000, true
}

// ----------------------------------------------------------------------------------------------
// Capability sets

// TerminalCapabilitySet. Received sets are only decoded up to their sequence number: that is
// all an acknowledgement needs.
type TerminalCapabilitySet struct {
	SeqNum uint8
	// Audio are the receive audio capabilities we announce (encoding only).
	Audio []Audio
	// TelephoneEventPT announces RFC 2833 telephone events with this payload type (0: none).
	TelephoneEventPT int
}

func decodeTCS(r *per.Reader) *TerminalCapabilitySet {
	r.Bit()
	r.Preamble(3)
	return &TerminalCapabilitySet{SeqNum: uint8(r.Constrained(0, 255))}
}

func encodeMultipoint(w *per.Writer) {
	w.Bit(false)
	w.Boolean(false) // multicastCapability
	w.Boolean(false) // multiUniCastConference
	w.Length(1)      // mediaDistributionCapability
	w.Bit(false)
	w.Bits(0, 2) // centralizedData, distributedData
	w.Bits(0, 6) // six BOOLEANs
}

func encodeH2250Capability(w *per.Writer) {
	w.Bit(false)
	w.Constrained(250, 0, 1023) // maximumAudioDelayJitter, ms
	encodeMultipoint(w)         // receive
	encodeMultipoint(w)         // transmit
	encodeMultipoint(w)         // receive and transmit
	w.Bit(false)                // mcCapability
	w.Boolean(false)
	w.Boolean(false)
	w.Boolean(false) // rtcpVideoControlCapability
	w.Bit(false)     // mediaPacketizationCapability
	w.Boolean(false)
}

func (m *TerminalCapabilitySet) encode(w *per.Writer) {
	n := len(m.Audio)
	if m.TelephoneEventPT != 0 {
		n++
	}
	w.Bit(false)
	w.Bit(true) // multiplexCapability
	w.Bit(n > 0)
	w.Bit(n > 0)
	w.Constrained(int64(m.SeqNum), 0, 255)
	w.OID(ProtocolID)
	w.ChoiceExt(0, per.Encode(encodeH2250Capability)) // h2250Capability
	if n == 0 {
		return
	}
	w.ConstrainedLength(n, 1, 256)
	for i, a := range m.Audio {
		w.Bit(true) // capability present
		w.Constrained(int64(i+1), 1, 65535)
		w.Choice(4, 12, true) // receiveAudioCapability
		a.encode(w)
	}
	if m.TelephoneEventPT != 0 {
		w.Bit(true)
		w.Constrained(int64(n), 1, 65535)
		w.ChoiceExt(10, per.Encode(func(w *per.Writer) { // receiveRTPAudioTelephonyEventCapability
			w.Bit(false)
			w.Constrained(int64(m.TelephoneEventPT), 96, 127)
			w.OctetString([]byte("0-16"), 0, per.Unbounded) // GeneralString
		}))
	}
	// One descriptor: any one of the audio codecs, together with telephone events.
	w.ConstrainedLength(1, 1, 256)
	w.Bit(true)
	w.Constrained(1, 0, 255)
	sets := 0
	if len(m.Audio) > 0 {
		sets++
	}
	if m.TelephoneEventPT != 0 {
		sets++
	}
	w.ConstrainedLength(sets, 1, 256)
	if len(m.Audio) > 0 {
		w.ConstrainedLength(len(m.Audio), 1, 256)
		for i := range m.Audio {
			w.Constrained(int64(i+1), 1, 65535)
		}
	}
	if m.TelephoneEventPT != 0 {
		w.ConstrainedLength(1, 1, 256)
		w.Constrained(int64(n), 1, 65535)
	}
}

// ----------------------------------------------------------------------------------------------
// Decoding and encoding messages

func init() {
	per.RegisterAlphabet(signalAlphabet)
}

const signalAlphabet = "0123456789#*ABCD!"

func decodeUserInput(r *per.Reader) string {
	idx, ext := r.Choice(2, true)
	if !ext {
		if idx == 0 {
			skipNonStandard(r)
			return ""
		}
		return string(r.OctetString(0, per.Unbounded)) // alphanumeric GeneralString
	}
	enc := r.OpenType()
	var out string
	switch idx - 2 {
	case 1: // signal
		r.Sub(enc, func(s *per.Reader) {
			s.Bit()
			s.Preamble(2)
			out = s.IA5String(1, 1, signalAlphabet)
		})
	case 3: // extendedAlphanumeric
		r.Sub(enc, func(s *per.Reader) {
			s.Bit()
			s.Preamble(1)
			out = string(s.OctetString(0, per.Unbounded))
		})
	}
	return out
}

// decodeOne decodes one PDU. complete reports whether all of it was read, so that another PDU
// may follow.
func decodeOne(r *per.Reader) (m *Message, complete bool, err error) {
	kind, ext := r.Choice(4, true)
	if ext {
		r.OpenType()
		return &Message{Kind: Kind(kind), Type: -1}, true, r.Err()
	}
	m = &Message{Kind: Kind(kind)}
	typ, text := r.Choice(roots[kind], true)
	m.Type = typ
	if text {
		r.OpenType()
	} else {
		switch {
		case m.Kind == Request && typ == ReqMSD:
			sext := r.Bit()
			m.MSD = &MasterSlaveDetermination{
				TerminalType:              int(r.Constrained(0, 255)),
				StatusDeterminationNumber: uint32(r.Constrained(0, 16777215)),
			}
			if sext {
				r.SkipExtensions()
			}
		case m.Kind == Request && typ == ReqTCS:
			// Only the sequence number is decoded; the rest cannot be skipped, so decoding
			// stops here and the remaining bits are discarded with the PDU.
			m.TCS = decodeTCS(r)
			return m, false, r.Err()
		case m.Kind == Request && typ == ReqOLC:
			olc, err := decodeOLC(r)
			if err != nil {
				return m, false, err
			}
			m.OLC = olc
		case m.Kind == Request && typ == ReqCLC:
			sext := r.Bit()
			m.Channel = uint16(r.Constrained(1, 65535))
			r.Choice(2, false)
			if sext {
				r.SkipExtensions()
			}
		case m.Kind == Request && typ == ReqRoundTripDelay,
			m.Kind == Response && typ == RespRoundTripDelay,
			m.Kind == Response && typ == RespTCSAck:
			sext := r.Bit()
			m.SeqNum = uint8(r.Constrained(0, 255))
			if sext {
				r.SkipExtensions()
			}
		case m.Kind == Response && typ == RespMSDAck:
			sext := r.Bit()
			d, _ := r.Choice(2, false)
			m.MSDAck = &MasterSlaveDeterminationAck{Master: d == 0}
			if sext {
				r.SkipExtensions()
			}
		case m.Kind == Response && typ == RespOLCAck:
			m.OLCAck = decodeOLCAck(r)
		case m.Kind == Response && typ == RespOLCReject:
			sext := r.Bit()
			m.OLCReject = &OpenLogicalChannelReject{Channel: uint16(r.Constrained(1, 65535))}
			if c, cext := r.Choice(olcRejectRoot, true); cext {
				r.OpenType()
				m.OLCReject.Cause = c
			} else {
				m.OLCReject.Cause = c
			}
			if sext {
				r.SkipExtensions()
			}
		case m.Kind == Response && typ == RespCLCAck:
			sext := r.Bit()
			m.Channel = uint16(r.Constrained(1, 65535))
			if sext {
				r.SkipExtensions()
			}
		case m.Kind == Command && typ == CmdEndSession:
			m.EndSession = true
			return m, false, r.Err() // its contents do not matter
		case m.Kind == Indication && typ == IndUserInput:
			m.UserInput = decodeUserInput(r)
		default:
			// Not modelled: callers answer requests with FunctionNotUnderstood.
			return m, false, nil
		}
	}
	return m, true, r.Err()
}

// Decode decodes the H.245 messages of one tunnelled h245Control element (or one TCP H.245
// packet). Several byte-aligned messages may follow one another. A message that is not fully
// modelled (a capability set, an unknown request) ends the decoding, as what follows it cannot
// be found; its Raw holds the rest of the buffer.
func Decode(b []byte) ([]*Message, error) {
	var out []*Message
	r := per.NewReader(b)
	for r.Remaining() >= 8 {
		start := r.BitPos() / 8
		m, complete, err := decodeOne(r)
		if m != nil {
			out = append(out, m)
			m.Raw = b[start:]
		}
		if err != nil {
			return out, err
		}
		if !complete {
			break
		}
		r.Align()
		m.Raw = b[start : r.BitPos()/8]
	}
	if len(out) == 0 {
		return nil, errors.New("h245: empty message")
	}
	return out, nil
}

func encodeMessage(kind Kind, typ int, body func(w *per.Writer)) []byte {
	return per.Encode(func(w *per.Writer) {
		w.Choice(int(kind), 4, true)
		w.Choice(typ, roots[kind], true)
		body(w)
	})
}

// EncodeMSD encodes a MasterSlaveDetermination request.
func EncodeMSD(m MasterSlaveDetermination) []byte {
	return encodeMessage(Request, ReqMSD, m.encode)
}

// EncodeMSDAck encodes a MasterSlaveDeterminationAck; master is the receiver's role.
func EncodeMSDAck(master bool) []byte {
	return encodeMessage(Response, RespMSDAck, func(w *per.Writer) {
		w.Bit(false)
		if master {
			w.Choice(0, 2, false)
		} else {
			w.Choice(1, 2, false)
		}
	})
}

// EncodeTCS encodes a TerminalCapabilitySet.
func EncodeTCS(m *TerminalCapabilitySet) []byte {
	return encodeMessage(Request, ReqTCS, m.encode)
}

// EncodeTCSAck acknowledges a capability set.
func EncodeTCSAck(seq uint8) []byte {
	return encodeMessage(Response, RespTCSAck, func(w *per.Writer) {
		w.Bit(false)
		w.Constrained(int64(seq), 0, 255)
	})
}

// EncodeOLC encodes an OpenLogicalChannel request.
func EncodeOLC(m *OpenLogicalChannel) []byte {
	return encodeMessage(Request, ReqOLC, m.encode)
}

// EncodeOLCAck encodes an OpenLogicalChannelAck.
func EncodeOLCAck(m *OpenLogicalChannelAck) []byte {
	return encodeMessage(Response, RespOLCAck, m.encode)
}

// EncodeOLCReject encodes an OpenLogicalChannelReject.
func EncodeOLCReject(channel uint16, cause int) []byte {
	m := &OpenLogicalChannelReject{Channel: channel, Cause: cause}
	return encodeMessage(Response, RespOLCReject, m.encode)
}

// EncodeCLC closes one of our logical channels.
func EncodeCLC(channel uint16) []byte {
	return encodeMessage(Request, ReqCLC, func(w *per.Writer) {
		w.Bit(false)
		w.Constrained(int64(channel), 1, 65535)
		w.Choice(0, 2, false) // source: user
	})
}

// EncodeCLCAck acknowledges the close of a logical channel.
func EncodeCLCAck(channel uint16) []byte {
	return encodeMessage(Response, RespCLCAck, func(w *per.Writer) {
		w.Bit(false)
		w.Constrained(int64(channel), 1, 65535)
	})
}

// EncodeRoundTripDelayResponse answers a RoundTripDelayRequest.
func EncodeRoundTripDelayResponse(seq uint8) []byte {
	return encodeMessage(Response, RespRoundTripDelay, func(w *per.Writer) {
		w.Bit(false)
		w.Constrained(int64(seq), 0, 255)
	})
}

// EncodeRoundTripDelayRequest asks for a RoundTripDelayResponse.
func EncodeRoundTripDelayRequest(seq uint8) []byte {
	return encodeMessage(Request, ReqRoundTripDelay, func(w *per.Writer) {
		w.Bit(false)
		w.Constrained(int64(seq), 0, 255)
	})
}

// EncodeEndSession encodes EndSessionCommand(disconnect).
func EncodeEndSession() []byte {
	return encodeMessage(Command, CmdEndSession, func(w *per.Writer) {
		w.Choice(1, 3, true)
	})
}

// EncodeUserInput sends a digit as UserInputIndication alphanumeric.
func EncodeUserInput(s string) []byte {
	return encodeMessage(Indication, IndUserInput, func(w *per.Writer) {
		w.Choice(1, 2, true)
		w.OctetString([]byte(s), 0, per.Unbounded)
	})
}

// EncodeFunctionNotUnderstood answers a request, response or command we do not handle, quoting
// it. Indications are never answered.
func EncodeFunctionNotUnderstood(m *Message) ([]byte, bool) {
	if m.Kind == Indication || len(m.Raw) == 0 {
		return nil, false
	}
	return per.Encode(func(w *per.Writer) {
		w.Choice(int(Indication), 4, true)
		w.Choice(IndFNU, indRoot, true)
		w.Choice(int(m.Kind), 3, false)
		// The quoted message is the original one without its top-level CHOICE index (3 bits).
		r := per.NewReader(m.Raw)
		r.Bits(3)
		for r.Remaining() > 0 {
			n := min(r.Remaining(), 32)
			w.Bits(r.Bits(n), n)
		}
	}), true
}
