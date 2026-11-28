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

// Package q931 frames H.225.0 call signalling: Q.931 messages (as profiled by H.225.0) carried
// in TPKT packets (RFC 1006) over TCP, port 1720.
//
// It follows h323plus (src/q931.cxx, src/transports.cxx).
package q931

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
)

// MessageType is a Q.931 message type.
type MessageType byte

const (
	Alerting        MessageType = 0x01
	CallProceeding  MessageType = 0x02
	Progress        MessageType = 0x03
	Setup           MessageType = 0x05
	Connect         MessageType = 0x07
	SetupAck        MessageType = 0x0D
	ReleaseComplete MessageType = 0x5A
	Facility        MessageType = 0x62
	Notify          MessageType = 0x6E
	StatusEnquiry   MessageType = 0x75
	Information     MessageType = 0x7B
	Status          MessageType = 0x7D
)

func (t MessageType) String() string {
	switch t {
	case Alerting:
		return "Alerting"
	case CallProceeding:
		return "CallProceeding"
	case Progress:
		return "Progress"
	case Setup:
		return "Setup"
	case Connect:
		return "Connect"
	case SetupAck:
		return "SetupAck"
	case ReleaseComplete:
		return "ReleaseComplete"
	case Facility:
		return "Facility"
	case Notify:
		return "Notify"
	case StatusEnquiry:
		return "StatusEnquiry"
	case Information:
		return "Information"
	case Status:
		return "Status"
	}
	return fmt.Sprintf("Q931-0x%02x", byte(t))
}

// Information element identifiers.
const (
	IEBearerCapability = 0x04
	IECause            = 0x08
	IECallState        = 0x14
	IEFacility         = 0x1C
	IEProgress         = 0x1E
	IEDisplay          = 0x28
	IEKeypad           = 0x2C
	IESignal           = 0x34
	IECallingParty     = 0x6C
	IECalledParty      = 0x70
	IEUserUser         = 0x7E
)

// Cause values (Q.850).
const (
	CauseNormalClearing      = 16
	CauseUserBusy            = 17
	CauseNoAnswer            = 19
	CauseCallRejected        = 21
	CauseNoRouteToDest       = 3
	CauseUnallocatedNumber   = 1
	CauseTemporaryFailure    = 41
	CauseResponseToStatusEnq = 30
	CauseNormalUnspecified   = 31
)

const (
	protocolDiscriminator = 0x08
	// uuProtocol is the protocol discriminator of the User-User IE contents (X.208/X.209 coded).
	uuProtocol = 0x05
	// fromDestination is the call reference flag set by the side that did not originate it.
	fromDestination = 0x8000
)

// IE is an information element.
type IE struct {
	ID   byte
	Data []byte
}

// Message is a Q.931 message.
type Message struct {
	Type MessageType
	// CallRef is the 15-bit call reference value.
	CallRef uint16
	// FromDestination is the call reference flag: set in messages sent by the called side.
	FromDestination bool
	IEs             []IE
	// UserUser is the H.225.0 H323-UserInformation (the User-User IE contents).
	UserUser []byte
}

// Get returns an information element's contents.
func (m *Message) Get(id byte) ([]byte, bool) {
	for _, ie := range m.IEs {
		if ie.ID == id {
			return ie.Data, true
		}
	}
	return nil, false
}

// Set replaces or adds an information element.
func (m *Message) Set(id byte, data []byte) {
	for i := range m.IEs {
		if m.IEs[i].ID == id {
			m.IEs[i].Data = data
			return
		}
	}
	m.IEs = append(m.IEs, IE{ID: id, Data: data})
}

// SetDisplay sets the Display IE (with the trailing NUL h323plus sends).
func (m *Message) SetDisplay(s string) {
	if s != "" {
		m.Set(IEDisplay, append([]byte(s), 0))
	}
}

// Display returns the Display IE as text.
func (m *Message) Display() string {
	d, _ := m.Get(IEDisplay)
	return strings.TrimRight(string(d), "\x00")
}

// SetCause sets the Cause IE: coding standard ITU-T, location user.
func (m *Message) SetCause(cause byte) {
	m.Set(IECause, []byte{0x80, 0x80 | cause&0x7f})
}

// Cause returns the Q.850 cause value.
func (m *Message) Cause() (byte, bool) {
	d, ok := m.Get(IECause)
	if !ok || len(d) < 2 {
		return 0, false
	}
	// Octet 3 may be extended by 3a when its extension bit is clear.
	i := 1
	if d[0]&0x80 == 0 && len(d) > 2 {
		i = 2
	}
	return d[i] & 0x7f, true
}

// PartyNumber returns the digits of a Calling or Called party number IE.
func (m *Message) PartyNumber(id byte) string {
	d, ok := m.Get(id)
	if !ok || len(d) < 1 {
		return ""
	}
	i := 1
	if d[0]&0x80 == 0 && len(d) > 1 {
		i = 2 // octet 3a (presentation/screening)
	}
	return string(d[min(i, len(d)):])
}

