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

// H.235 security types carried by RAS messages (H235-SECURITY-MESSAGES, h235.asn).

// ClearToken is H.235's general-purpose token.
type ClearToken struct {
	TokenOID  per.OID
	TimeStamp uint32 // seconds since 1970; 0 when absent
	Password  string // absent when empty
	Challenge []byte
	Random    *int64
	GeneralID string
	SendersID string // extension addition
}

func decodeBitStringUnbounded(r *per.Reader) { r.BitString(0, per.Unbounded) }

func decodeClearToken(r *per.Reader) ClearToken {
	ext := r.Bit()
	opt := r.Preamble(8)
	t := ClearToken{TokenOID: r.OID()}
	if opt[0] {
		t.TimeStamp = uint32(r.Constrained(1, ub32))
	}
	if opt[1] {
		t.Password = r.BMPString(1, 128)
	}
	if opt[2] { // dhkey DHset
		dext := r.Bit()
		r.BitString(0, 2048)
		r.BitString(0, 2048)
		r.BitString(0, 2048)
		if dext {
			r.SkipExtensions()
		}
	}
	if opt[3] {
		t.Challenge = r.OctetString(8, 128)
	}
	if opt[4] {
		v := r.Integer()
		t.Random = &v
	}
	if opt[5] { // certificate TypedCertificate
		cext := r.Bit()
		r.OID()
		r.OctetString(0, per.Unbounded)
		if cext {
			r.SkipExtensions()
		}
	}
	if opt[6] {
		t.GeneralID = r.BMPString(1, 128)
	}
	if opt[7] { // nonStandard: H.235's NonStandardParameter
		r.OID()
		r.OctetString(0, per.Unbounded)
	}
	if ext {
		r.Extensions(func(i int, s *per.Reader) {
			if i == 1 {
				t.SendersID = s.BMPString(1, 128)
			}
		})
	}
	return t
}

// Encode returns the token's PER encoding. Only the fields modelled here are encoded.
func (t ClearToken) Encode() []byte { return per.Encode(t.encode) }

func (t ClearToken) encode(w *per.Writer) {
	w.Bit(t.SendersID != "")
	w.Bit(t.TimeStamp != 0)
	w.Bit(t.Password != "")
	w.Bit(false) // dhkey
	w.Bit(len(t.Challenge) > 0)
	w.Bit(t.Random != nil)
	w.Bit(false) // certificate
	w.Bit(t.GeneralID != "")
	w.Bit(false) // nonStandard
	w.OID(t.TokenOID)
	if t.TimeStamp != 0 {
		w.Constrained(int64(t.TimeStamp), 1, ub32)
	}
	if t.Password != "" {
		w.BMPString(t.Password, 1, 128)
	}
	if len(t.Challenge) > 0 {
		w.OctetString(t.Challenge, 8, 128)
	}
	if t.Random != nil {
		w.Integer(*t.Random)
	}
	if t.GeneralID != "" {
		w.BMPString(t.GeneralID, 1, 128)
	}
	if t.SendersID != "" {
		w.Extensions([][]byte{nil, per.Encode(func(w *per.Writer) { w.BMPString(t.SendersID, 1, 128) })})
	}
}

func decodeClearTokens(r *per.Reader) []ClearToken {
	n := r.Length()
	out := make([]ClearToken, 0, min(n, 8))
	for i := 0; i < n && r.Err() == nil; i++ {
		out = append(out, decodeClearToken(r))
	}
	return out
}

// Params are the runtime parameters of a cryptographic token. They are decoded only to be
// skipped; we always send them empty.
func skipParams(r *per.Reader) {
	ext := r.Bit()
	opt := r.Preamble(2)
	if opt[0] {
		r.Integer()
	}
	if opt[1] {
		r.OctetString(8, 8)
	}
	if ext {
		r.SkipExtensions()
	}
}

func encodeEmptyParams(w *per.Writer) {
	w.Bit(false)
	w.Bit(false)
	w.Bit(false)
}

// Hashed is H.235's HASHED { ... }: an algorithm and the hash it produced.
type Hashed struct {
	AlgorithmOID per.OID
	Hash         []byte
	HashBits     int
}

func decodeHashed(r *per.Reader) Hashed {
	h := Hashed{AlgorithmOID: r.OID()}
	skipParams(r)
	h.Hash, h.HashBits = r.BitString(0, per.Unbounded)
	return h
}

func (h Hashed) encode(w *per.Writer) {
	w.OID(h.AlgorithmOID)
	encodeEmptyParams(w)
	w.BitString(h.Hash, h.HashBits, 0, per.Unbounded)
}

func skipEncrypted(r *per.Reader) {
	r.OID()
	skipParams(r)
	r.OctetString(0, per.Unbounded)
}

func skipSigned(r *per.Reader) {
	r.OpenType()
	r.OID()
	skipParams(r)
	decodeBitStringUnbounded(r)
}

