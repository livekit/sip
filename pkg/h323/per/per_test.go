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

package per

import (
	"bytes"
	"encoding/hex"
	"testing"

	"github.com/stretchr/testify/require"
)

const digits = "0123456789#*,"

func TestVectors(t *testing.T) {
	cases := []struct {
		name string
		fn   func(w *Writer)
		hex  string
	}{
		{"constrained 3 bits", func(w *Writer) { w.Constrained(5, 0, 7) }, "a0"},
		{"seqnum", func(w *Writer) { w.Constrained(1, 1, 65535) }, "0000"},
		{"seqnum after bit", func(w *Writer) { w.Bit(true); w.Constrained(0x1235, 1, 65535) }, "801234"},
		{"range 256", func(w *Writer) { w.Bit(true); w.Constrained(7, 0, 255) }, "8007"},
		{"timestamp", func(w *Writer) { w.Constrained(0x5f000000, 1, 4294967295) }, "c05effffff"},
		{"timestamp small", func(w *Writer) { w.Constrained(301, 1, 4294967295) }, "40012c"},
		{"bandwidth zero", func(w *Writer) { w.Constrained(0, 0, 4294967295) }, "0000"},
		{"oid h225v4", func(w *Writer) { w.OID(ParseOID("0.0.8.2250.0.4")) }, "06000891 4a0004"},
		{"oid 0.0", func(w *Writer) { w.OID(OID{0, 0}) }, "0100"},
		{"dialed digits", func(w *Writer) { w.IA5String("1001", 1, 128, digits) }, "06433 4"},
		{"bmp 1..128", func(w *Writer) { w.BMPString("ab", 1, 128) }, "0200610062"},
		{"bmp 1..256", func(w *Writer) { w.BMPString("a", 1, 256) }, "000061"},
		{"octets 1..256", func(w *Writer) { w.OctetString([]byte{1, 2}, 1, 256) }, "010102"},
		{"octets fixed 4", func(w *Writer) { w.Bit(true); w.OctetString([]byte{10, 0, 0, 1}, 4, 4) }, "800a000001"},
		{"octets fixed 2", func(w *Writer) { w.Bit(true); w.OctetString([]byte{0xff, 0x00}, 2, 2) }, "ff8000"},
		{"integer", func(w *Writer) { w.Integer(128) }, "020080"},
		{"integer neg", func(w *Writer) { w.Integer(-1) }, "01ff"},
		{"small number", func(w *Writer) { w.SmallNumber(5) }, "0a"},
		{"bitstring 96", func(w *Writer) {
			w.BitString(bytes.Repeat([]byte{0xab}, 12), 96, 0, Unbounded)
		}, "60" + "abababababababababababab"},
		{"open type empty", func(w *Writer) { w.OpenType(Encode(func(*Writer) {})) }, "0100"},
		{"extensions", func(w *Writer) {
			w.Bit(true)
			w.Extensions([][]byte{nil, {0x80}, nil})
		}, "8140" + "0180"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := Encode(c.fn)
			want, err := hex.DecodeString(stripSpaces(c.hex))
			require.NoError(t, err)
			require.Equal(t, hex.EncodeToString(want), hex.EncodeToString(got))
		})
	}
}

func stripSpaces(s string) string {
	return string(bytes.ReplaceAll([]byte(s), []byte(" "), nil))
}

func TestRoundTrip(t *testing.T) {
	enc := Encode(func(w *Writer) {
		w.Bit(true)
		w.Constrained(42, 1, 65535)
		w.OID(ParseOID("1.2.840.113549.2.5"))
		w.Constrained(1700000000, 1, 4294967295)
		w.IA5String("#12*,9", 1, 128, digits)
		w.BMPString("Room Ä", 1, 256)
		w.IA5String("user@example.com", 1, 512, "")
		w.OctetString([]byte("poly"), 1, 256)
		w.Integer(-123456)
		w.Choice(2, 7, true)
		w.ChoiceExt(3, Encode(func(w *Writer) { w.Boolean(true) }))
		w.Bit(true)
		w.Extensions([][]byte{Encode(func(w *Writer) { w.Constrained(300, 1, 4294967295) }), nil, {0x00}})
	})
	r := NewReader(enc)
	require.True(t, r.Bit())
	require.EqualValues(t, 42, r.Constrained(1, 65535))
	require.Equal(t, "1.2.840.113549.2.5", r.OID().String())
	require.EqualValues(t, 1700000000, r.Constrained(1, 4294967295))
	require.Equal(t, "#12*,9", r.IA5String(1, 128, digits))
	require.Equal(t, "Room Ä", r.BMPString(1, 256))
	require.Equal(t, "user@example.com", r.IA5String(1, 512, ""))
	require.Equal(t, []byte("poly"), r.OctetString(1, 256))
	require.EqualValues(t, -123456, r.Integer())
	idx, ext := r.Choice(7, true)
	require.Equal(t, 2, idx)
	require.False(t, ext)
	idx, ext = r.Choice(7, true)
	require.Equal(t, 10, idx)
	require.True(t, ext)
	r.Sub(r.OpenType(), func(s *Reader) { require.True(t, s.Boolean()) })
	require.True(t, r.Bit())
	var seen []int
	r.Extensions(func(i int, s *Reader) {
		seen = append(seen, i)
		if i == 0 {
			require.EqualValues(t, 300, s.Constrained(1, 4294967295))
		}
	})
	require.NoError(t, r.Err())
	require.Equal(t, []int{0, 2}, seen)
}

func TestTruncated(t *testing.T) {
	r := NewReader([]byte{0x05, 0x01})
	_ = r.OctetString(0, Unbounded)
	require.ErrorIs(t, r.Err(), ErrTruncated)
	// Sticky: later reads return zero values.
	require.EqualValues(t, 1, r.Constrained(1, 65535))
}
