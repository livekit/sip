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
	"slices"

	"github.com/livekit/sip/pkg/h323/per"
)

// Generic extensibility (H.460.1): features announced in FeatureSets and data carried as
// GenericData, identified by GenericIdentifiers. H.460.18 (NAT traversal for signalling) is
// negotiated and used with them.

// H.460 feature numbers.
const (
	FeatureH4609  = 9  // QoS monitoring
	FeatureH46018 = 18 // signalling traversal
	FeatureH46019 = 19 // media traversal
)

// GenericIdentifier identifies generic data: a standard number (an H.460 feature), an OID, or a
// non-standard GUID. Only standard identifiers are modelled; others decode to Standard -1.
type GenericIdentifier struct {
	Standard int
}

func decodeGenericIdentifier(r *per.Reader) GenericIdentifier {
	idx, ext := r.Choice(3, true)
	switch {
	case ext:
		r.OpenType()
	case idx == 0:
		if r.Bit() { // outside the root range
			return GenericIdentifier{Standard: int(r.Integer())}
		}
		return GenericIdentifier{Standard: int(r.Constrained(0, 16383))}
	case idx == 1:
		r.OID()
	default:
		r.OctetString(16, 16)
	}
	return GenericIdentifier{Standard: -1}
}

func (g GenericIdentifier) encode(w *per.Writer) {
	w.Choice(0, 3, true)
	w.Bit(false)
	w.Constrained(int64(g.Standard), 0, 16383)
}

// Content is the value of an EnumeratedParameter. Only the alternatives we use are modelled.
type Content struct {
	Raw       []byte
	Number    *uint32
	Bool      *bool
	Transport *TransportAddress
}

func decodeContent(r *per.Reader) Content {
	var c Content
	idx, ext := r.Choice(12, true)
	if ext {
		r.OpenType()
		return c
	}
	switch idx {
	case 0:
		c.Raw = r.OctetString(0, per.Unbounded)
	case 1:
		r.IA5String(0, per.Unbounded, "")
	case 2:
		r.BMPString(0, per.Unbounded)
	case 3:
		b := r.Boolean()
		c.Bool = &b
	case 4, 5, 6:
		ub := []int64{255, 65535, ub32}[idx-4]
		n := uint32(r.Constrained(0, ub))
		c.Number = &n
	case 7:
		decodeGenericIdentifier(r)
	case 8:
		decodeAlias(r)
	case 9:
		t := decodeTransportAddress(r)
		c.Transport = &t
	case 10:
		n := r.ConstrainedLength(1, 512)
		for i := 0; i < n && r.Err() == nil; i++ {
			decodeEnumeratedParameter(r)
		}
	case 11:
		n := r.ConstrainedLength(1, 16)
		for i := 0; i < n && r.Err() == nil; i++ {
			decodeGenericData(r)
		}
	}
	return c
}

func (c Content) encode(w *per.Writer) {
	switch {
	case c.Raw != nil:
		w.Choice(0, 12, true)
		w.OctetString(c.Raw, 0, per.Unbounded)
	case c.Bool != nil:
		w.Choice(3, 12, true)
		w.Boolean(*c.Bool)
	case c.Number != nil:
		w.Choice(6, 12, true)
		w.Constrained(int64(*c.Number), 0, ub32)
	case c.Transport != nil:
		w.Choice(9, 12, true)
		c.Transport.encode(w)
	default:
		panic("h225: empty Content")
	}
}

// EnumeratedParameter is one parameter of generic data.
type EnumeratedParameter struct {
	ID      GenericIdentifier
	Content *Content
}

func decodeEnumeratedParameter(r *per.Reader) EnumeratedParameter {
	ext := r.Bit()
	hasContent := r.Bit()
	p := EnumeratedParameter{ID: decodeGenericIdentifier(r)}
	if hasContent {
		c := decodeContent(r)
		p.Content = &c
	}
	if ext {
		r.SkipExtensions()
	}
	return p
}

func (p EnumeratedParameter) encode(w *per.Writer) {
	w.Bit(false)
	w.Bit(p.Content != nil)
	p.ID.encode(w)
	if p.Content != nil {
		p.Content.encode(w)
	}
}

// GenericData is a feature descriptor or a piece of generic data.
type GenericData struct {
	ID     GenericIdentifier
	Params []EnumeratedParameter
}

// Param returns the parameter with a standard identifier.
func (g GenericData) Param(id int) (EnumeratedParameter, bool) {
	for _, p := range g.Params {
		if p.ID.Standard == id {
			return p, true
		}
	}
	return EnumeratedParameter{}, false
}

