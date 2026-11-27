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

// Package per encodes and decodes ASN.1 values with the ALIGNED variant of the Packed Encoding
// Rules (ITU-T X.691), as used by H.225.0 and H.235.
//
// It has no knowledge of any ASN.1 module: callers encode each type field by field, in the
// order of its definition. Behaviour follows PTLib's PPER_Stream (used by h323plus), which is
// what most H.323 equipment interoperates with.
//
// Extension additions of SEQUENCEs and extension alternatives of CHOICEs are encoded as open
// types (length-prefixed octets), so a decoder can skip the ones it does not know. That is what
// makes decoding a subset of a large, extensible schema safe.
package per

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf16"
)

// Unbounded marks a size or value constraint without an upper bound.
const Unbounded = -1

var (
	// ErrTruncated is returned when the input ends inside a value.
	ErrTruncated = errors.New("per: truncated input")
	// ErrFragmented is returned for fragmented lengths (16K and more), which RAS never uses.
	ErrFragmented = errors.New("per: fragmented length not supported")
)

// OID is an OBJECT IDENTIFIER.
type OID []uint32

// ParseOID parses a dotted OID such as "0.0.8.235.0.2.5". It panics on malformed input:
// it is meant for constants.
func ParseOID(s string) OID {
	parts := strings.Split(s, ".")
	oid := make(OID, len(parts))
	for i, p := range parts {
		n, err := strconv.ParseUint(p, 10, 32)
		if err != nil {
			panic("per: bad OID " + s)
		}
		oid[i] = uint32(n)
	}
	return oid
}

func (o OID) String() string {
	var b strings.Builder
	for i, n := range o {
		if i > 0 {
			b.WriteByte('.')
		}
		b.WriteString(strconv.FormatUint(uint64(n), 10))
	}
	return b.String()
}

// Equal reports whether two OIDs are the same.
func (o OID) Equal(p OID) bool {
	if len(o) != len(p) {
		return false
	}
	for i := range o {
		if o[i] != p[i] {
			return false
		}
	}
	return true
}

// bitsFor is the number of bits needed to encode values 0..n-1 (n >= 1).
func bitsFor(n uint64) int {
	b := 0
	for b < 64 && n > uint64(1)<<b {
		b++
	}
	return b
}

// octetsFor is the number of octets needed for v, at least one.
func octetsFor(v uint64) int {
	n := 1
	for v > 0xff {
		v >>= 8
		n++
	}
	return n
}

// charBits returns the aligned bits per character of a known-multiplier string with the given
// permitted alphabet, and whether characters are encoded as their index in the alphabet.
// An empty alphabet is all of IA5String (8 bits, values as is).
func charBits(alphabet string) (int, bool) {
	if alphabet == "" {
		return 8, false
	}
	b := bitsFor(uint64(len(alphabet)))
	// The ALIGNED variant rounds up to a power of two.
	for _, p := range []int{1, 2, 4, 8, 16} {
		if b <= p {
			b = p
			break
		}
	}
	maxCode := 0
	for i := 0; i < len(alphabet); i++ {
		maxCode = max(maxCode, int(alphabet[i]))
	}
	// Values are used as is when the largest one fits; otherwise the index in the (sorted)
	// alphabet. PTLib only uses values when the canonical 7 bits fit.
	return b, b < 7 || maxCode >= 1<<b
}

// ----------------------------------------------------------------------------------------------
// Writer

// Writer accumulates a PER encoding.
type Writer struct {
	buf  []byte
	nbit int // bits written
}

// Bit writes one bit.
func (w *Writer) Bit(b bool) {
	if w.nbit%8 == 0 {
		w.buf = append(w.buf, 0)
	}
	if b {
		w.buf[len(w.buf)-1] |= 0x80 >> (w.nbit % 8)
	}
	w.nbit++
}

// Bits writes the low n bits of v, most significant first.
func (w *Writer) Bits(v uint64, n int) {
	for i := n - 1; i >= 0; i-- {
		w.Bit(v>>i&1 == 1)
	}
}

// Align pads with zero bits to an octet boundary.
func (w *Writer) Align() {
	w.nbit = (w.nbit + 7) &^ 7
}

// Octets writes octet-aligned bytes.
func (w *Writer) Octets(b []byte) {
	w.Align()
	w.buf = append(w.buf, b...)
	w.nbit += 8 * len(b)
}

