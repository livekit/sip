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

// Package h225 encodes and decodes H.225.0 RAS messages (registration, admission and status),
// the protocol between H.323 endpoints and their gatekeeper.
//
// Types mirror H323-MESSAGES (h225.asn in h323plus, src/asn/h225.asn). Only what a
// registration gatekeeper uses is modelled: root components are always decoded in order (PER
// has no tags to skip by), while extension additions we do not use are skipped.
package h225

import (
	"fmt"
	"net/netip"
	"strings"

	"github.com/livekit/sip/pkg/h323/per"
)

const (
	// DialedDigitsAlphabet is the permitted alphabet of dialedDigits and NumberDigits.
	DialedDigitsAlphabet = "0123456789#*,"
	ub32                 = 4294967295
)

func init() {
	per.RegisterAlphabet(DialedDigitsAlphabet)
}

// ProtocolID is the H.225.0 version we speak (v4).
var ProtocolID = per.ParseOID("0.0.8.2250.0.4")

// ----------------------------------------------------------------------------------------------
// NonStandardParameter, H221NonStandard

// H221NonStandard identifies a vendor by T.35 country and manufacturer codes.
type H221NonStandard struct {
	CountryCode  uint8
	Extension    uint8
	Manufacturer uint16
}

func decodeH221(r *per.Reader) H221NonStandard {
	ext := r.Bit()
	v := H221NonStandard{
		CountryCode:  uint8(r.Constrained(0, 255)),
		Extension:    uint8(r.Constrained(0, 255)),
		Manufacturer: uint16(r.Constrained(0, 65535)),
	}
	if ext {
		r.SkipExtensions()
	}
	return v
}

func (v H221NonStandard) encode(w *per.Writer) {
	w.Bit(false)
	w.Constrained(int64(v.CountryCode), 0, 255)
	w.Constrained(int64(v.Extension), 0, 255)
	w.Constrained(int64(v.Manufacturer), 0, 65535)
}

// NonStandardParameter is H.225's vendor-specific data. It is decoded only to be skipped.
type NonStandardParameter struct {
	Object per.OID
	H221   *H221NonStandard
	Data   []byte
}

func decodeNonStandard(r *per.Reader) NonStandardParameter {
	var v NonStandardParameter
	switch idx, ext := r.Choice(2, true); {
	case ext:
		r.OpenType()
	case idx == 0:
		v.Object = r.OID()
	default:
		h := decodeH221(r)
		v.H221 = &h
	}
	v.Data = r.OctetString(0, per.Unbounded)
	return v
}

// ----------------------------------------------------------------------------------------------
// TransportAddress

// TransportAddress is an IP address and port. Other kinds (IPX, NetBIOS...) decode to an invalid
// AddrPort.
type TransportAddress struct {
	netip.AddrPort
}

// NewTransportAddress wraps an address.
func NewTransportAddress(a netip.AddrPort) TransportAddress { return TransportAddress{a} }

func decodeTransportAddress(r *per.Reader) TransportAddress {
	idx, ext := r.Choice(7, true)
	if ext {
		r.OpenType()
		return TransportAddress{}
	}
	switch idx {
	case 0: // ipAddress
		ip := r.OctetString(4, 4)
		port := r.Constrained(0, 65535)
		if r.Err() != nil {
			return TransportAddress{}
		}
		return TransportAddress{netip.AddrPortFrom(netip.AddrFrom4([4]byte(ip)), uint16(port))}
	case 1: // ipSourceRoute
		sext := r.Bit()
		ip := r.OctetString(4, 4)
		port := r.Constrained(0, 65535)
		n := r.Length()
		for i := 0; i < n && r.Err() == nil; i++ {
			r.OctetString(4, 4)
		}
		if _, cext := r.Choice(2, true); cext {
			r.OpenType()
		}
		if sext {
			r.SkipExtensions()
		}
		if r.Err() != nil {
			return TransportAddress{}
		}
		return TransportAddress{netip.AddrPortFrom(netip.AddrFrom4([4]byte(ip)), uint16(port))}
	case 2: // ipxAddress
		r.OctetString(6, 6)
		r.OctetString(4, 4)
		r.OctetString(2, 2)
	case 3: // ip6Address
		sext := r.Bit()
		ip := r.OctetString(16, 16)
		port := r.Constrained(0, 65535)
		if sext {
			r.SkipExtensions()
		}
		if r.Err() != nil {
			return TransportAddress{}
		}
		return TransportAddress{netip.AddrPortFrom(netip.AddrFrom16([16]byte(ip)), uint16(port))}
	case 4: // netBios
		r.OctetString(16, 16)
	case 5: // nsap
		r.OctetString(1, 20)
	case 6: // nonStandardAddress
		decodeNonStandard(r)
	}
	return TransportAddress{}
}

