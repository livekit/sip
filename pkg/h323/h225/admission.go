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

import "github.com/livekit/sip/pkg/h323/per"

// Admission and disengage: ARQ/ACF and DRQ/DCF.

// GUID is a 16-octet GloballyUniqueID (conference and call identifiers).
type GUID [16]byte

func decodeGUID(r *per.Reader) GUID {
	var g GUID
	copy(g[:], r.OctetString(16, 16))
	return g
}

func (g GUID) encode(w *per.Writer) { w.OctetString(g[:], 16, 16) }

// CallIdentifier ::= SEQUENCE { guid GloballyUniqueID, ... }
func decodeCallIdentifier(r *per.Reader) GUID {
	ext := r.Bit()
	g := decodeGUID(r)
	if ext {
		r.SkipExtensions()
	}
	return g
}

func encodeCallIdentifier(g GUID) []byte {
	return per.Encode(func(w *per.Writer) {
		w.Bit(false)
		g.encode(w)
	})
}

// CallType alternatives (root, all NULL).
const (
	CallTypePointToPoint = 0
	callTypeRoot         = 4
)

// CallModel alternatives.
const (
	CallModelDirect           = 0
	CallModelGatekeeperRouted = 1
	callModelRoot             = 2
)

// AdmissionRequest (ARQ) asks permission to place or answer a call.
type AdmissionRequest struct {
	RequestSeqNum      uint16
	CallModel          int // -1 when absent
	EndpointID         string
	DestinationInfo    []AliasAddress
	DestCallSignalAddr TransportAddress
	SrcInfo            []AliasAddress
	SrcCallSignalAddr  TransportAddress
	BandWidth          uint32 // in 100 bit/s
	CallReferenceValue uint16
	ConferenceID       GUID
	AnswerCall         bool
	// Extension additions.
	CallIdentifier GUID
	GatekeeperID   string
	CryptoTokens   []CryptoH323Token
}

func (*AdmissionRequest) Tag() Tag         { return TagARQ }
func (m *AdmissionRequest) SeqNum() uint16 { return m.RequestSeqNum }

func decodeARQ(r *per.Reader) *AdmissionRequest {
	ext := r.Bit()
	opt := r.Preamble(7)
	m := &AdmissionRequest{RequestSeqNum: decodeSeqNum(r), CallModel: -1}
	decodeReason(r, callTypeRoot)
	if opt[0] {
		m.CallModel = decodeReason(r, callModelRoot)
	}
	m.EndpointID = r.BMPString(1, 128)
	if opt[1] {
		m.DestinationInfo = decodeAliases(r)
	}
	if opt[2] {
		m.DestCallSignalAddr = decodeTransportAddress(r)
	}
	if opt[3] {
		decodeAliases(r) // destExtraCallInfo
	}
	m.SrcInfo = decodeAliases(r)
	if opt[4] {
		m.SrcCallSignalAddr = decodeTransportAddress(r)
	}
	m.BandWidth = uint32(r.Constrained(0, ub32))
	m.CallReferenceValue = uint16(r.Constrained(0, 65535))
	if opt[5] {
		decodeNonStandard(r)
	}
	if opt[6] {
		skipQseriesOptions(r)
	}
	m.ConferenceID = decodeGUID(r)
	r.Boolean() // activeMC
	m.AnswerCall = r.Boolean()
	if ext {
		r.Extensions(func(i int, s *per.Reader) {
			switch i {
			case 1:
				m.CallIdentifier = decodeCallIdentifier(s)
			case 4:
				m.GatekeeperID = s.BMPString(1, 128)
			case 6:
				m.CryptoTokens = decodeCryptoTokens(s)
			}
		})
	}
	return m
}

