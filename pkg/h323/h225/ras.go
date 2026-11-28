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
	"errors"
	"fmt"

	"github.com/livekit/sip/pkg/h323/per"
)

// Tag is the alternative of a RasMessage.
type Tag int

const (
	TagGRQ Tag = iota // gatekeeperRequest
	TagGCF
	TagGRJ
	TagRRQ
	TagRCF
	TagRRJ
	TagURQ
	TagUCF
	TagURJ
	TagARQ
	TagACF
	TagARJ
	TagBRQ
	TagBCF
	TagBRJ
	TagDRQ
	TagDCF
	TagDRJ
	TagLRQ
	TagLCF
	TagLRJ
	TagIRQ
	TagIRR
	TagNonStandard
	TagXRS
	rasRootAlternatives
)

// Extension alternatives.
const (
	TagRIP  = rasRootAlternatives + iota // requestInProgress
	TagRAI                               // resourcesAvailableIndicate
	TagRAC                               // resourcesAvailableConfirm
	TagIACK                              // infoRequestAck
	TagINAK                              // infoRequestNak
	TagSCI                               // serviceControlIndication
	TagSCR                               // serviceControlResponse
)

var tagNames = [...]string{
	"GRQ", "GCF", "GRJ", "RRQ", "RCF", "RRJ", "URQ", "UCF", "URJ", "ARQ", "ACF", "ARJ",
	"BRQ", "BCF", "BRJ", "DRQ", "DCF", "DRJ", "LRQ", "LCF", "LRJ", "IRQ", "IRR",
	"NonStandardMessage", "XRS",
	"RIP", "RAI", "RAC", "IACK", "INAK", "SCI", "SCR", "ACFSequence",
}

func (t Tag) String() string {
	if int(t) >= 0 && int(t) < len(tagNames) {
		return tagNames[t]
	}
	return fmt.Sprintf("RAS-%d", int(t))
}

// Message is a RAS message.
type Message interface {
	Tag() Tag
	// SeqNum is the requestSeqNum, which pairs a response with its request.
	SeqNum() uint16
}

// ErrNoSeqNum is returned by Decode for messages whose sequence number cannot be read
// (extension alternatives we do not know).
var ErrNoSeqNum = errors.New("h225: message without a readable sequence number")

func decodeSeqNum(r *per.Reader) uint16 { return uint16(r.Constrained(1, 65535)) }

func encodeSeqNum(w *per.Writer, n uint16) {
	if n == 0 {
		n = 1
	}
	w.Constrained(int64(n), 1, 65535)
}

// sequence writes a SEQUENCE with root fields from root and extension additions (nil when absent).
func sequence(w *per.Writer, additions [][]byte, root func()) {
	ext := false
	for _, a := range additions {
		if a != nil {
			ext = true
		}
	}
	w.Bit(ext)
	root()
	if ext {
		w.Extensions(additions)
	}
}

func boolEnc(b bool) []byte { return per.Encode(func(w *per.Writer) { w.Boolean(b) }) }

func nullEnc() []byte { return []byte{0} }

func bmpEnc(s string) []byte {
	if s == "" {
		return nil
	}
	return per.Encode(func(w *per.Writer) { w.BMPString(s, 1, 128) })
}

func ttlEnc(ttl uint32) []byte {
	if ttl == 0 {
		return nil
	}
	return per.Encode(func(w *per.Writer) { w.Constrained(int64(ttl), 1, ub32) })
}

// reason encodes a CHOICE of NULLs whose root has nRoot alternatives; r >= nRoot is the
// extension alternative r-nRoot.
func reason(w *per.Writer, r, nRoot int) {
	if r < nRoot {
		w.Choice(r, nRoot, true)
		return
	}
	w.ChoiceExt(r-nRoot, nullEnc())
}

func decodeReason(r *per.Reader, nRoot int) int {
	idx, ext := r.Choice(nRoot, true)
	if ext {
		r.OpenType()
	}
	return idx
}

// ----------------------------------------------------------------------------------------------
// GRQ / GCF / GRJ