// Bytes returns the complete encoding, padded to an octet. An empty encoding is one zero octet
// (X.691 §10.1.3), as required for open types and top-level values.
func (w *Writer) Bytes() []byte {
	if w.nbit == 0 {
		return []byte{0}
	}
	return w.buf
}

// Len is the number of bits written so far.
func (w *Writer) Len() int { return w.nbit }

// Constrained writes a constrained whole number lb <= v <= ub (X.691 §10.5).
func (w *Writer) Constrained(v, lb, ub int64) {
	if v < lb || v > ub {
		panic(fmt.Sprintf("per: %d outside %d..%d", v, lb, ub))
	}
	rng := uint64(ub-lb) + 1 // 0 when the range is all of uint64
	off := uint64(v - lb)
	switch {
	case rng == 1:
	case rng != 0 && rng <= 255:
		w.Bits(off, bitsFor(rng))
	case rng == 256:
		w.Align()
		w.Bits(off, 8)
	case rng != 0 && rng <= 65536:
		w.Align()
		w.Bits(off, 16)
	default:
		n := octetsFor(off)
		w.Constrained(int64(n), 1, int64(octetsFor(uint64(ub-lb))))
		w.Align()
		w.Bits(off, 8*n)
	}
}

// Length writes an unconstrained length determinant (X.691 §10.9.3.5-7).
func (w *Writer) Length(n int) {
	w.Align()
	switch {
	case n < 128:
		w.Bits(uint64(n), 8)
	case n < 16384:
		w.Bits(uint64(n)|0x8000, 16)
	default:
		panic("per: length too large")
	}
}

// ConstrainedLength writes a length in lb..ub (ub may be Unbounded).
func (w *Writer) ConstrainedLength(n, lb, ub int) {
	if ub != Unbounded && ub < 65536 {
		w.Constrained(int64(n), int64(lb), int64(ub))
		return
	}
	w.Length(n)
}

// SmallNumber writes a normally small non-negative whole number (X.691 §10.6).
func (w *Writer) SmallNumber(n int) {
	if n <= 63 {
		w.Bit(false)
		w.Bits(uint64(n), 6)
		return
	}
	w.Bit(true)
	k := octetsFor(uint64(n))
	w.Length(k)
	w.Bits(uint64(n), 8*k)
}

// Integer writes an unconstrained INTEGER as a minimal two's complement number.
func (w *Writer) Integer(v int64) {
	n := 1
	for n < 8 && (v >= 0 && v >= int64(1)<<(8*n-1) || v < 0 && v < -(int64(1)<<(8*n-1))) {
		n++
	}
	w.Length(n)
	w.Bits(uint64(v), 8*n)
}

// Boolean writes a BOOLEAN.
func (w *Writer) Boolean(b bool) { w.Bit(b) }

// Choice writes the index of a CHOICE's root alternative.
func (w *Writer) Choice(idx, nRoot int, extensible bool) {
	if extensible {
		w.Bit(false)
	}
	w.Constrained(int64(idx), 0, int64(nRoot-1))
}

// ChoiceExt writes an extension alternative (index counted from the first addition) with its
// encoded value.
func (w *Writer) ChoiceExt(idx int, value []byte) {
	w.Bit(true)
	w.SmallNumber(idx)
	w.OpenType(value)
}

// OctetString writes an OCTET STRING with SIZE(lb..ub) (ub may be Unbounded).
func (w *Writer) OctetString(b []byte, lb, ub int) {
	if lb == ub {
		switch {
		case ub == 0:
		case ub <= 2:
			for _, c := range b[:ub] {
				w.Bits(uint64(c), 8)
			}
		default:
			w.Octets(b[:ub])
		}
		return
	}
	w.ConstrainedLength(len(b), lb, ub)
	if len(b) > 0 {
		w.Octets(b)
	}
}

// BitString writes a BIT STRING of nbits bits (taken from the top of b) with SIZE(lb..ub).
func (w *Writer) BitString(b []byte, nbits, lb, ub int) {
	if lb != ub {
		w.ConstrainedLength(nbits, lb, ub)
	}
	if nbits == 0 {
		return
	}
	if nbits > 16 {
		w.Align()
	}
	for i := 0; i < nbits; i++ {
		w.Bit(b[i/8]&(0x80>>(i%8)) != 0)
	}
}

// OID writes an OBJECT IDENTIFIER.
func (w *Writer) OID(oid OID) {
	enc := EncodeOIDContents(oid)
	w.Length(len(enc))
	w.Octets(enc)
}