func (t TransportAddress) encode(w *per.Writer) {
	a := t.Addr().Unmap()
	if a.Is4() || !a.IsValid() {
		ip := a.As4()
		w.Choice(0, 7, true)
		w.OctetString(ip[:], 4, 4)
		w.Constrained(int64(t.Port()), 0, 65535)
		return
	}
	ip := a.As16()
	w.Choice(3, 7, true)
	w.Bit(false)
	w.OctetString(ip[:], 16, 16)
	w.Constrained(int64(t.Port()), 0, 65535)
}

func decodeTransportAddresses(r *per.Reader) []TransportAddress {
	n := r.Length()
	out := make([]TransportAddress, 0, min(n, 16))
	for i := 0; i < n && r.Err() == nil; i++ {
		out = append(out, decodeTransportAddress(r))
	}
	return out
}

func encodeTransportAddresses(w *per.Writer, ts []TransportAddress) {
	w.Length(len(ts))
	for _, t := range ts {
		t.encode(w)
	}
}

// ----------------------------------------------------------------------------------------------
// AliasAddress

// AliasKind is the alternative of an AliasAddress.
type AliasKind int

const (
	AliasDialedDigits AliasKind = iota // E.164 number
	AliasH323ID                        // a name
	AliasURL
	AliasTransport
	AliasEmail
	AliasPartyNumber
	AliasMobileUIM
	AliasIsupNumber
)

const aliasRootAlternatives = 2

// AliasAddress is an endpoint alias.
type AliasAddress struct {
	Kind      AliasKind
	Value     string           // digits, name, URL or e-mail
	Transport TransportAddress // AliasTransport
	raw       []byte           // encoding of kinds we do not model (party numbers...)
}

// DialedDigits returns an E.164 alias.
func DialedDigits(s string) AliasAddress { return AliasAddress{Kind: AliasDialedDigits, Value: s} }

// H323ID returns a name alias.
func H323ID(s string) AliasAddress { return AliasAddress{Kind: AliasH323ID, Value: s} }

func (a AliasAddress) String() string {
	switch a.Kind {
	case AliasDialedDigits:
		return a.Value
	case AliasH323ID:
		return "h323-id:" + a.Value
	case AliasURL:
		return "url:" + a.Value
	case AliasEmail:
		return "email:" + a.Value
	case AliasTransport:
		return "transport:" + a.Transport.String()
	}
	return fmt.Sprintf("alias-kind-%d", a.Kind)
}

// Equal reports whether two aliases are the same.
func (a AliasAddress) Equal(b AliasAddress) bool {
	return a.Kind == b.Kind && a.Value == b.Value && a.Transport == b.Transport && string(a.raw) == string(b.raw)
}