// GatekeeperRequest (GRQ) looks for a gatekeeper.
type GatekeeperRequest struct {
	RequestSeqNum  uint16
	ProtocolID     per.OID
	RASAddress     TransportAddress
	EndpointType   EndpointType
	GatekeeperID   string
	EndpointAlias  []AliasAddress
	Tokens         []ClearToken
	CryptoTokens   []CryptoH323Token
	AuthCapability []int // AuthenticationMechanism alternatives
	AlgorithmOIDs  []per.OID
}

func (*GatekeeperRequest) Tag() Tag         { return TagGRQ }
func (m *GatekeeperRequest) SeqNum() uint16 { return m.RequestSeqNum }

func decodeGRQ(r *per.Reader) *GatekeeperRequest {
	ext := r.Bit()
	opt := r.Preamble(4)
	m := &GatekeeperRequest{RequestSeqNum: decodeSeqNum(r), ProtocolID: r.OID()}
	if opt[0] {
		decodeNonStandard(r)
	}
	m.RASAddress = decodeTransportAddress(r)
	m.EndpointType = decodeEndpointType(r)
	if opt[1] {
		m.GatekeeperID = r.BMPString(1, 128)
	}
	if opt[2] {
		skipQseriesOptions(r)
	}
	if opt[3] {
		m.EndpointAlias = decodeAliases(r)
	}
	if ext {
		r.Extensions(func(i int, s *per.Reader) {
			switch i {
			case 1:
				m.Tokens = decodeClearTokens(s)
			case 2:
				m.CryptoTokens = decodeCryptoTokens(s)
			case 3:
				n := s.Length()
				for j := 0; j < n && s.Err() == nil; j++ {
					m.AuthCapability = append(m.AuthCapability, decodeAuthMechanism(s))
				}
			case 4:
				n := s.Length()
				for j := 0; j < n && s.Err() == nil; j++ {
					m.AlgorithmOIDs = append(m.AlgorithmOIDs, s.OID())
				}
			}
		})
	}
	return m
}

func (m *GatekeeperRequest) encode(w *per.Writer) {
	adds := make([][]byte, 5)
	adds[1] = encodeClearTokens(m.Tokens)
	adds[2] = encodeCryptoTokens(m.CryptoTokens)
	if len(m.AuthCapability) > 0 {
		adds[3] = per.Encode(func(w *per.Writer) {
			w.Length(len(m.AuthCapability))
			for _, a := range m.AuthCapability {
				w.Choice(a, 7, true)
			}
		})
	}
	if len(m.AlgorithmOIDs) > 0 {
		adds[4] = per.Encode(func(w *per.Writer) {
			w.Length(len(m.AlgorithmOIDs))
			for _, o := range m.AlgorithmOIDs {
				w.OID(o)
			}
		})
	}
	sequence(w, adds, func() {
		w.Bit(false)
		w.Bit(m.GatekeeperID != "")
		w.Bit(false)
		w.Bit(len(m.EndpointAlias) > 0)
		encodeSeqNum(w, m.RequestSeqNum)
		w.OID(protocolOr(m.ProtocolID))
		m.RASAddress.encode(w)
		m.EndpointType.encode(w)
		if m.GatekeeperID != "" {
			w.BMPString(m.GatekeeperID, 1, 128)
		}
		if len(m.EndpointAlias) > 0 {
			encodeAliases(w, m.EndpointAlias)
		}
	})
}

func protocolOr(p per.OID) per.OID {
	if len(p) == 0 {
		return ProtocolID
	}
	return p
}

// GatekeeperConfirm (GCF) answers a GRQ.
type GatekeeperConfirm struct {
	RequestSeqNum uint16
	ProtocolID    per.OID
	GatekeeperID  string
	RASAddress    TransportAddress
	// AuthMode is the AuthenticationMechanism the gatekeeper requires, or -1.
	AuthMode     int
	AlgorithmOID per.OID
}

func (*GatekeeperConfirm) Tag() Tag         { return TagGCF }
func (m *GatekeeperConfirm) SeqNum() uint16 { return m.RequestSeqNum }

func decodeGCF(r *per.Reader) *GatekeeperConfirm {
	ext := r.Bit()
	opt := r.Preamble(2)
	m := &GatekeeperConfirm{RequestSeqNum: decodeSeqNum(r), ProtocolID: r.OID(), AuthMode: -1}
	if opt[0] {
		decodeNonStandard(r)
	}
	if opt[1] {
		m.GatekeeperID = r.BMPString(1, 128)
	}
	m.RASAddress = decodeTransportAddress(r)
	if ext {
		r.Extensions(func(i int, s *per.Reader) {
			switch i {
			case 1:
				m.AuthMode = decodeAuthMechanism(s)
			case 4:
				m.AlgorithmOID = s.OID()
			}
		})
	}
	return m
}

