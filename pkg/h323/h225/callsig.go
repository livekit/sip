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

package h225

import (
	"fmt"

	"github.com/livekit/sip/pkg/h323/per"
)

// H.225.0 call signalling: the H323-UserInformation carried in the User-User information
// element of Q.931 messages on TCP 1720.

// Body is the alternative of H323-UU-PDU's h323-message-body.
type Body int

const (
	BodySetup Body = iota
	BodyCallProceeding
	BodyConnect
	BodyAlerting
	BodyInformation
	BodyReleaseComplete
	BodyFacility
	bodyRoot
)

// BodyProgress is the first extension alternative.
const BodyProgress = bodyRoot

// Remaining extension alternatives.
const (
	BodyEmpty         = BodyProgress + 1
	BodyStatus        = BodyProgress + 2
	BodyStatusInquiry = BodyProgress + 3
	BodySetupAck      = BodyProgress + 4
	BodyNotify        = BodyProgress + 5
)

var bodyNames = [...]string{"Setup", "CallProceeding", "Connect", "Alerting", "Information",
	"ReleaseComplete", "Facility", "Progress", "Empty", "Status", "StatusInquiry", "SetupAcknowledge", "Notify"}

func (b Body) String() string {
	if int(b) >= 0 && int(b) < len(bodyNames) {
		return bodyNames[b]
	}
	return fmt.Sprintf("body-%d", int(b))
}

// UserInformation is an H323-UserInformation: one message body plus tunnelled H.245.
type UserInformation struct {
	Body Body

	Setup           *Setup
	Answer          *Answer // CallProceeding, Alerting, Connect
	ReleaseComplete *ReleaseComplete
	Facility        *Facility
	Status          *Status // Status, StatusInquiry

	H245Tunneling bool
	// H245Control are tunnelled H.245 messages, each a complete encoding.
	H245Control [][]byte
}

// Setup-UUIE: a call request.
type Setup struct {
	ProtocolID         per.OID
	H245Address        TransportAddress
	SourceAddress      []AliasAddress
	SourceInfo         EndpointType
	DestinationAddress []AliasAddress
	DestCallSignalAddr TransportAddress
	ConferenceID       GUID
	ConferenceGoal     int // 0 create, 1 join, 2 invite
	// Extension additions.
	SourceCallSignalAddr TransportAddress
	CallIdentifier       GUID
	CryptoTokens         []CryptoH323Token
	FastStart            [][]byte // each an encoded H.245 OpenLogicalChannel
	MediaWaitForConnect  bool
	EndpointID           string
}

// Answer is CallProceeding-UUIE, Alerting-UUIE or Connect-UUIE, which share what we use.
type Answer struct {
	ProtocolID      per.OID
	DestinationInfo EndpointType
	H245Address     TransportAddress
	ConferenceID    GUID // Connect only
	// Extension additions.
	CallIdentifier     GUID
	FastStart          [][]byte
	FastConnectRefused bool
}

// ReleaseCompleteReason alternatives (root, all NULL; some extensions).
const (
	RCNoBandwidth            = 0
	RCGatekeeperResources    = 1
	RCUnreachableDestination = 2
	RCDestinationRejection   = 3
	RCInvalidRevision        = 4
	RCNoPermission           = 5
	RCUnreachableGatekeeper  = 6
	RCGatewayResources       = 7
	RCBadFormatAddress       = 8
	RCAdaptiveBusy           = 9
	RCInConf                 = 10
	RCUndefinedReason        = 11
	rcRoot                   = 12
	RCSecurityDenied         = rcRoot + 1
	RCCalledPartyNotReg      = rcRoot + 2
	RCCallerNotRegistered    = rcRoot + 3
)

// ReleaseComplete-UUIE ends a call.
type ReleaseComplete struct {
	ProtocolID     per.OID
	Reason         int // -1 when absent
	CallIdentifier GUID
}

// FacilityReason alternatives.
const (
	FacilityRouteCallToGatekeeper = 0
	FacilityCallForwarded         = 1
	FacilityRouteCallToMC         = 2
	FacilityUndefinedReason       = 3
	facilityRoot                  = 4
	// Extension alternatives.
	FacilityConferenceListChoice = facilityRoot + 0
	FacilityStartH245            = facilityRoot + 1
	FacilityNoH245               = facilityRoot + 2
)