func decodeAlias(r *per.Reader) AliasAddress {
	idx, ext := r.Choice(aliasRootAlternatives, true)
	a := AliasAddress{Kind: AliasKind(idx)}
	if !ext {
		if idx == 0 {
			a.Value = r.IA5String(1, 128, DialedDigitsAlphabet)
		} else {
			a.Value = r.BMPString(1, 256)
		}
		return a
	}
	enc := r.OpenType()
	switch a.Kind {
	case AliasURL, AliasEmail:
		r.Sub(enc, func(s *per.Reader) { a.Value = s.IA5String(1, 512, "") })
	case AliasTransport:
		r.Sub(enc, func(s *per.Reader) { a.Transport = decodeTransportAddress(s) })
	default:
		a.raw = enc
	}
	return a
}

func (a AliasAddress) encode(w *per.Writer) {
	switch a.Kind {
	case AliasDialedDigits:
		w.Choice(0, aliasRootAlternatives, true)
		w.IA5String(a.Value, 1, 128, DialedDigitsAlphabet)
	case AliasH323ID:
		w.Choice(1, aliasRootAlternatives, true)
		w.BMPString(a.Value, 1, 256)
	case AliasURL, AliasEmail:
		w.ChoiceExt(int(a.Kind)-aliasRootAlternatives, per.Encode(func(w *per.Writer) { w.IA5String(a.Value, 1, 512, "") }))
	case AliasTransport:
		w.ChoiceExt(int(a.Kind)-aliasRootAlternatives, per.Encode(a.Transport.encode))
	default:
		w.ChoiceExt(int(a.Kind)-aliasRootAlternatives, a.raw)
	}
}

// ValidAlias reports whether an alias can be encoded.
func ValidAlias(a AliasAddress) bool {
	switch a.Kind {
	case AliasDialedDigits:
		if len(a.Value) < 1 || len(a.Value) > 128 {
			return false
		}
		for i := 0; i < len(a.Value); i++ {
			if !strings.ContainsRune(DialedDigitsAlphabet, rune(a.Value[i])) {
				return false
			}
		}
		return true
	case AliasH323ID:
		return a.Value != "" && len([]rune(a.Value)) <= 256
	case AliasURL, AliasEmail:
		return a.Value != "" && len(a.Value) <= 512
	case AliasTransport:
		return a.Transport.IsValid()
	}
	return a.raw != nil
}

func decodeAliases(r *per.Reader) []AliasAddress {
	n := r.Length()
	out := make([]AliasAddress, 0, min(n, 16))
	for i := 0; i < n && r.Err() == nil; i++ {
		out = append(out, decodeAlias(r))
	}
	return out
}

func encodeAliases(w *per.Writer, as []AliasAddress) {
	w.Length(len(as))
	for _, a := range as {
		a.encode(w)
	}
}

// ----------------------------------------------------------------------------------------------
// EndpointType, VendorIdentifier

// VendorIdentifier names an endpoint's maker and product.
type VendorIdentifier struct {
	Vendor    H221NonStandard
	ProductID []byte
	VersionID []byte
}

// String is "product version", for logs (like a SIP User-Agent).
func (v VendorIdentifier) String() string {
	s := strings.TrimRight(string(v.ProductID), "\x00 ")
	if ver := strings.TrimRight(string(v.VersionID), "\x00 "); ver != "" {
		s += " " + ver
	}
	if s == "" {
		s = fmt.Sprintf("t35:%d/%d/%d", v.Vendor.CountryCode, v.Vendor.Extension, v.Vendor.Manufacturer)
	}
	return s
}

func decodeVendor(r *per.Reader) VendorIdentifier {
	ext := r.Bit()
	opt := r.Preamble(2)
	v := VendorIdentifier{Vendor: decodeH221(r)}
	if opt[0] {
		v.ProductID = r.OctetString(1, 256)
	}
	if opt[1] {
		v.VersionID = r.OctetString(1, 256)
	}
	if ext {
		r.SkipExtensions()
	}
	return v
}

func (v VendorIdentifier) encode(w *per.Writer) {
	w.Bit(false)
	w.Bit(len(v.ProductID) > 0)
	w.Bit(len(v.VersionID) > 0)
	v.Vendor.encode(w)
	if len(v.ProductID) > 0 {
		w.OctetString(v.ProductID[:min(len(v.ProductID), 256)], 1, 256)
	}
	if len(v.VersionID) > 0 {
		w.OctetString(v.VersionID[:min(len(v.VersionID), 256)], 1, 256)
	}
}