func (m *GatekeeperConfirm) encode(w *per.Writer) {
	adds := make([][]byte, 5)
	if m.AuthMode >= 0 {
		adds[1] = per.Encode(func(w *per.Writer) { w.Choice(m.AuthMode, 7, true) })
	}
	if len(m.AlgorithmOID) > 0 {
		adds[4] = per.Encode(func(w *per.Writer) { w.OID(m.AlgorithmOID) })
	}
	sequence(w, adds, func() {
		w.Bit(false)
		w.Bit(m.GatekeeperID != "")
		encodeSeqNum(w, m.RequestSeqNum)
		w.OID(protocolOr(m.ProtocolID))
		if m.GatekeeperID != "" {
			w.BMPString(m.GatekeeperID, 1, 128)
		}
		m.RASAddress.encode(w)
	})
}

// GatekeeperRejectReason alternatives.
const (
	GRJResourceUnavailable = 0
	GRJTerminalExcluded    = 1
	GRJInvalidRevision     = 2
	GRJUndefinedReason     = 3
	GRJSecurityDenial      = 4 // extension
	grjRoot                = 4
)

// GatekeeperReject (GRJ) refuses a GRQ.
type GatekeeperReject struct {
	RequestSeqNum uint16
	ProtocolID    per.OID
	GatekeeperID  string
	Reason        int
}

func (*GatekeeperReject) Tag() Tag         { return TagGRJ }
func (m *GatekeeperReject) SeqNum() uint16 { return m.RequestSeqNum }

func decodeGRJ(r *per.Reader) *GatekeeperReject {
	ext := r.Bit()
	opt := r.Preamble(2)
	m := &GatekeeperReject{RequestSeqNum: decodeSeqNum(r), ProtocolID: r.OID()}
	if opt[0] {
		decodeNonStandard(r)
	}
	if opt[1] {
		m.GatekeeperID = r.BMPString(1, 128)
	}
	m.Reason = decodeReason(r, grjRoot)
	if ext {
		r.SkipExtensions()
	}
	return m
}

func (m *GatekeeperReject) encode(w *per.Writer) {
	sequence(w, nil, func() {
		w.Bit(false)
		w.Bit(m.GatekeeperID != "")
		encodeSeqNum(w, m.RequestSeqNum)
		w.OID(protocolOr(m.ProtocolID))
		if m.GatekeeperID != "" {
			w.BMPString(m.GatekeeperID, 1, 128)
		}
		reason(w, m.Reason, grjRoot)
	})
}

// ----------------------------------------------------------------------------------------------
// RRQ / RCF / RRJ

// RegistrationRequest (RRQ) registers an endpoint, or keeps its registration alive.
type RegistrationRequest struct {
	RequestSeqNum     uint16
	ProtocolID        per.OID
	DiscoveryComplete bool
	CallSignalAddress []TransportAddress
	RASAddress        []TransportAddress
	TerminalType      EndpointType
	TerminalAlias     []AliasAddress
	GatekeeperID      string
	EndpointVendor    VendorIdentifier
	// Extension additions.
	TimeToLive   uint32 // seconds; 0 when absent
	Tokens       []ClearToken
	CryptoTokens []CryptoH323Token
	KeepAlive    bool
	EndpointID   string
	// FeatureSet are the H.460 features the endpoint announced, if any.
	FeatureSet *FeatureSet
}

func (*RegistrationRequest) Tag() Tag         { return TagRRQ }
func (m *RegistrationRequest) SeqNum() uint16 { return m.RequestSeqNum }