// Facility-UUIE.
type Facility struct {
	ProtocolID     per.OID
	Reason         int
	CallIdentifier GUID
	// H245Address is where to open the H.245 connection (with FacilityStartH245).
	H245Address TransportAddress
}

// Status-UUIE and StatusInquiry-UUIE.
type Status struct {
	ProtocolID     per.OID
	CallIdentifier GUID
}

// ----------------------------------------------------------------------------------------------

func decodeOctetStrings(r *per.Reader) [][]byte {
	n := r.Length()
	out := make([][]byte, 0, min(n, 32))
	for i := 0; i < n && r.Err() == nil; i++ {
		out = append(out, r.OctetString(0, per.Unbounded))
	}
	return out
}

func encodeOctetStrings(bs [][]byte) []byte {
	if bs == nil {
		return nil
	}
	return per.Encode(func(w *per.Writer) {
		w.Length(len(bs))
		for _, b := range bs {
			w.OctetString(b, 0, per.Unbounded)
		}
	})
}

func decodeSetup(r *per.Reader) *Setup {
	ext := r.Bit()
	opt := r.Preamble(7)
	m := &Setup{ProtocolID: r.OID()}
	if opt[0] {
		m.H245Address = decodeTransportAddress(r)
	}
	if opt[1] {
		m.SourceAddress = decodeAliases(r)
	}
	m.SourceInfo = decodeEndpointType(r)
	if opt[2] {
		m.DestinationAddress = decodeAliases(r)
	}
	if opt[3] {
		m.DestCallSignalAddr = decodeTransportAddress(r)
	}
	if opt[4] {
		decodeAliases(r) // destExtraCallInfo
	}
	if opt[5] { // destExtraCRV
		n := r.Length()
		for i := 0; i < n && r.Err() == nil; i++ {
			r.Constrained(0, 65535)
		}
	}
	r.Boolean() // activeMC
	m.ConferenceID = decodeGUID(r)
	m.ConferenceGoal = decodeReason(r, 3)
	if opt[6] {
		skipQseriesOptions(r)
	}
	decodeReason(r, callTypeRoot)
	if ext {
		r.Extensions(func(i int, s *per.Reader) {
			switch i {
			case 0:
				m.SourceCallSignalAddr = decodeTransportAddress(s)
			case 2:
				m.CallIdentifier = decodeCallIdentifier(s)
			case 5:
				m.CryptoTokens = decodeCryptoTokens(s)
			case 6:
				m.FastStart = decodeOctetStrings(s)
			case 7:
				m.MediaWaitForConnect = s.Boolean()
			case 9:
				m.EndpointID = s.BMPString(1, 128)
			}
		})
	}
	return m
}

func (m *Setup) encode(w *per.Writer) {
	adds := make([][]byte, 12)
	if m.SourceCallSignalAddr.IsValid() {
		adds[0] = per.Encode(m.SourceCallSignalAddr.encode)
	}
	adds[2] = encodeCallIdentifier(m.CallIdentifier)
	adds[5] = encodeCryptoTokens(m.CryptoTokens)
	adds[6] = encodeOctetStrings(m.FastStart)
	adds[7] = boolEnc(m.MediaWaitForConnect) // mandatory
	adds[8] = boolEnc(false)                 // canOverlapSend, mandatory
	adds[9] = bmpEnc(m.EndpointID)
	adds[10] = boolEnc(false) // multipleCalls, mandatory
	adds[11] = boolEnc(false) // maintainConnection, mandatory
	sequence(w, adds, func() {
		w.Bit(m.H245Address.IsValid())
		w.Bit(len(m.SourceAddress) > 0)
		w.Bit(len(m.DestinationAddress) > 0)
		w.Bit(m.DestCallSignalAddr.IsValid())
		w.Bit(false)
		w.Bit(false)
		w.Bit(false)
		w.OID(protocolOr(m.ProtocolID))
		if m.H245Address.IsValid() {
			m.H245Address.encode(w)
		}
		if len(m.SourceAddress) > 0 {
			encodeAliases(w, m.SourceAddress)
		}
		m.SourceInfo.encode(w)
		if len(m.DestinationAddress) > 0 {
			encodeAliases(w, m.DestinationAddress)
		}
		if m.DestCallSignalAddr.IsValid() {
			m.DestCallSignalAddr.encode(w)
		}
		w.Boolean(false) // activeMC
		m.ConferenceID.encode(w)
		w.Choice(m.ConferenceGoal, 3, true)
		w.Choice(CallTypePointToPoint, callTypeRoot, true)
	})
}