// CryptoToken alternatives.
const (
	CryptoEncryptedToken = 0
	CryptoSignedToken    = 1
	CryptoHashedToken    = 2
	CryptoPwdEncr        = 3
)

// CryptoToken is H.235's CryptoToken. Only cryptoHashedToken (H.235.1 Annex D procedure I) is
// modelled.
type CryptoToken struct {
	Kind       int
	TokenOID   per.OID
	HashedVals ClearToken
	Token      Hashed
}

func decodeCryptoToken(r *per.Reader) CryptoToken {
	idx, ext := r.Choice(4, true)
	t := CryptoToken{Kind: idx}
	if ext {
		r.OpenType()
		return t
	}
	switch idx {
	case CryptoEncryptedToken:
		r.OID()
		skipEncrypted(r)
	case CryptoSignedToken:
		r.OID()
		skipSigned(r)
	case CryptoHashedToken:
		t.TokenOID = r.OID()
		t.HashedVals = decodeClearToken(r)
		t.Token = decodeHashed(r)
	case CryptoPwdEncr:
		skipEncrypted(r)
	}
	return t
}

func (t CryptoToken) encode(w *per.Writer) {
	w.Choice(CryptoHashedToken, 4, true)
	w.OID(t.TokenOID)
	t.HashedVals.encode(w)
	t.Token.encode(w)
}

// CryptoH323Token alternatives.
const (
	CryptoEPPwdHash   = 0
	CryptoGKPwdHash   = 1
	CryptoEPPwdEncr   = 2
	CryptoGKPwdEncr   = 3
	CryptoEPCert      = 4
	CryptoGKCert      = 5
	CryptoFastStart   = 6
	CryptoNestedToken = 7
)

// CryptoH323Token is a security token of an H.225 message. Modelled: cryptoEPPwdHash (the
// "simple MD5" password hash) and nestedcryptoToken (H.235.1).
type CryptoH323Token struct {
	Kind int
	// cryptoEPPwdHash
	Alias     AliasAddress
	TimeStamp uint32
	Token     Hashed
	// cryptoGKPwdHash
	GatekeeperID string
	// nestedcryptoToken
	Nested CryptoToken
}

func decodeCryptoH323Token(r *per.Reader) CryptoH323Token {
	idx, ext := r.Choice(8, true)
	t := CryptoH323Token{Kind: idx}
	if ext {
		r.OpenType()
		return t
	}
	switch idx {
	case CryptoEPPwdHash:
		t.Alias = decodeAlias(r)
		t.TimeStamp = uint32(r.Constrained(1, ub32))
		t.Token = decodeHashed(r)
	case CryptoGKPwdHash:
		t.GatekeeperID = r.BMPString(1, 128)
		t.TimeStamp = uint32(r.Constrained(1, ub32))
		t.Token = decodeHashed(r)
	case CryptoEPPwdEncr, CryptoGKPwdEncr:
		skipEncrypted(r)
	case CryptoEPCert, CryptoGKCert, CryptoFastStart:
		skipSigned(r)
	case CryptoNestedToken:
		t.Nested = decodeCryptoToken(r)
	}
	return t
}

func (t CryptoH323Token) encode(w *per.Writer) {
	switch t.Kind {
	case CryptoEPPwdHash:
		w.Choice(CryptoEPPwdHash, 8, true)
		t.Alias.encode(w)
		w.Constrained(int64(t.TimeStamp), 1, ub32)
		t.Token.encode(w)
	case CryptoNestedToken:
		w.Choice(CryptoNestedToken, 8, true)
		t.Nested.encode(w)
	default:
		panic("h225: cannot encode crypto token kind")
	}
}

func decodeCryptoTokens(r *per.Reader) []CryptoH323Token {
	n := r.Length()
	out := make([]CryptoH323Token, 0, min(n, 8))
	for i := 0; i < n && r.Err() == nil; i++ {
		out = append(out, decodeCryptoH323Token(r))
	}
	return out
}

func encodeCryptoTokens(ts []CryptoH323Token) []byte {
	if len(ts) == 0 {
		return nil
	}
	return per.Encode(func(w *per.Writer) {
		w.Length(len(ts))
		for _, t := range ts {
			t.encode(w)
		}
	})
}

func encodeClearTokens(ts []ClearToken) []byte {
	if len(ts) == 0 {
		return nil
	}
	return per.Encode(func(w *per.Writer) {
		w.Length(len(ts))
		for _, t := range ts {
			t.encode(w)
		}
	})
}

// AuthenticationMechanism alternatives (root).
const (
	AuthDHExch    = 0
	AuthPwdSymEnc = 1
	AuthPwdHash   = 2
	AuthCertSign  = 3
	AuthIPSec     = 4
	AuthTLS       = 5
	AuthNonStd    = 6
)

func decodeAuthMechanism(r *per.Reader) int {
	idx, ext := r.Choice(7, true)
	switch {
	case ext:
		r.OpenType()
	case idx == AuthNonStd:
		r.OID()
		r.OctetString(0, per.Unbounded)
	}
	return idx
}