func decodeRRQ(r *per.Reader) *RegistrationRequest {
	ext := r.Bit()
	opt := r.Preamble(3)
	m := &RegistrationRequest{RequestSeqNum: decodeSeqNum(r), ProtocolID: r.OID()}
	if opt[0] {
		decodeNonStandard(r)
	}
	m.DiscoveryComplete = r.Boolean()
	m.CallSignalAddress = decodeTransportAddresses(r)
	m.RASAddress = decodeTransportAddresses(r)
	m.TerminalType = decodeEndpointType(r)
	if opt[1] {
		m.TerminalAlias = decodeAliases(r)
	}
	if opt[2] {
		m.GatekeeperID = r.BMPString(1, 128)
	}
	m.EndpointVendor = decodeVendor(r)
	if ext {
		r.Extensions(func(i int, s *per.Reader) {
			switch i {
			case 1:
				m.TimeToLive = uint32(s.Constrained(1, ub32))
			case 2:
				m.Tokens = decodeClearTokens(s)
			case 3:
				m.CryptoTokens = decodeCryptoTokens(s)
			case 5:
				m.KeepAlive = s.Boolean()
			case 6:
				m.EndpointID = s.BMPString(1, 128)
			case 19:
				m.FeatureSet = decodeFeatureSet(s)
			}
		})
	}
	return m
}

func (m *RegistrationRequest) encode(w *per.Writer) {
	adds := make([][]byte, 20)
	adds[1] = ttlEnc(m.TimeToLive)
	adds[2] = encodeClearTokens(m.Tokens)
	adds[3] = encodeCryptoTokens(m.CryptoTokens)
	adds[5] = boolEnc(m.KeepAlive) // mandatory
	adds[6] = bmpEnc(m.EndpointID)
	adds[7] = boolEnc(false) // willSupplyUUIEs, mandatory
	adds[8] = boolEnc(false) // maintainConnection, mandatory
	adds[19] = featureSetEnc(m.FeatureSet)
	sequence(w, adds, func() {
		w.Bit(false)
		w.Bit(len(m.TerminalAlias) > 0)
		w.Bit(m.GatekeeperID != "")
		encodeSeqNum(w, m.RequestSeqNum)
		w.OID(protocolOr(m.ProtocolID))
		w.Boolean(m.DiscoveryComplete)
		encodeTransportAddresses(w, m.CallSignalAddress)
		encodeTransportAddresses(w, m.RASAddress)
		m.TerminalType.encode(w)
		if len(m.TerminalAlias) > 0 {
			encodeAliases(w, m.TerminalAlias)
		}
		if m.GatekeeperID != "" {
			w.BMPString(m.GatekeeperID, 1, 128)
		}
		m.EndpointVendor.encode(w)
	})
}

// RegistrationConfirm (RCF) accepts an RRQ.
type RegistrationConfirm struct {
	RequestSeqNum     uint16
	ProtocolID        per.OID
	CallSignalAddress []TransportAddress
	TerminalAlias     []AliasAddress
	GatekeeperID      string
	EndpointID        string
	TimeToLive        uint32
	CryptoTokens      []CryptoH323Token
	// FeatureSet are the H.460 features the gatekeeper enables (H.460.18 for NAT traversal).
	FeatureSet *FeatureSet
}

func (*RegistrationConfirm) Tag() Tag         { return TagRCF }
func (m *RegistrationConfirm) SeqNum() uint16 { return m.RequestSeqNum }

func decodeRCF(r *per.Reader) *RegistrationConfirm {
	ext := r.Bit()
	opt := r.Preamble(3)
	m := &RegistrationConfirm{RequestSeqNum: decodeSeqNum(r), ProtocolID: r.OID()}
	if opt[0] {
		decodeNonStandard(r)
	}
	m.CallSignalAddress = decodeTransportAddresses(r)
	if opt[1] {
		m.TerminalAlias = decodeAliases(r)
	}
	if opt[2] {
		m.GatekeeperID = r.BMPString(1, 128)
	}
	m.EndpointID = r.BMPString(1, 128)
	if ext {
		r.Extensions(func(i int, s *per.Reader) {
			switch i {
			case 1:
				m.TimeToLive = uint32(s.Constrained(1, ub32))
			case 3:
				m.CryptoTokens = decodeCryptoTokens(s)
			case 15:
				m.FeatureSet = decodeFeatureSet(s)
			}
		})
	}
	return m
}