// EncodeOIDContents is the BER contents octets of an OID.
func EncodeOIDContents(oid OID) []byte {
	var out []byte
	put := func(v uint64) {
		var tmp [10]byte
		i := len(tmp) - 1
		tmp[i] = byte(v & 0x7f)
		for v >>= 7; v > 0; v >>= 7 {
			i--
			tmp[i] = byte(v&0x7f) | 0x80
		}
		out = append(out, tmp[i:]...)
	}
	switch len(oid) {
	case 0:
		return nil
	case 1:
		put(uint64(oid[0]) * 40)
		return out
	}
	put(uint64(oid[0])*40 + uint64(oid[1]))
	for _, n := range oid[2:] {
		put(uint64(n))
	}
	return out
}

// IA5String writes an IA5String with SIZE(lb..ub) and an optional permitted alphabet.
// Characters outside the alphabet are an encoding error and panic.
func (w *Writer) IA5String(s string, lb, ub int, alphabet string) {
	b, index := charBits(alphabet)
	w.ConstrainedLength(len(s), lb, ub)
	if len(s) == 0 {
		return
	}
	if ub == Unbounded || ub*b > 16 {
		w.Align()
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if index {
			k := strings.IndexByte(sortedAlphabet(alphabet), c)
			if k < 0 {
				panic(fmt.Sprintf("per: %q not in alphabet %q", c, alphabet))
			}
			w.Bits(uint64(k), b)
		} else {
			w.Bits(uint64(c), b)
		}
	}
}

// BMPString writes a BMPString (UTF-16 code units) with SIZE(lb..ub).
func (w *Writer) BMPString(s string, lb, ub int) {
	u := utf16.Encode([]rune(s))
	w.ConstrainedLength(len(u), lb, ub)
	if len(u) == 0 {
		return
	}
	if ub == Unbounded || ub*16 > 16 {
		w.Align()
	}
	for _, c := range u {
		w.Bits(uint64(c), 16)
	}
}

// OpenType writes a complete encoding as an open type.
func (w *Writer) OpenType(enc []byte) {
	if len(enc) == 0 {
		enc = []byte{0}
	}
	w.Length(len(enc))
	w.Octets(enc)
}

// Extensions writes a SEQUENCE's extension bitmap and additions. additions[i] is the complete
// encoding of addition i, or nil when absent. Trailing absent additions are not listed.
// Call it only when the extension bit was set.
func (w *Writer) Extensions(additions [][]byte) {
	n := len(additions)
	for n > 0 && additions[n-1] == nil {
		n--
	}
	if n == 0 {
		panic("per: extension bit set without additions")
	}
	w.SmallNumber(n - 1)
	for _, a := range additions[:n] {
		w.Bit(a != nil)
	}
	for _, a := range additions[:n] {
		if a != nil {
			w.OpenType(a)
		}
	}
}

// Encode runs fn on a new Writer and returns the complete encoding.
func Encode(fn func(w *Writer)) []byte {
	var w Writer
	fn(&w)
	return w.Bytes()
}

var sortedAlphabets = map[string]string{}

func sortedAlphabet(a string) string {
	if s, ok := sortedAlphabets[a]; ok {
		return s
	}
	b := []byte(a)
	for i := 1; i < len(b); i++ {
		for j := i; j > 0 && b[j] < b[j-1]; j-- {
			b[j], b[j-1] = b[j-1], b[j]
		}
	}
	return string(b)
}

// RegisterAlphabet precomputes a permitted alphabet's sorted form. Call it from package init
// for every alphabet used, so lookups never write the shared map concurrently.
func RegisterAlphabet(a string) {
	sortedAlphabets[a] = sortedAlphabet(a)
}

// ----------------------------------------------------------------------------------------------
// Reader

// Reader decodes a PER encoding. Errors are sticky: after the first one every method returns
// zero values, and Err reports it.
type Reader struct {
	buf []byte
	pos int // bit position
	err error
}

// NewReader decodes b.
func NewReader(b []byte) *Reader { return &Reader{buf: b} }

// Err is the first error met, if any.
func (r *Reader) Err() error { return r.err }

// Fail records an error (the first one wins).
func (r *Reader) Fail(err error) {
	if r.err == nil {
		r.err = err
	}
}

// Failf records a formatted error.
func (r *Reader) Failf(format string, args ...any) { r.Fail(fmt.Errorf("per: "+format, args...)) }

// BitPos is the current bit position.
func (r *Reader) BitPos() int { return r.pos }

// Remaining is the number of unread bits.
func (r *Reader) Remaining() int { return 8*len(r.buf) - r.pos }