func (m *AdmissionRequest) encode(w *per.Writer) {
	adds := make([][]byte, 10)
	adds[0] = boolEnc(false) // canMapAlias, mandatory
	adds[1] = encodeCallIdentifier(m.CallIdentifier)
	adds[4] = bmpEnc(m.GatekeeperID)
	adds[6] = encodeCryptoTokens(m.CryptoTokens)
	adds[9] = boolEnc(false) // willSupplyUUIEs, mandatory
	sequence(w, adds, func() {
		w.Bit(m.CallModel >= 0)
		w.Bit(len(m.DestinationInfo) > 0)
		w.Bit(m.DestCallSignalAddr.IsValid())
		w.Bit(false)
		w.Bit(m.SrcCallSignalAddr.IsValid())
		w.Bit(false)
		w.Bit(false)
		encodeSeqNum(w, m.RequestSeqNum)
		w.Choice(CallTypePointToPoint, callTypeRoot, true)
		if m.CallModel >= 0 {
			w.Choice(m.CallModel, callModelRoot, true)
		}
		w.BMPString(m.EndpointID, 1, 128)
		if len(m.DestinationInfo) > 0 {
			encodeAliases(w, m.DestinationInfo)
		}
		if m.DestCallSignalAddr.IsValid() {
			m.DestCallSignalAddr.encode(w)
		}
		encodeAliases(w, m.SrcInfo)
		if m.SrcCallSignalAddr.IsValid() {
			m.SrcCallSignalAddr.encode(w)
		}
		w.Constrained(int64(m.BandWidth), 0, ub32)
		w.Constrained(int64(m.CallReferenceValue), 0, 65535)
		m.ConferenceID.encode(w)
		w.Boolean(false) // activeMC
		w.Boolean(m.AnswerCall)
	})
}

// AdmissionConfirm (ACF) admits a call.
type AdmissionConfirm struct {
	RequestSeqNum      uint16
	BandWidth          uint32
	CallModel          int
	DestCallSignalAddr TransportAddress
}

func (*AdmissionConfirm) Tag() Tag         { return TagACF }
func (m *AdmissionConfirm) SeqNum() uint16 { return m.RequestSeqNum }

func decodeACF(r *per.Reader) *AdmissionConfirm {
	ext := r.Bit()
	opt := r.Preamble(2)
	m := &AdmissionConfirm{RequestSeqNum: decodeSeqNum(r)}
	m.BandWidth = uint32(r.Constrained(0, ub32))
	m.CallModel = decodeReason(r, callModelRoot)
	m.DestCallSignalAddr = decodeTransportAddress(r)
	if opt[0] {
		r.Constrained(1, 65535)
	}
	if opt[1] {
		decodeNonStandard(r)
	}
	if ext {
		r.SkipExtensions()
	}
	return m
}

// uuiesRequestedNone is UUIEsRequested with every BOOLEAN false.
func uuiesRequestedNone() []byte {
	return per.Encode(func(w *per.Writer) {
		w.Bit(false)
		w.Bits(0, 9)
	})
}

func (m *AdmissionConfirm) encode(w *per.Writer) {
	adds := make([][]byte, 11)
	adds[9] = boolEnc(false)        // willRespondToIRR, mandatory
	adds[10] = uuiesRequestedNone() // mandatory
	sequence(w, adds, func() {
		w.Bit(false)
		w.Bit(false)
		encodeSeqNum(w, m.RequestSeqNum)
		w.Constrained(int64(m.BandWidth), 0, ub32)
		w.Choice(m.CallModel, callModelRoot, true)
		m.DestCallSignalAddr.encode(w)
	})
}

// DisengageReason alternatives.
const (
	DRQForcedDrop      = 0
	DRQNormalDrop      = 1
	DRQUndefinedReason = 2
	drqRoot            = 3
)

// DisengageRequest (DRQ) reports the end of a call.
type DisengageRequest struct {
	RequestSeqNum      uint16
	EndpointID         string
	ConferenceID       GUID
	CallReferenceValue uint16
	Reason             int
	CallIdentifier     GUID
}

func (*DisengageRequest) Tag() Tag         { return TagDRQ }
func (m *DisengageRequest) SeqNum() uint16 { return m.RequestSeqNum }