// EndpointType says what kind of entity an endpoint is.
type EndpointType struct {
	Vendor        *VendorIdentifier
	Gatekeeper    bool
	Gateway       bool
	MCU           bool
	Terminal      bool
	MC            bool
	UndefinedNode bool
}

// Kind is a short description for logs.
func (e EndpointType) Kind() string {
	switch {
	case e.MCU:
		return "mcu"
	case e.Gateway:
		return "gateway"
	case e.Gatekeeper:
		return "gatekeeper"
	case e.Terminal:
		return "terminal"
	}
	return "undefined"
}

// decodeInfo decodes GatekeeperInfo, TerminalInfo and McuInfo: an optional NonStandardParameter,
// then extensions.
func decodeInfo(r *per.Reader) {
	ext := r.Bit()
	if r.Bit() {
		decodeNonStandard(r)
	}
	if ext {
		r.SkipExtensions()
	}
}

func decodeGatewayInfo(r *per.Reader) {
	ext := r.Bit()
	opt := r.Preamble(2)
	if opt[0] {
		n := r.Length()
		for i := 0; i < n && r.Err() == nil; i++ {
			// SupportedProtocols: a NonStandardParameter or one of eight XxxCaps, all
			// SEQUENCE { nonStandardData OPTIONAL, ... }.
			idx, cext := r.Choice(9, true)
			switch {
			case cext:
				r.OpenType()
			case idx == 0:
				decodeNonStandard(r)
			default:
				decodeInfo(r)
			}
		}
	}
	if opt[1] {
		decodeNonStandard(r)
	}
	if ext {
		r.SkipExtensions()
	}
}

func decodeEndpointType(r *per.Reader) EndpointType {
	ext := r.Bit()
	opt := r.Preamble(6)
	var e EndpointType
	if opt[0] {
		decodeNonStandard(r)
	}
	if opt[1] {
		v := decodeVendor(r)
		e.Vendor = &v
	}
	if opt[2] {
		decodeInfo(r)
		e.Gatekeeper = true
	}
	if opt[3] {
		decodeGatewayInfo(r)
		e.Gateway = true
	}
	if opt[4] {
		decodeInfo(r)
		e.MCU = true
	}
	if opt[5] {
		decodeInfo(r)
		e.Terminal = true
	}
	e.MC = r.Boolean()
	e.UndefinedNode = r.Boolean()
	if ext {
		r.SkipExtensions()
	}
	return e
}

func (e EndpointType) encode(w *per.Writer) {
	emptyInfo := func() { w.Bit(false); w.Bit(false) } // no extensions, no nonStandardData
	w.Bit(false)
	w.Bit(false) // nonStandardData
	w.Bit(e.Vendor != nil)
	w.Bit(e.Gatekeeper)
	w.Bit(e.Gateway)
	w.Bit(e.MCU)
	w.Bit(e.Terminal)
	if e.Vendor != nil {
		e.Vendor.encode(w)
	}
	if e.Gatekeeper {
		emptyInfo()
	}
	if e.Gateway {
		w.Bit(false)
		w.Bit(false)
		w.Bit(false)
	}
	if e.MCU {
		emptyInfo()
	}
	if e.Terminal {
		emptyInfo()
	}
	w.Boolean(e.MC)
	w.Boolean(e.UndefinedNode)
}

// ----------------------------------------------------------------------------------------------
// QseriesOptions (only skipped)

func skipQseriesOptions(r *per.Reader) {
	ext := r.Bit()
	r.Bits(7)
	qext := r.Bit() // Q954Details
	r.Bits(2)
	if qext {
		r.SkipExtensions()
	}
	if ext {
		r.SkipExtensions()
	}
}