// fastConnectRefusedIndex is the index of fastConnectRefused among each answer's additions.
func fastConnectRefusedIndex(b Body) int {
	switch b {
	case BodyCallProceeding:
		return 7
	case BodyAlerting:
		return 10
	default: // Connect
		return 11
	}
}

func decodeAnswer(r *per.Reader, b Body) *Answer {
	ext := r.Bit()
	opt := r.Preamble(1)
	m := &Answer{ProtocolID: r.OID()}
	if b == BodyConnect {
		if opt[0] {
			m.H245Address = decodeTransportAddress(r)
		}
		m.DestinationInfo = decodeEndpointType(r)
		m.ConferenceID = decodeGUID(r)
	} else {
		m.DestinationInfo = decodeEndpointType(r)
		if opt[0] {
			m.H245Address = decodeTransportAddress(r)
		}
	}
	if ext {
		refused := fastConnectRefusedIndex(b)
		r.Extensions(func(i int, s *per.Reader) {
			switch i {
			case 0:
				m.CallIdentifier = decodeCallIdentifier(s)
			case 4:
				m.FastStart = decodeOctetStrings(s)
			case refused:
				m.FastConnectRefused = true
			}
		})
	}
	return m
}

func (m *Answer) encode(w *per.Writer, b Body) {
	adds := make([][]byte, fastConnectRefusedIndex(b)+1)
	adds[0] = encodeCallIdentifier(m.CallIdentifier)
	adds[4] = encodeOctetStrings(m.FastStart)
	adds[5] = boolEnc(false) // multipleCalls, mandatory
	adds[6] = boolEnc(false) // maintainConnection, mandatory
	if m.FastConnectRefused {
		adds[len(adds)-1] = nullEnc()
	}
	sequence(w, adds, func() {
		w.Bit(m.H245Address.IsValid())
		w.OID(protocolOr(m.ProtocolID))
		if b == BodyConnect {
			if m.H245Address.IsValid() {
				m.H245Address.encode(w)
			}
			m.DestinationInfo.encode(w)
			m.ConferenceID.encode(w)
			return
		}
		m.DestinationInfo.encode(w)
		if m.H245Address.IsValid() {
			m.H245Address.encode(w)
		}
	})
}

func decodeReleaseComplete(r *per.Reader) *ReleaseComplete {
	ext := r.Bit()
	opt := r.Preamble(1)
	m := &ReleaseComplete{ProtocolID: r.OID(), Reason: -1}
	if opt[0] {
		m.Reason = decodeReason(r, rcRoot)
	}
	if ext {
		r.Extensions(func(i int, s *per.Reader) {
			if i == 0 {
				m.CallIdentifier = decodeCallIdentifier(s)
			}
		})
	}
	return m
}

func (m *ReleaseComplete) encode(w *per.Writer) {
	sequence(w, [][]byte{encodeCallIdentifier(m.CallIdentifier)}, func() {
		w.Bit(m.Reason >= 0)
		w.OID(protocolOr(m.ProtocolID))
		if m.Reason >= 0 {
			reason(w, m.Reason, rcRoot)
		}
	})
}

func decodeFacility(r *per.Reader) *Facility {
	ext := r.Bit()
	opt := r.Preamble(3)
	m := &Facility{ProtocolID: r.OID()}
	if opt[0] {
		decodeTransportAddress(r)
	}
	if opt[1] {
		decodeAliases(r)
	}
	if opt[2] {
		decodeGUID(r)
	}
	m.Reason = decodeReason(r, facilityRoot)
	if ext {
		r.Extensions(func(i int, s *per.Reader) {
			switch i {
			case 0:
				m.CallIdentifier = decodeCallIdentifier(s)
			case 6:
				m.H245Address = decodeTransportAddress(s)
			}
		})
	}
	return m
}

func (m *Facility) encode(w *per.Writer) {
	adds := make([][]byte, 10)
	adds[0] = encodeCallIdentifier(m.CallIdentifier)
	if m.H245Address.IsValid() {
		adds[6] = per.Encode(m.H245Address.encode)
	}
	adds[8] = boolEnc(false) // multipleCalls, mandatory
	adds[9] = boolEnc(false) // maintainConnection, mandatory
	sequence(w, adds, func() {
		w.Bits(0, 3)
		w.OID(protocolOr(m.ProtocolID))
		reason(w, m.Reason, facilityRoot)
	})
}