func decodeGenericData(r *per.Reader) GenericData {
	ext := r.Bit()
	hasParams := r.Bit()
	g := GenericData{ID: decodeGenericIdentifier(r)}
	if hasParams {
		n := r.ConstrainedLength(1, 512)
		for i := 0; i < n && r.Err() == nil; i++ {
			g.Params = append(g.Params, decodeEnumeratedParameter(r))
		}
	}
	if ext {
		r.SkipExtensions()
	}
	return g
}

func (g GenericData) encode(w *per.Writer) {
	w.Bit(false)
	w.Bit(len(g.Params) > 0)
	g.ID.encode(w)
	if len(g.Params) > 0 {
		w.ConstrainedLength(len(g.Params), 1, 512)
		for _, p := range g.Params {
			p.encode(w)
		}
	}
}

func decodeGenericDataList(r *per.Reader) []GenericData {
	n := r.Length()
	out := make([]GenericData, 0, min(n, 16))
	for i := 0; i < n && r.Err() == nil; i++ {
		out = append(out, decodeGenericData(r))
	}
	return out
}

func encodeGenericDataList(w *per.Writer, gs []GenericData) {
	w.Length(len(gs))
	for _, g := range gs {
		g.encode(w)
	}
}

// FeatureSet lists the H.460 features an entity needs, desires and supports.
type FeatureSet struct {
	Needed    []GenericData
	Desired   []GenericData
	Supported []GenericData
}

// Has reports whether a standard feature is in any of the lists.
func (f *FeatureSet) Has(feature int) bool {
	if f == nil {
		return false
	}
	is := func(g GenericData) bool { return g.ID.Standard == feature }
	return slices.ContainsFunc(f.Needed, is) || slices.ContainsFunc(f.Desired, is) || slices.ContainsFunc(f.Supported, is)
}

func decodeFeatureSet(r *per.Reader) *FeatureSet {
	ext := r.Bit()
	opt := r.Preamble(3)
	r.Boolean() // replacementFeatureSet
	f := &FeatureSet{}
	if opt[0] {
		f.Needed = decodeGenericDataList(r)
	}
	if opt[1] {
		f.Desired = decodeGenericDataList(r)
	}
	if opt[2] {
		f.Supported = decodeGenericDataList(r)
	}
	if ext {
		r.SkipExtensions()
	}
	return f
}

func (f *FeatureSet) encode(w *per.Writer) {
	w.Bit(false)
	w.Bit(len(f.Needed) > 0)
	w.Bit(len(f.Desired) > 0)
	w.Bit(len(f.Supported) > 0)
	w.Boolean(false)
	if len(f.Needed) > 0 {
		encodeGenericDataList(w, f.Needed)
	}
	if len(f.Desired) > 0 {
		encodeGenericDataList(w, f.Desired)
	}
	if len(f.Supported) > 0 {
		encodeGenericDataList(w, f.Supported)
	}
}

func featureSetEnc(f *FeatureSet) []byte {
	if f == nil {
		return nil
	}
	return per.Encode(f.encode)
}

// ----------------------------------------------------------------------------------------------
// H.460.18

// IncomingCallIndication (H.460.18) tells an endpoint behind NAT to open a call signalling
// connection to callSignallingAddress, for the call callID.
type IncomingCallIndication struct {
	CallSignallingAddress TransportAddress
	CallID                GUID
}

// Encode returns its PER encoding (the raw content of generic data parameter 1).
func (m IncomingCallIndication) Encode() []byte {
	return per.Encode(func(w *per.Writer) {
		w.Bit(false)
		m.CallSignallingAddress.encode(w)
		w.Bit(false) // CallIdentifier extensions
		m.CallID.encode(w)
	})
}

// DecodeIncomingCallIndication decodes an IncomingCallIndication.
func DecodeIncomingCallIndication(b []byte) (IncomingCallIndication, error) {
	r := per.NewReader(b)
	ext := r.Bit()
	m := IncomingCallIndication{CallSignallingAddress: decodeTransportAddress(r), CallID: decodeCallIdentifier(r)}
	if ext {
		r.SkipExtensions()
	}
	return m, r.Err()
}

// H46018IncomingCall is the generic data of an SCI announcing an incoming call.
func H46018IncomingCall(ici IncomingCallIndication) GenericData {
	return GenericData{
		ID:     GenericIdentifier{Standard: FeatureH46018},
		Params: []EnumeratedParameter{{ID: GenericIdentifier{Standard: 1}, Content: &Content{Raw: ici.Encode()}}},
	}
}