func (m *RegistrationConfirm) encode(w *per.Writer) {
	adds := make([][]byte, 16)
	adds[1] = ttlEnc(m.TimeToLive)
	adds[3] = encodeCryptoTokens(m.CryptoTokens)
	adds[5] = boolEnc(false) // willRespondToIRR, mandatory
	adds[7] = boolEnc(false) // maintainConnection, mandatory
	adds[15] = featureSetEnc(m.FeatureSet)
	sequence(w, adds, func() {
		w.Bit(false)
		w.Bit(len(m.TerminalAlias) > 0)
		w.Bit(m.GatekeeperID != "")
		encodeSeqNum(w, m.RequestSeqNum)
		w.OID(protocolOr(m.ProtocolID))
		encodeTransportAddresses(w, m.CallSignalAddress)
		if len(m.TerminalAlias) > 0 {
			encodeAliases(w, m.TerminalAlias)
		}
		if m.GatekeeperID != "" {
			w.BMPString(m.GatekeeperID, 1, 128)
		}
		w.BMPString(m.EndpointID, 1, 128)
	})
}

// RegistrationRejectReason alternatives.
const (
	RRJDiscoveryRequired        = 0
	RRJInvalidRevision          = 1
	RRJInvalidCallSignalAddress = 2
	RRJInvalidRASAddress        = 3
	RRJDuplicateAlias           = 4
	RRJInvalidTerminalType      = 5
	RRJUndefinedReason          = 6
	RRJTransportNotSupported    = 7
	rrjRoot                     = 8
	// Extension alternatives.
	RRJTransportQOSNotSupported = rrjRoot + 0
	RRJResourceUnavailable      = rrjRoot + 1
	RRJInvalidAlias             = rrjRoot + 2
	RRJSecurityDenial           = rrjRoot + 3
	RRJFullRegistrationRequired = rrjRoot + 4
)

// RegistrationReject (RRJ) refuses an RRQ.
type RegistrationReject struct {
	RequestSeqNum    uint16
	ProtocolID       per.OID
	Reason           int
	DuplicateAliases []AliasAddress // with RRJDuplicateAlias
	GatekeeperID     string
	CryptoTokens     []CryptoH323Token
}

func (*RegistrationReject) Tag() Tag         { return TagRRJ }
func (m *RegistrationReject) SeqNum() uint16 { return m.RequestSeqNum }

func decodeRRJ(r *per.Reader) *RegistrationReject {
	ext := r.Bit()
	opt := r.Preamble(2)
	m := &RegistrationReject{RequestSeqNum: decodeSeqNum(r), ProtocolID: r.OID()}
	if opt[0] {
		decodeNonStandard(r)
	}
	idx, cext := r.Choice(rrjRoot, true)
	m.Reason = idx
	switch {
	case cext:
		r.OpenType()
	case idx == RRJDuplicateAlias:
		m.DuplicateAliases = decodeAliases(r)
	}
	if opt[1] {
		m.GatekeeperID = r.BMPString(1, 128)
	}
	if ext {
		r.Extensions(func(i int, s *per.Reader) {
			if i == 2 {
				m.CryptoTokens = decodeCryptoTokens(s)
			}
		})
	}
	return m
}

func (m *RegistrationReject) encode(w *per.Writer) {
	adds := [][]byte{nil, nil, encodeCryptoTokens(m.CryptoTokens)}
	sequence(w, adds, func() {
		w.Bit(false)
		w.Bit(m.GatekeeperID != "")
		encodeSeqNum(w, m.RequestSeqNum)
		w.OID(protocolOr(m.ProtocolID))
		if m.Reason == RRJDuplicateAlias {
			w.Choice(RRJDuplicateAlias, rrjRoot, true)
			encodeAliases(w, m.DuplicateAliases)
		} else {
			reason(w, m.Reason, rrjRoot)
		}
		if m.GatekeeperID != "" {
			w.BMPString(m.GatekeeperID, 1, 128)
		}
	})
}

// ----------------------------------------------------------------------------------------------
// URQ / UCF / URJ

// UnregRequestReason alternatives.
const (
	URQReregistrationRequired = 0
	URQTTLExpired             = 1
	URQSecurityDenial         = 2
	URQUndefinedReason        = 3
	urqRoot                   = 4
	URQMaintenance            = urqRoot + 0
)

// UnregistrationRequest (URQ) cancels a registration; endpoints and gatekeepers both send it.
type UnregistrationRequest struct {
	RequestSeqNum     uint16
	CallSignalAddress []TransportAddress
	EndpointAlias     []AliasAddress
	EndpointID        string
	GatekeeperID      string
	Tokens            []ClearToken
	CryptoTokens      []CryptoH323Token
	Reason            int // -1 when absent
}

