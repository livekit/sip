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

package registrar

import (
	"crypto/hmac"
	"crypto/md5"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"hash"
	"strings"
	"sync"
	"time"

	"github.com/icholy/digest"
)

const (
	nonceRandLen = 8
	nonceMACLen  = 16
)

// digester issues and checks HTTP digest challenges (RFC 7616 / RFC 8760, qop=auth).
// Nonces are stateless: a timestamp and random bytes, authenticated with an HMAC key shared
// by every node (derived from the LiveKit API secret), so any node can check them.
type digester struct {
	realm string
	key   []byte
	ttl   time.Duration
	// algs are the algorithms challenged with, one challenge each, in order (RFC 8760).
	// Endpoints differ in which challenge they pick: offering only MD5 works with all of them.
	algs []string
	now  func() time.Time

	mu  sync.Mutex
	ncs map[string]ncEntry // last nonce count seen per nonce, against replays
}

type ncEntry struct {
	nc      int
	expires time.Time
}

// maxTrackedNonces bounds the replay table; expired entries are purged first.
const maxTrackedNonces = 50000

func newDigester(realm, secret string, ttl time.Duration, algs ...string) *digester {
	if len(algs) == 0 {
		algs = []string{"MD5"}
	}
	k := sha256.Sum256([]byte("livekit-sip-registrar-nonce:" + secret))
	return &digester{realm: realm, key: k[:], ttl: ttl, algs: algs, now: time.Now, ncs: make(map[string]ncEntry)}
}

func (d *digester) mac(b []byte) []byte {
	m := hmac.New(sha256.New, d.key)
	m.Write(b)
	return m.Sum(nil)[:nonceMACLen]
}

// nonce returns a fresh nonce.
func (d *digester) nonce() string {
	b := make([]byte, 8+nonceRandLen, 8+nonceRandLen+nonceMACLen)
	binary.BigEndian.PutUint64(b, uint64(d.now().UnixNano()))
	_, _ = rand.Read(b[8:])
	b = append(b, d.mac(b)...)
	return base64.RawURLEncoding.EncodeToString(b)
}

// checkNonce reports whether a nonce was issued by us (valid) and is still fresh.
func (d *digester) checkNonce(n string) (valid, fresh bool) {
	// Strict: the last character has unused bits, and accepting them non-zero would give one
	// nonce several spellings, each passing the replay check as a new nonce.
	b, err := base64.RawURLEncoding.Strict().DecodeString(n)
	if err != nil || len(b) != 8+nonceRandLen+nonceMACLen {
		return false, false
	}
	body, mac := b[:8+nonceRandLen], b[8+nonceRandLen:]
	if !hmac.Equal(mac, d.mac(body)) {
		return false, false
	}
	issued := time.Unix(0, int64(binary.BigEndian.Uint64(body)))
	age := d.now().Sub(issued)
	return true, age >= -time.Minute && age <= d.ttl
}

// challenges returns the WWW-Authenticate / Proxy-Authenticate values to send, one per algorithm.
func (d *digester) challenges(stale bool) []string {
	n := d.nonce()
	out := make([]string, 0, len(d.algs))
	for _, alg := range d.algs {
		c := digest.Challenge{Realm: d.realm, Nonce: n, Algorithm: alg, QOP: []string{"auth"}, Stale: stale}
		out = append(out, c.String())
	}
	return out
}

func hasher(alg string) (hash.Hash, error) {
	switch strings.ToUpper(alg) {
	case "", "MD5":
		return md5.New(), nil
	case "SHA-256":
		return sha256.New(), nil
	}
	return nil, fmt.Errorf("unsupported digest algorithm %q", alg)
}

// HA1 is H(username:realm:password) for a digest algorithm ("MD5" or "SHA-256").
func HA1(alg, username, realm, password string) (string, error) {
	h, err := hasher(alg)
	if err != nil {
		return "", err
	}
	h.Write([]byte(username + ":" + realm + ":" + password))
	return hex.EncodeToString(h.Sum(nil)), nil
}

// expectedResponse computes the digest response the client should have sent, from HA1.
func expectedResponse(cred *digest.Credentials, method, ha1 string) (string, error) {
	chal := &digest.Challenge{Realm: cred.Realm, Nonce: cred.Nonce, Algorithm: cred.Algorithm, Opaque: cred.Opaque}
	if cred.QOP != "" {
		chal.QOP = []string{cred.QOP}
	}
	exp, err := digest.Digest(chal, digest.Options{
		Method:   method,
		URI:      cred.URI,
		Username: cred.Username,
		A1:       ha1,
		Cnonce:   cred.Cnonce,
		Count:    cred.Nc,
	})
	if err != nil {
		return "", err
	}
	return exp.Response, nil
}

// responseMatches compares responses in constant time.
func responseMatches(got, want string) bool {
	return subtle.ConstantTimeCompare([]byte(strings.ToLower(got)), []byte(strings.ToLower(want))) == 1
}

// useNonceCount records a nonce count and reports whether it is new (greater than any seen for
// this nonce). Without qop there is no count, and a nonce may be reused until it expires.
func (d *digester) useNonceCount(n string, nc int) bool {
	if nc == 0 {
		return true
	}
	now := d.now()
	d.mu.Lock()
	defer d.mu.Unlock()
	if e, ok := d.ncs[n]; ok && now.Before(e.expires) && nc <= e.nc {
		return false
	}
	if len(d.ncs) >= maxTrackedNonces {
		for k, e := range d.ncs {
			if !now.Before(e.expires) {
				delete(d.ncs, k)
			}
		}
		if len(d.ncs) >= maxTrackedNonces {
			clear(d.ncs) // under a flood, forget rather than grow; nonces still expire
		}
	}
	d.ncs[n] = ncEntry{nc: nc, expires: now.Add(d.ttl + time.Minute)}
	return true
}