func (r *Reader) need(n int) bool {
	if r.err != nil {
		return false
	}
	if n < 0 || r.Remaining() < n {
		r.err = ErrTruncated
		return false
	}
	return true
}

// Bit reads one bit.
func (r *Reader) Bit() bool {
	if !r.need(1) {
		return false
	}
	b := r.buf[r.pos/8]&(0x80>>(r.pos%8)) != 0
	r.pos++
	return b
}

// Bits reads n <= 64 bits.
func (r *Reader) Bits(n int) uint64 {
	if !r.need(n) {
		return 0
	}
	var v uint64
	for i := 0; i < n; i++ {
		v = v<<1 | uint64(r.buf[r.pos/8]>>(7-r.pos%8)&1)
		r.pos++
	}
	return v
}

// Align skips to the next octet boundary.
func (r *Reader) Align() {
	p := (r.pos + 7) &^ 7
	if p > 8*len(r.buf) {
		r.Fail(ErrTruncated)
		return
	}
	r.pos = p
}

// Octets reads n octet-aligned bytes.
func (r *Reader) Octets(n int) []byte {
	r.Align()
	if !r.need(8 * n) {
		return nil
	}
	out := make([]byte, n)
	copy(out, r.buf[r.pos/8:])
	r.pos += 8 * n
	return out
}

// Constrained reads a constrained whole number in lb..ub.
func (r *Reader) Constrained(lb, ub int64) int64 {
	rng := uint64(ub-lb) + 1
	var off uint64
	switch {
	case rng == 1:
	case rng != 0 && rng <= 255:
		off = r.Bits(bitsFor(rng))
	case rng == 256:
		r.Align()
		off = r.Bits(8)
	case rng != 0 && rng <= 65536:
		r.Align()
		off = r.Bits(16)
	default:
		n := r.Constrained(1, int64(octetsFor(uint64(ub-lb))))
		r.Align()
		off = r.Bits(int(8 * n))
	}
	if r.err != nil {
		return lb
	}
	v := lb + int64(off)
	if off > uint64(ub-lb) {
		r.Failf("value %d outside %d..%d", v, lb, ub)
		return lb
	}
	return v
}

// Length reads an unconstrained length determinant.
func (r *Reader) Length() int {
	r.Align()
	b := r.Bits(8)
	switch {
	case b&0x80 == 0:
		return int(b)
	case b&0x40 == 0:
		return int(b&0x3f)<<8 | int(r.Bits(8))
	default:
		r.Fail(ErrFragmented)
		return 0
	}
}

// ConstrainedLength reads a length in lb..ub (ub may be Unbounded).
func (r *Reader) ConstrainedLength(lb, ub int) int {
	if ub != Unbounded && ub < 65536 {
		return int(r.Constrained(int64(lb), int64(ub)))
	}
	n := r.Length()
	if n < lb {
		r.Failf("length %d below %d", n, lb)
		return 0
	}
	return n
}

// SmallNumber reads a normally small non-negative whole number.
func (r *Reader) SmallNumber() int {
	if !r.Bit() {
		return int(r.Bits(6))
	}
	n := r.Length()
	if n > 4 {
		r.Failf("small number of %d octets", n)
		return 0
	}
	return int(r.Bits(8 * n))
}

// Integer reads an unconstrained INTEGER (two's complement).
func (r *Reader) Integer() int64 {
	n := r.Length()
	if n < 1 || n > 8 {
		r.Failf("integer of %d octets", n)
		return 0
	}
	v := r.Bits(8 * n)
	if n < 8 && v&(1<<(8*n-1)) != 0 {
		v |= ^uint64(0) << (8 * n) // sign-extend
	}
	return int64(v)
}

// Boolean reads a BOOLEAN.
func (r *Reader) Boolean() bool { return r.Bit() }

// Choice reads a CHOICE index. For an extension alternative it returns nRoot+i and ext=true;
// its value then follows as an open type.
func (r *Reader) Choice(nRoot int, extensible bool) (idx int, ext bool) {
	if extensible && r.Bit() {
		return nRoot + r.SmallNumber(), true
	}
	return int(r.Constrained(0, int64(nRoot-1))), false
}

// OctetString reads an OCTET STRING with SIZE(lb..ub).
func (r *Reader) OctetString(lb, ub int) []byte {
	if lb == ub {
		switch {
		case ub == 0:
			return []byte{}
		case ub <= 2:
			out := make([]byte, ub)
			for i := range out {
				out[i] = byte(r.Bits(8))
			}
			return out
		default:
			return r.Octets(ub)
		}
	}
	n := r.ConstrainedLength(lb, ub)
	if n == 0 {
		return []byte{}
	}
	return r.Octets(n)
}