func (*UnregistrationRequest) Tag() Tag         { return TagURQ }
func (m *UnregistrationRequest) SeqNum() uint16 { return m.RequestSeqNum }

func decodeURQ(r *per.Reader) *UnregistrationRequest {
	ext := r.Bit()
	opt := r.Preamble(3)
	m := &UnregistrationRequest{RequestSeqNum: decodeSeqNum(r), Reason: -1}
	m.CallSignalAddress = decodeTransportAddresses(r)
	if opt[0] {
		m.EndpointAlias = decodeAliases(r)
	}
	if opt[1] {
		decodeNonStandard(r)
	}
	if opt[2] {
		m.EndpointID = r.BMPString(1, 128)
	}
	if ext {
		r.Extensions(func(i int, s *per.Reader) {
			switch i {
			case 1:
				m.GatekeeperID = s.BMPString(1, 128)
			case 2:
				m.Tokens = decodeClearTokens(s)
			case 3:
				m.CryptoTokens = decodeCryptoTokens(s)
			case 5:
				m.Reason = decodeReason(s, urqRoot)
			}
		})
	}
	return m
}

func (m *UnregistrationRequest) encode(w *per.Writer) {
	adds := make([][]byte, 6)
	adds[1] = bmpEnc(m.GatekeeperID)
	adds[2] = encodeClearTokens(m.Tokens)
	adds[3] = encodeCryptoTokens(m.CryptoTokens)
	if m.Reason >= 0 {
		adds[5] = per.Encode(func(w *per.Writer) { reason(w, m.Reason, urqRoot) })
	}
	sequence(w, adds, func() {
		w.Bit(len(m.EndpointAlias) > 0)
		w.Bit(false)
		w.Bit(m.EndpointID != "")
		encodeSeqNum(w, m.RequestSeqNum)
		encodeTransportAddresses(w, m.CallSignalAddress)
		if len(m.EndpointAlias) > 0 {
			encodeAliases(w, m.EndpointAlias)
		}
		if m.EndpointID != "" {
			w.BMPString(m.EndpointID, 1, 128)
		}
	})
}

// UnregistrationConfirm (UCF) accepts a URQ.
type UnregistrationConfirm struct {
	RequestSeqNum uint16
	CryptoTokens  []CryptoH323Token
}

func (*UnregistrationConfirm) Tag() Tag         { return TagUCF }
func (m *UnregistrationConfirm) SeqNum() uint16 { return m.RequestSeqNum }

func decodeUCF(r *per.Reader) *UnregistrationConfirm {
	ext := r.Bit()
	opt := r.Preamble(1)
	m := &UnregistrationConfirm{RequestSeqNum: decodeSeqNum(r)}
	if opt[0] {
		decodeNonStandard(r)
	}
	if ext {
		r.Extensions(func(i int, s *per.Reader) {
			if i == 1 {
				m.CryptoTokens = decodeCryptoTokens(s)
			}
		})
	}
	return m
}

func (m *UnregistrationConfirm) encode(w *per.Writer) {
	sequence(w, [][]byte{nil, encodeCryptoTokens(m.CryptoTokens)}, func() {
		w.Bit(false)
		encodeSeqNum(w, m.RequestSeqNum)
	})
}

// UnregRejectReason alternatives.
const (
	URJNotCurrentlyRegistered = 0
	URJCallInProgress         = 1
	URJUndefinedReason        = 2
	urjRoot                   = 3
	URJPermissionDenied       = urjRoot + 0
	URJSecurityDenial         = urjRoot + 1
)

// UnregistrationReject (URJ) refuses a URQ.
type UnregistrationReject struct {
	RequestSeqNum uint16
	Reason        int
	CryptoTokens  []CryptoH323Token
}

func (*UnregistrationReject) Tag() Tag         { return TagURJ }
func (m *UnregistrationReject) SeqNum() uint16 { return m.RequestSeqNum }