// ServiceControlIndication (SCI) carries service information to an endpoint. With H.460.18 it
// announces an incoming call.
type ServiceControlIndication struct {
	RequestSeqNum uint16
	GenericData   []GenericData
}

func (*ServiceControlIndication) Tag() Tag         { return TagSCI }
func (m *ServiceControlIndication) SeqNum() uint16 { return m.RequestSeqNum }

// IncomingCall returns the H.460.18 incoming call indication the SCI carries.
func (m *ServiceControlIndication) IncomingCall() (IncomingCallIndication, bool) {
	for _, g := range m.GenericData {
		if g.ID.Standard != FeatureH46018 {
			continue
		}
		if p, ok := g.Param(1); ok && p.Content != nil && p.Content.Raw != nil {
			ici, err := DecodeIncomingCallIndication(p.Content.Raw)
			return ici, err == nil
		}
	}
	return IncomingCallIndication{}, false
}

func decodeSCI(r *per.Reader) *ServiceControlIndication {
	ext := r.Bit()
	opt := r.Preamble(8)
	m := &ServiceControlIndication{RequestSeqNum: decodeSeqNum(r)}
	if opt[0] {
		decodeNonStandard(r)
	}
	n := r.Length() // serviceControl
	for i := 0; i < n && r.Err() == nil; i++ {
		sext := r.Bit()
		hasContents := r.Bit()
		r.Constrained(0, 255)
		if hasContents {
			idx, cext := r.Choice(4, true)
			switch {
			case cext:
				r.OpenType()
			case idx == 0:
				r.IA5String(0, 512, "")
			case idx == 1:
				r.OctetString(0, per.Unbounded)
			case idx == 2:
				decodeNonStandard(r)
			default:
				r.Fail(fmt.Errorf("h225: callCreditServiceControl not supported"))
			}
		}
		decodeReason(r, 3)
		if sext {
			r.SkipExtensions()
		}
	}
	if opt[1] {
		r.BMPString(1, 128)
	}
	if opt[2] {
		cext := r.Bit()
		decodeCallIdentifier(r)
		decodeGUID(r)
		r.Boolean()
		if cext {
			r.SkipExtensions()
		}
	}
	if opt[3] {
		decodeClearTokens(r)
	}
	if opt[4] {
		decodeCryptoTokens(r)
	}
	if opt[5] {
		r.Fail(fmt.Errorf("h225: SCI integrity check value not supported"))
	}
	if opt[6] {
		decodeFeatureSet(r)
	}
	if opt[7] {
		m.GenericData = decodeGenericDataList(r)
	}
	if ext {
		r.SkipExtensions()
	}
	return m
}

func (m *ServiceControlIndication) encode(w *per.Writer) {
	w.Bit(false)
	w.Bits(0, 7) // nonStandardData ... featureSet
	w.Bit(len(m.GenericData) > 0)
	encodeSeqNum(w, m.RequestSeqNum)
	// serviceControl: one session being opened (Tandberg and Poly expect it).
	w.Length(1)
	w.Bit(false)
	w.Bit(false)
	w.Constrained(0, 0, 255)
	w.Choice(0, 3, true)
	if len(m.GenericData) > 0 {
		encodeGenericDataList(w, m.GenericData)
	}
}

// ServiceControlResponse (SCR) answers an SCI.
type ServiceControlResponse struct {
	RequestSeqNum uint16
	Result        int // -1 when absent
}

func (*ServiceControlResponse) Tag() Tag         { return TagSCR }
func (m *ServiceControlResponse) SeqNum() uint16 { return m.RequestSeqNum }

func decodeSCR(r *per.Reader) *ServiceControlResponse {
	ext := r.Bit()
	opt := r.Preamble(7)
	m := &ServiceControlResponse{RequestSeqNum: decodeSeqNum(r), Result: -1}
	if opt[0] {
		m.Result = decodeReason(r, 5)
	}
	if opt[1] {
		decodeNonStandard(r)
	}
	if opt[2] {
		decodeClearTokens(r)
	}
	if opt[3] {
		decodeCryptoTokens(r)
	}
	if opt[4] {
		r.Fail(fmt.Errorf("h225: SCR integrity check value not supported"))
	}
	if opt[5] {
		decodeFeatureSet(r)
	}
	if opt[6] {
		decodeGenericDataList(r)
	}
	if ext {
		r.SkipExtensions()
	}
	return m
}

func (m *ServiceControlResponse) encode(w *per.Writer) {
	w.Bit(false)
	w.Bit(m.Result >= 0)
	w.Bits(0, 6)
	encodeSeqNum(w, m.RequestSeqNum)
	if m.Result >= 0 {
		w.Choice(m.Result, 5, true)
	}
}