// BitString reads a BIT STRING with SIZE(lb..ub). It returns the bits packed from the top of
// the first byte, and their number.
func (r *Reader) BitString(lb, ub int) ([]byte, int) {
	n := lb
	if lb != ub {
		n = r.ConstrainedLength(lb, ub)
	}
	if n == 0 || r.err != nil {
		return []byte{}, 0
	}
	if !r.need(n) {
		return nil, 0
	}
	if n > 16 {
		r.Align()
	}
	out := make([]byte, (n+7)/8)
	for i := 0; i < n; i++ {
		if r.Bit() {
			out[i/8] |= 0x80 >> (i % 8)
		}
	}
	return out, n
}

// OID reads an OBJECT IDENTIFIER.
func (r *Reader) OID() OID {
	enc := r.Octets(r.Length())
	if r.err != nil {
		return nil
	}
	var oid OID
	var v uint64
	for i, c := range enc {
		v = v<<7 | uint64(c&0x7f)
		if v > 0xffffffff {
			r.Failf("OID arc too large")
			return nil
		}
		if c&0x80 != 0 {
			if i == len(enc)-1 {
				r.Failf("truncated OID")
				return nil
			}
			continue
		}
		if len(oid) == 0 {
			a := min(v/40, 2)
			oid = append(oid, uint32(a), uint32(v-40*a))
		} else {
			oid = append(oid, uint32(v))
		}
		v = 0
	}
	return oid
}

// IA5String reads an IA5String with SIZE(lb..ub) and an optional permitted alphabet.
func (r *Reader) IA5String(lb, ub int, alphabet string) string {
	b, index := charBits(alphabet)
	n := r.ConstrainedLength(lb, ub)
	if n == 0 || !r.need(0) {
		return ""
	}
	if ub == Unbounded || ub*b > 16 {
		r.Align()
	}
	if !r.need(n * b) {
		return ""
	}
	sorted := sortedAlphabet(alphabet)
	out := make([]byte, n)
	for i := range out {
		c := r.Bits(b)
		if index {
			if int(c) >= len(sorted) {
				r.Failf("character index %d outside alphabet", c)
				return ""
			}
			out[i] = sorted[c]
		} else {
			out[i] = byte(c)
		}
	}
	return string(out)
}

// BMPString reads a BMPString with SIZE(lb..ub).
func (r *Reader) BMPString(lb, ub int) string {
	n := r.ConstrainedLength(lb, ub)
	if n == 0 || !r.need(0) {
		return ""
	}
	if ub == Unbounded || ub*16 > 16 {
		r.Align()
	}
	if !r.need(16 * n) {
		return ""
	}
	u := make([]uint16, n)
	for i := range u {
		u[i] = uint16(r.Bits(16))
	}
	return string(utf16.Decode(u))
}

// OpenType reads an open type's encoding.
func (r *Reader) OpenType() []byte {
	return r.Octets(r.Length())
}

// Sub decodes an open type with fn, and fails the outer reader if fn fails.
func (r *Reader) Sub(enc []byte, fn func(r *Reader)) {
	if r.err != nil {
		return
	}
	s := NewReader(enc)
	fn(s)
	if s.err != nil {
		r.Fail(s.err)
	}
}

// Extensions reads a SEQUENCE's extension bitmap and additions; call it only when the
// extension bit was set. fn is called for each present addition with a reader over its
// encoding; additions fn does not read are skipped.
func (r *Reader) Extensions(fn func(i int, r *Reader)) {
	n := r.SmallNumber() + 1
	if r.err != nil {
		return
	}
	present := make([]bool, n)
	for i := range present {
		present[i] = r.Bit()
	}
	for i, p := range present {
		if !p {
			continue
		}
		enc := r.OpenType()
		if r.err != nil {
			return
		}
		if fn != nil {
			r.Sub(enc, func(s *Reader) { fn(i, s) })
		}
	}
}

// SkipExtensions reads and discards a SEQUENCE's extension additions.
func (r *Reader) SkipExtensions() { r.Extensions(nil) }

// Preamble reads the presence bits of n OPTIONAL root components.
func (r *Reader) Preamble(n int) []bool {
	p := make([]bool, n)
	for i := range p {
		p[i] = r.Bit()
	}
	return p
}