func decodeURJ(r *per.Reader) *UnregistrationReject {
	ext := r.Bit()
	opt := r.Preamble(1)
	m := &UnregistrationReject{RequestSeqNum: decodeSeqNum(r)}
	m.Reason = decodeReason(r, urjRoot)
	if opt[0] {
		decodeNonStandard(r)
	}
	if ext {
		r.Extensions(func(i int, s *per.Reader) {
			if i == 2 {
				m.CryptoTokens = decodeCryptoTokens(s)
			}
		})
	}
	return m
}

func (m *UnregistrationReject) encode(w *per.Writer) {
	sequence(w, [][]byte{nil, nil, encodeCryptoTokens(m.CryptoTokens)}, func() {
		w.Bit(false)
		encodeSeqNum(w, m.RequestSeqNum)
		reason(w, m.Reason, urjRoot)
	})
}

// ----------------------------------------------------------------------------------------------
// Refusals of requests we do not serve yet, and XRS.

// AdmissionRejectReason alternatives.
const (
	ARJCalledPartyNotRegistered = 0
	ARJInvalidPermission        = 1
	ARJRequestDenied            = 2
	ARJUndefinedReason          = 3
	ARJCallerNotRegistered      = 4
	ARJRouteCallToGatekeeper    = 5
	ARJInvalidEndpointID        = 6
	ARJResourceUnavailable      = 7
	arjRoot                     = 8
	ARJSecurityDenial           = arjRoot + 0 // extension
)

// AdmissionReject (ARJ) refuses an ARQ.
type AdmissionReject struct {
	RequestSeqNum uint16
	Reason        int
}

func (*AdmissionReject) Tag() Tag         { return TagARJ }
func (m *AdmissionReject) SeqNum() uint16 { return m.RequestSeqNum }

func (m *AdmissionReject) encode(w *per.Writer) {
	sequence(w, nil, func() {
		w.Bit(false)
		encodeSeqNum(w, m.RequestSeqNum)
		reason(w, m.Reason, arjRoot)
	})
}

// BandRejectReason alternatives.
const (
	BRJNotBound              = 0
	BRJInsufficientResources = 3
	BRJUndefinedReason       = 5
	brjRoot                  = 6
)

// BandwidthReject (BRJ) refuses a BRQ.
type BandwidthReject struct {
	RequestSeqNum    uint16
	Reason           int
	AllowedBandwidth uint32
}

func (*BandwidthReject) Tag() Tag         { return TagBRJ }
func (m *BandwidthReject) SeqNum() uint16 { return m.RequestSeqNum }

func (m *BandwidthReject) encode(w *per.Writer) {
	sequence(w, nil, func() {
		w.Bit(false)
		encodeSeqNum(w, m.RequestSeqNum)
		reason(w, m.Reason, brjRoot)
		w.Constrained(int64(m.AllowedBandwidth), 0, ub32)
	})
}

// DisengageConfirm (DCF) accepts a DRQ.
type DisengageConfirm struct {
	RequestSeqNum uint16
}

func (*DisengageConfirm) Tag() Tag         { return TagDCF }
func (m *DisengageConfirm) SeqNum() uint16 { return m.RequestSeqNum }

func (m *DisengageConfirm) encode(w *per.Writer) {
	sequence(w, nil, func() {
		w.Bit(false)
		encodeSeqNum(w, m.RequestSeqNum)
	})
}

// LocationRejectReason alternatives.
const (
	LRJNotRegistered     = 0
	LRJInvalidPermission = 1
	LRJRequestDenied     = 2
	LRJUndefinedReason   = 3
	lrjRoot              = 4
)

// LocationReject (LRJ) refuses an LRQ.
type LocationReject struct {
	RequestSeqNum uint16
	Reason        int
}

func (*LocationReject) Tag() Tag         { return TagLRJ }
func (m *LocationReject) SeqNum() uint16 { return m.RequestSeqNum }

func (m *LocationReject) encode(w *per.Writer) {
	sequence(w, nil, func() {
		w.Bit(false)
		encodeSeqNum(w, m.RequestSeqNum)
		reason(w, m.Reason, lrjRoot)
	})
}

// UnknownMessageResponse (XRS) answers a message we do not understand.
type UnknownMessageResponse struct {
	RequestSeqNum        uint16
	MessageNotUnderstood []byte
}

func (*UnknownMessageResponse) Tag() Tag         { return TagXRS }
func (m *UnknownMessageResponse) SeqNum() uint16 { return m.RequestSeqNum }