func decodeDRQ(r *per.Reader) *DisengageRequest {
	ext := r.Bit()
	opt := r.Preamble(1)
	m := &DisengageRequest{RequestSeqNum: decodeSeqNum(r)}
	m.EndpointID = r.BMPString(1, 128)
	m.ConferenceID = decodeGUID(r)
	m.CallReferenceValue = uint16(r.Constrained(0, 65535))
	m.Reason = decodeReason(r, drqRoot)
	if opt[0] {
		decodeNonStandard(r)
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

func (m *DisengageRequest) encode(w *per.Writer) {
	adds := make([][]byte, 6)
	adds[0] = encodeCallIdentifier(m.CallIdentifier)
	adds[5] = boolEnc(false) // answeredCall, mandatory
	sequence(w, adds, func() {
		w.Bit(false)
		encodeSeqNum(w, m.RequestSeqNum)
		w.BMPString(m.EndpointID, 1, 128)
		m.ConferenceID.encode(w)
		w.Constrained(int64(m.CallReferenceValue), 0, 65535)
		reason(w, m.Reason, drqRoot)
	})
}

func decodeDCF(r *per.Reader) *DisengageConfirm {
	ext := r.Bit()
	opt := r.Preamble(1)
	m := &DisengageConfirm{RequestSeqNum: decodeSeqNum(r)}
	if opt[0] {
		decodeNonStandard(r)
	}
	if ext {
		r.SkipExtensions()
	}
	return m
}

func decodeARJ(r *per.Reader) *AdmissionReject {
	ext := r.Bit()
	opt := r.Preamble(1)
	m := &AdmissionReject{RequestSeqNum: decodeSeqNum(r)}
	m.Reason = decodeReason(r, arjRoot)
	if opt[0] {
		decodeNonStandard(r)
	}
	if ext {
		r.SkipExtensions()
	}
	return m
}

// BandwidthRequest (BRQ) asks to change a call's bandwidth.
type BandwidthRequest struct {
	RequestSeqNum      uint16
	EndpointID         string
	ConferenceID       GUID
	CallReferenceValue uint16
	BandWidth          uint32
}

func (*BandwidthRequest) Tag() Tag         { return TagBRQ }
func (m *BandwidthRequest) SeqNum() uint16 { return m.RequestSeqNum }

func decodeBRQ(r *per.Reader) *BandwidthRequest {
	ext := r.Bit()
	opt := r.Preamble(2)
	m := &BandwidthRequest{RequestSeqNum: decodeSeqNum(r)}
	m.EndpointID = r.BMPString(1, 128)
	m.ConferenceID = decodeGUID(r)
	m.CallReferenceValue = uint16(r.Constrained(0, 65535))
	if opt[0] {
		decodeReason(r, callTypeRoot)
	}
	m.BandWidth = uint32(r.Constrained(0, ub32))
	if opt[1] {
		decodeNonStandard(r)
	}
	if ext {
		r.SkipExtensions()
	}
	return m
}

func (m *BandwidthRequest) encode(w *per.Writer) {
	adds := make([][]byte, 6)
	adds[0] = encodeCallIdentifier(GUID{})
	adds[5] = boolEnc(false) // answeredCall, mandatory
	sequence(w, adds, func() {
		w.Bits(0, 2)
		encodeSeqNum(w, m.RequestSeqNum)
		w.BMPString(m.EndpointID, 1, 128)
		m.ConferenceID.encode(w)
		w.Constrained(int64(m.CallReferenceValue), 0, 65535)
		w.Constrained(int64(m.BandWidth), 0, ub32)
	})
}

// BandwidthConfirm (BCF) grants a bandwidth.
type BandwidthConfirm struct {
	RequestSeqNum uint16
	BandWidth     uint32
}

func (*BandwidthConfirm) Tag() Tag         { return TagBCF }
func (m *BandwidthConfirm) SeqNum() uint16 { return m.RequestSeqNum }

func decodeBCF(r *per.Reader) *BandwidthConfirm {
	ext := r.Bit()
	opt := r.Preamble(1)
	m := &BandwidthConfirm{RequestSeqNum: decodeSeqNum(r), BandWidth: uint32(r.Constrained(0, ub32))}
	if opt[0] {
		decodeNonStandard(r)
	}
	if ext {
		r.SkipExtensions()
	}
	return m
}

func (m *BandwidthConfirm) encode(w *per.Writer) {
	sequence(w, nil, func() {
		w.Bit(false)
		encodeSeqNum(w, m.RequestSeqNum)
		w.Constrained(int64(m.BandWidth), 0, ub32)
	})
}