func decodeStatus(r *per.Reader) *Status {
	ext := r.Bit()
	opt := r.Preamble(2)
	m := &Status{ProtocolID: r.OID(), CallIdentifier: decodeCallIdentifier(r)}
	if opt[0] {
		decodeClearTokens(r)
	}
	if opt[1] {
		decodeCryptoTokens(r)
	}
	if ext {
		r.SkipExtensions()
	}
	return m
}

func (m *Status) encode(w *per.Writer) {
	w.Bit(false)
	w.Bits(0, 2)
	w.OID(protocolOr(m.ProtocolID))
	w.Bit(false)
	m.CallIdentifier.encode(w)
}

// ----------------------------------------------------------------------------------------------

// DecodeUserInformation decodes an H323-UserInformation (the User-User IE contents, after
// its protocol discriminator).
func DecodeUserInformation(b []byte) (u *UserInformation, err error) {
	defer func() {
		if p := recover(); p != nil {
			u, err = nil, fmt.Errorf("h225: decode panic: %v", p)
		}
	}()
	r := per.NewReader(b)
	u = &UserInformation{}
	uiExt := r.Bit()
	uiOpt := r.Preamble(1)

	// H323-UU-PDU
	pduExt := r.Bit()
	pduOpt := r.Preamble(1)
	idx, ext := r.Choice(int(bodyRoot), true)
	u.Body = Body(idx)
	if ext {
		enc := r.OpenType()
		switch u.Body {
		case BodyStatus, BodyStatusInquiry:
			r.Sub(enc, func(s *per.Reader) { u.Status = decodeStatus(s) })
		}
	} else {
		switch u.Body {
		case BodySetup:
			u.Setup = decodeSetup(r)
		case BodyCallProceeding, BodyConnect, BodyAlerting:
			u.Answer = decodeAnswer(r, u.Body)
		case BodyInformation:
			iext := r.Bit()
			r.OID()
			if iext {
				r.SkipExtensions()
			}
		case BodyReleaseComplete:
			u.ReleaseComplete = decodeReleaseComplete(r)
		case BodyFacility:
			u.Facility = decodeFacility(r)
		}
	}
	if pduOpt[0] {
		decodeNonStandard(r)
	}
	if pduExt {
		r.Extensions(func(i int, s *per.Reader) {
			switch i {
			case 1:
				u.H245Tunneling = s.Boolean()
			case 2:
				u.H245Control = decodeOctetStrings(s)
			}
		})
	}

	if uiOpt[0] { // user-data
		dext := r.Bit()
		r.Constrained(0, 255)
		r.OctetString(1, 131)
		if dext {
			r.SkipExtensions()
		}
	}
	if uiExt {
		r.SkipExtensions()
	}
	if err := r.Err(); err != nil {
		return nil, fmt.Errorf("h225: decoding %s: %w", u.Body, err)
	}
	return u, nil
}

// Encode encodes the H323-UserInformation.
func (u *UserInformation) Encode() ([]byte, error) {
	var bad error
	enc := per.Encode(func(w *per.Writer) {
		w.Bit(false) // H323-UserInformation extensions
		w.Bit(false) // user-data

		w.Bit(true)  // H323-UU-PDU extensions: h245Tunneling is always sent
		w.Bit(false) // nonStandardData
		switch u.Body {
		case BodySetup:
			w.Choice(int(u.Body), int(bodyRoot), true)
			u.Setup.encode(w)
		case BodyCallProceeding, BodyConnect, BodyAlerting:
			w.Choice(int(u.Body), int(bodyRoot), true)
			u.Answer.encode(w, u.Body)
		case BodyReleaseComplete:
			w.Choice(int(u.Body), int(bodyRoot), true)
			u.ReleaseComplete.encode(w)
		case BodyFacility:
			w.Choice(int(u.Body), int(bodyRoot), true)
			u.Facility.encode(w)
		case BodyEmpty:
			w.ChoiceExt(int(u.Body-bodyRoot), nullEnc())
		case BodyStatus, BodyStatusInquiry:
			w.ChoiceExt(int(u.Body-bodyRoot), per.Encode(u.Status.encode))
		default:
			bad = fmt.Errorf("h225: cannot encode %s", u.Body)
		}
		w.Extensions([][]byte{nil, boolEnc(u.H245Tunneling), encodeOctetStrings(u.H245Control)})
	})
	if bad != nil {
		return nil, bad
	}
	return enc, nil
}