func (m *UnknownMessageResponse) encode(w *per.Writer) {
	// messageNotUnderstood is a mandatory extension addition.
	nu := per.Encode(func(w *per.Writer) { w.OctetString(m.MessageNotUnderstood, 0, per.Unbounded) })
	sequence(w, [][]byte{nil, nil, nil, nu}, func() {
		encodeSeqNum(w, m.RequestSeqNum)
	})
}

// Other is any message we do not model: its tag and, for requests, its sequence number.
type Other struct {
	MsgTag    Tag
	Seq       uint16
	HasSeqNum bool
}

func (m *Other) Tag() Tag       { return m.MsgTag }
func (m *Other) SeqNum() uint16 { return m.Seq }

// seqNumFirst gives, for root messages that start with requestSeqNum, the number of OPTIONAL
// root components (the preamble before it). IRR, and confirmations we never receive, are absent.
var seqNumFirst = map[Tag]int{
	TagARQ: 7, TagBRQ: 2, TagDRQ: 1, TagLRQ: 2, TagIRQ: 2, TagNonStandard: 0, TagXRS: 0,
	TagACF: 0, TagARJ: 1, TagBRJ: 1, TagDCF: 1, TagLRJ: 1,
}

// ----------------------------------------------------------------------------------------------

type encoder interface {
	Message
	encode(w *per.Writer)
}

// Encode encodes a RasMessage.
func Encode(m Message) ([]byte, error) {
	e, ok := m.(encoder)
	if !ok {
		return nil, fmt.Errorf("h225: cannot encode %s", m.Tag())
	}
	return per.Encode(func(w *per.Writer) {
		if m.Tag() >= rasRootAlternatives {
			w.ChoiceExt(int(m.Tag()-rasRootAlternatives), per.Encode(e.encode))
			return
		}
		w.Choice(int(m.Tag()), int(rasRootAlternatives), true)
		e.encode(w)
	}), nil
}

// Decode decodes a RasMessage. Messages that are not modelled decode to *Other.
func Decode(b []byte) (m Message, err error) {
	defer func() {
		// The encoders panic on values they cannot represent; the decoders should not, but a
		// malformed datagram must never take the server down.
		if p := recover(); p != nil {
			m, err = nil, fmt.Errorf("h225: decode panic: %v", p)
		}
	}()
	r := per.NewReader(b)
	idx, ext := r.Choice(int(rasRootAlternatives), true)
	tag := Tag(idx)
	if ext {
		enc := r.OpenType()
		switch tag {
		case TagSCI:
			r.Sub(enc, func(s *per.Reader) { m = decodeSCI(s) })
		case TagSCR:
			r.Sub(enc, func(s *per.Reader) { m = decodeSCR(s) })
		default:
			m = &Other{MsgTag: tag}
		}
		if err := r.Err(); err != nil {
			return nil, fmt.Errorf("h225: decoding %s: %w", tag, err)
		}
		return m, nil
	}
	switch tag {
	case TagGRQ:
		m = decodeGRQ(r)
	case TagGCF:
		m = decodeGCF(r)
	case TagGRJ:
		m = decodeGRJ(r)
	case TagRRQ:
		m = decodeRRQ(r)
	case TagRCF:
		m = decodeRCF(r)
	case TagRRJ:
		m = decodeRRJ(r)
	case TagURQ:
		m = decodeURQ(r)
	case TagUCF:
		m = decodeUCF(r)
	case TagURJ:
		m = decodeURJ(r)
	case TagARQ:
		m = decodeARQ(r)
	case TagACF:
		m = decodeACF(r)
	case TagARJ:
		m = decodeARJ(r)
	case TagDRQ:
		m = decodeDRQ(r)
	case TagDCF:
		m = decodeDCF(r)
	case TagBRQ:
		m = decodeBRQ(r)
	case TagBCF:
		m = decodeBCF(r)
	default:
		o := &Other{MsgTag: tag}
		if n, ok := seqNumFirst[tag]; ok {
			r.Bit() // extension bit
			r.Preamble(n)
			o.Seq, o.HasSeqNum = decodeSeqNum(r), true
		}
		m = o
	}
	if err := r.Err(); err != nil {
		return nil, fmt.Errorf("h225: decoding %s: %w", tag, err)
	}
	return m, nil
}
