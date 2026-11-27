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

// Package h235 checks and creates the H.235 password tokens H.323 endpoints use to
// authenticate RAS messages:
//
//   - "MD5" (cryptoEPPwdHash): an MD5 hash over a clear token holding the alias, the password
//     and a timestamp (h323plus H235AuthSimpleMD5, h235auth.cxx).
//   - H.235.1 (Annex D, baseline security profile, procedure I): an HMAC-SHA1-96 over the
//     whole message, keyed with SHA1(password) (h323plus H2351_Authenticator, h235auth1.cxx).
//     Endpoints call it "H.235 Annex D" or simply "H.235 password".
package h235

import (
	"bytes"
	"crypto/hmac"
	"crypto/md5"
	"crypto/sha1"
	"crypto/subtle"
	"errors"
	"strings"

	"github.com/livekit/sip/pkg/h323/h225"
	"github.com/livekit/sip/pkg/h323/per"
)

// OIDs.
var (
	// OIDMD5 is the algorithm of cryptoEPPwdHash tokens.
	OIDMD5 = per.ParseOID("1.2.840.113549.2.5")
	// H.235.1 baseline profile, version 2 (version 1 is accepted too).
	OIDAnnexDA = per.ParseOID("0.0.8.235.0.2.1") // cryptoHashedToken tokenOID
	OIDAnnexDT = per.ParseOID("0.0.8.235.0.2.5") // hashedVals tokenOID
	OIDAnnexDU = per.ParseOID("0.0.8.235.0.2.6") // HMAC-SHA1-96 algorithm
)

const (
	// oidVersionOffset is the arc holding the profile version (0.0.8.235.0.<v>.x).
	oidVersionOffset = 5
	hashSize         = 12 // HMAC-SHA1-96
)

// searchPattern stands in for the hash while a message is encoded, so it can be found and
// replaced (same pattern as h323plus).
var searchPattern = []byte("tWelVe~byteS")

// Mechanism is the kind of token an endpoint used.
type Mechanism string

const (
	MechanismNone  Mechanism = ""
	MechanismMD5   Mechanism = "md5"
	MechanismAnnex Mechanism = "h235.1"
)

var (
	ErrNoToken     = errors.New("h235: no supported token")
	ErrBadPassword = errors.New("h235: wrong password")
	ErrMalformed   = errors.New("h235: malformed token")
)

// Credential is what an endpoint's token claims: who it is and when it was made.
type Credential struct {
	Mechanism Mechanism
	// Username is the identity whose password keys the token: the alias of an MD5 token, the
	// sendersID (or generalID) of an H.235.1 token.
	Username  string
	TimeStamp uint32
	// Version of the H.235.1 profile, to answer with the same one.
	Version uint32
	// GeneralID of an H.235.1 token: the identity the endpoint believes it talks to.
	GeneralID string

	md5     *h225.CryptoH323Token
	annex   *h225.CryptoToken
	message []byte
}

// trimID removes the trailing NUL some stacks include in BMPString identities.
func trimID(s string) string { return strings.TrimRight(s, "\x00") }

// AliasString is the alias as h323plus names it (H323GetAliasAddressString).
func AliasString(a h225.AliasAddress) string {
	switch a.Kind {
	case h225.AliasTransport:
		return a.Transport.String()
	}
	return a.Value
}

func sameOID(got, want per.OID) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if i == oidVersionOffset {
			continue
		}
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

// Find returns the first supported credential among a message's crypto tokens. raw is the
// message as received (needed by H.235.1). H.235.1 is preferred when both are present.
func Find(tokens []h225.CryptoH323Token, raw []byte) (*Credential, error) {
	var md *Credential
	for i := range tokens {
		t := &tokens[i]
		switch t.Kind {
		case h225.CryptoNestedToken:
			n := &t.Nested
			if n.Kind != h225.CryptoHashedToken || !sameOID(n.TokenOID, OIDAnnexDA) {
				continue
			}
			if !sameOID(n.HashedVals.TokenOID, OIDAnnexDT) || !sameOID(n.Token.AlgorithmOID, OIDAnnexDU) {
				return nil, ErrMalformed
			}
			if n.Token.HashBits != 8*hashSize {
				return nil, ErrMalformed
			}
			user := trimID(n.HashedVals.SendersID)
			if user == "" {
				user = trimID(n.HashedVals.GeneralID)
			}
			return &Credential{
				Mechanism: MechanismAnnex,
				Username:  user,
				TimeStamp: n.HashedVals.TimeStamp,
				Version:   n.TokenOID[oidVersionOffset],
				GeneralID: trimID(n.HashedVals.GeneralID),
				annex:     n,
				message:   raw,
			}, nil
		case h225.CryptoEPPwdHash:
			if md != nil || !t.Token.AlgorithmOID.Equal(OIDMD5) {
				continue
			}
			md = &Credential{
				Mechanism: MechanismMD5,
				Username:  AliasString(t.Alias),
				TimeStamp: t.TimeStamp,
				md5:       t,
			}
		}
	}
	if md != nil {
		return md, nil
	}
	return nil, ErrNoToken
}