// SetPartyNumber sets a Calling or Called party number IE: unknown type, ISDN/E.164 plan.
func (m *Message) SetPartyNumber(id byte, digits string) {
	m.Set(id, append([]byte{0x81}, digits...))
}

// Encode returns the message's octets.
func (m *Message) Encode() []byte {
	out := []byte{protocolDiscriminator, 2}
	ref := m.CallRef & 0x7fff
	if m.FromDestination {
		ref |= fromDestination
	}
	out = binary.BigEndian.AppendUint16(out, ref)
	out = append(out, byte(m.Type))
	ies := slices.Clone(m.IEs)
	if m.UserUser != nil {
		ies = append(ies, IE{ID: IEUserUser})
	}
	// IEs go in ascending order.
	slices.SortStableFunc(ies, func(a, b IE) int { return int(a.ID) - int(b.ID) })
	for _, ie := range ies {
		switch {
		case ie.ID == IEUserUser:
			out = append(out, IEUserUser)
			out = binary.BigEndian.AppendUint16(out, uint16(len(m.UserUser)+1))
			out = append(out, uuProtocol)
			out = append(out, m.UserUser...)
		case ie.ID&0x80 != 0:
			out = append(out, ie.ID) // single-octet IE
		default:
			out = append(out, ie.ID, byte(len(ie.Data)))
			out = append(out, ie.Data...)
		}
	}
	return out
}

// ErrMalformed is returned for messages that cannot be parsed.
var ErrMalformed = errors.New("q931: malformed message")

// Decode parses a Q.931 message.
func Decode(b []byte) (*Message, error) {
	if len(b) < 3 || b[0] != protocolDiscriminator {
		return nil, ErrMalformed
	}
	crlen := int(b[1] & 0x0f)
	if crlen > 2 || len(b) < 2+crlen+1 {
		return nil, ErrMalformed
	}
	m := &Message{}
	switch crlen {
	case 1:
		m.FromDestination = b[2]&0x80 != 0
		m.CallRef = uint16(b[2] & 0x7f)
	case 2:
		v := binary.BigEndian.Uint16(b[2:4])
		m.FromDestination = v&fromDestination != 0
		m.CallRef = v & 0x7fff
	}
	p := 2 + crlen
	m.Type = MessageType(b[p])
	p++
	for p < len(b) {
		id := b[p]
		p++
		if id&0x80 != 0 {
			m.IEs = append(m.IEs, IE{ID: id})
			continue
		}
		if id == IEUserUser {
			if p+2 > len(b) {
				return nil, ErrMalformed
			}
			n := int(binary.BigEndian.Uint16(b[p:]))
			p += 2
			if n < 1 || p+n > len(b) {
				return nil, ErrMalformed
			}
			// Skip the protocol discriminator.
			m.UserUser = append([]byte(nil), b[p+1:p+n]...)
			p += n
			continue
		}
		if p >= len(b) {
			return nil, ErrMalformed
		}
		n := int(b[p])
		p++
		if p+n > len(b) {
			return nil, ErrMalformed
		}
		m.IEs = append(m.IEs, IE{ID: id, Data: append([]byte(nil), b[p:p+n]...)})
		p += n
	}
	return m, nil
}

// ----------------------------------------------------------------------------------------------
// TPKT

const (
	tpktVersion = 3
	tpktHeader  = 4
	// MaxPacket bounds a TPKT packet we accept.
	MaxPacket = 65535
)

// ReadTPKT reads one TPKT packet's payload. Keepalive packets (payloads shorter than a
// Q.931 message) are skipped.
func ReadTPKT(r io.Reader) ([]byte, error) { return readTPKT(r, 5) }

// ReadH245 reads one TPKT packet of an H.245 connection: one H.245 message, which may be as
// short as two octets. Only empty (keepalive) packets are skipped.
func ReadH245(r io.Reader) ([]byte, error) { return readTPKT(r, 1) }

func readTPKT(r io.Reader, minPayload int) ([]byte, error) {
	var hdr [tpktHeader]byte
	for {
		if _, err := io.ReadFull(r, hdr[:]); err != nil {
			return nil, err
		}
		if hdr[0] != tpktVersion {
			return nil, fmt.Errorf("q931: not a TPKT packet (version %d)", hdr[0])
		}
		n := int(binary.BigEndian.Uint16(hdr[2:]))
		if n < tpktHeader {
			return nil, fmt.Errorf("q931: TPKT length %d", n)
		}
		buf := make([]byte, n-tpktHeader)
		if _, err := io.ReadFull(r, buf); err != nil {
			return nil, err
		}
		if len(buf) < minPayload {
			continue // keepalive
		}
		return buf, nil
	}
}

// WriteTPKT writes one TPKT packet.
func WriteTPKT(w io.Writer, payload []byte) error {
	if len(payload)+tpktHeader > MaxPacket {
		return fmt.Errorf("q931: message of %d bytes too large", len(payload))
	}
	buf := make([]byte, tpktHeader, tpktHeader+len(payload))
	buf[0] = tpktVersion
	binary.BigEndian.PutUint16(buf[2:], uint16(len(payload)+tpktHeader))
	buf = append(buf, payload...)
	_, err := w.Write(buf)
	return err
}