// MD5Hash is the cryptoEPPwdHash token value: MD5 over the PER encoding of
// ClearToken{tokenOID 0.0, timeStamp, password, generalID = alias}, with the password and alias
// each followed by a NUL character, as h323plus encodes them.
func MD5Hash(alias, password string, ts uint32) []byte {
	ct := h225.ClearToken{
		TokenOID:  per.OID{0, 0},
		TimeStamp: ts,
		Password:  password + "\x00",
		GeneralID: alias + "\x00",
	}
	sum := md5.Sum(ct.Encode())
	return sum[:]
}

func annexKey(password string) []byte {
	k := sha1.Sum([]byte(password))
	return k[:]
}

func annexHMAC(password string, msg []byte) []byte {
	m := hmac.New(sha1.New, annexKey(password))
	m.Write(msg)
	return m.Sum(nil)[:hashSize]
}

// Verify checks a credential against the account's password.
func (c *Credential) Verify(password string) error {
	switch c.Mechanism {
	case MechanismMD5:
		want := MD5Hash(c.Username, password, c.TimeStamp)
		if c.md5.Token.HashBits != 8*len(want) || subtle.ConstantTimeCompare(c.md5.Token.Hash, want) != 1 {
			return ErrBadPassword
		}
		return nil
	case MechanismAnnex:
		got := c.annex.Token.Hash
		at := bytes.Index(c.message, got)
		if at < 0 {
			return ErrMalformed
		}
		msg := bytes.Clone(c.message)
		clear(msg[at : at+hashSize])
		if subtle.ConstantTimeCompare(annexHMAC(password, msg), got) != 1 {
			return ErrBadPassword
		}
		return nil
	}
	return ErrNoToken
}

// ReplayKey identifies a token, to refuse it when seen again.
func (c *Credential) ReplayKey() string {
	switch c.Mechanism {
	case MechanismMD5:
		return string(c.md5.Token.Hash)
	case MechanismAnnex:
		return string(c.annex.Token.Hash)
	}
	return ""
}

// ----------------------------------------------------------------------------------------------
// Creating tokens (gatekeeper responses, and the test client).

// NewMD5Token returns a cryptoEPPwdHash token.
func NewMD5Token(alias h225.AliasAddress, password string, ts uint32) h225.CryptoH323Token {
	return h225.CryptoH323Token{
		Kind:      h225.CryptoEPPwdHash,
		Alias:     alias,
		TimeStamp: ts,
		Token: h225.Hashed{
			AlgorithmOID: OIDMD5,
			Hash:         MD5Hash(AliasString(alias), password, ts),
			HashBits:     128,
		},
	}
}

// AnnexDToken returns an H.235.1 token with a placeholder hash, to be put in a message and then
// signed with SignAnnexD. sender is our identity, generalID the receiver's.
func AnnexDToken(version uint32, sender, generalID string, ts uint32, random int64) h225.CryptoH323Token {
	ver := func(oid per.OID) per.OID {
		o := append(per.OID(nil), oid...)
		if version > 0 {
			o[oidVersionOffset] = version
		}
		return o
	}
	return h225.CryptoH323Token{
		Kind: h225.CryptoNestedToken,
		Nested: h225.CryptoToken{
			Kind:     h225.CryptoHashedToken,
			TokenOID: ver(OIDAnnexDA),
			HashedVals: h225.ClearToken{
				TokenOID:  ver(OIDAnnexDT),
				TimeStamp: ts,
				Random:    &random,
				GeneralID: generalID,
				SendersID: sender,
			},
			Token: h225.Hashed{
				AlgorithmOID: ver(OIDAnnexDU),
				Hash:         bytes.Clone(searchPattern),
				HashBits:     8 * hashSize,
			},
		},
	}
}

// SignAnnexD replaces the placeholder hash of an encoded message carrying an AnnexDToken with
// the message's HMAC.
func SignAnnexD(msg []byte, password string) error {
	at := bytes.Index(msg, searchPattern)
	if at < 0 {
		return errors.New("h235: no placeholder in message")
	}
	clear(msg[at : at+hashSize])
	copy(msg[at:], annexHMAC(password, msg))
	return nil
}
