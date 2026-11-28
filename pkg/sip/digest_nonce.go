// Copyright 2026 LiveKit, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package sip

import (
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"time"

	"github.com/livekit/sip/pkg/sealer"
)

// digestNonceTTL bounds how long a digest challenge can be answered.
// It matches how long we wait for the authenticated retry before finalizing the call.
const digestNonceTTL = authChallengeTimeout

var errDigestNonceExpired = errors.New("digest nonce expired")

// digestNonceAAD binds a nonce to its purpose, so a sealer key shared with another use can't
// open it, and to the Call-ID, which RFC 3261 §8.1.1.4 keeps for the authenticated retry.
func digestNonceAAD(sipCallID string) []byte {
	return append([]byte("sip-digest-nonce\x00"), sipCallID...)
}

// issueDigestNonce returns a nonce for a digest challenge: the creation time sealed for the Call-ID.
// Any server sharing the sealer's keys can verify it, so the retry may reach another server.
func issueDigestNonce(s sealer.Sealer, sipCallID string, now time.Time) (string, error) {
	return sealWithTime(s, digestNonceAAD(sipCallID), now, nil)
}

// checkDigestNonce verifies that nonce was issued for the Call-ID within digestNonceTTL.
func checkDigestNonce(s sealer.Sealer, nonce, sipCallID string, now time.Time) error {
	created, err := openDigestNonce(s, nonce, sipCallID)
	if err != nil {
		return err
	}
	// Symmetric bound: the issuer may be another server whose clock runs ahead.
	if age := now.Sub(created); age > digestNonceTTL || age < -digestNonceTTL {
		return fmt.Errorf("%w: age %v", errDigestNonceExpired, age)
	}
	return nil
}

func openDigestNonce(s sealer.Sealer, nonce, sipCallID string) (time.Time, error) {
	created, rest, err := openSealedTime(s, nonce, digestNonceAAD(sipCallID))
	if err != nil {
		return time.Time{}, err
	}
	if len(rest) != 0 {
		return time.Time{}, fmt.Errorf("%w: timestamp length %d", sealer.ErrInvalid, 8+len(rest))
	}
	return created, nil
}

type digestTags struct {
	from RemoteTag
	to   LocalTag
}

func digestOpaqueAAD(sipCallID string) []byte {
	return append([]byte("sip-digest-opaque\x00"), sipCallID...)
}

// A UA returns the opaque unchanged (RFC 2617 section 3.2.1), so any server can verify the tags.
// The nonce keeps its old format for servers that predate the opaque.
func issueDigestOpaque(s sealer.Sealer, sipCallID string, tags digestTags, now time.Time) (string, error) {
	// The From tag's length prefix keeps a byte the caller put in it from ever reading as the To tag.
	rest := binary.AppendUvarint(nil, uint64(len(tags.from)))
	rest = append(rest, tags.from...)
	rest = append(rest, tags.to...)
	return sealWithTime(s, digestOpaqueAAD(sipCallID), now, rest)
}

// Returns the tags and creation time of an opaque; the caller bounds its age.
func openDigestOpaque(s sealer.Sealer, opaque, sipCallID string) (digestTags, time.Time, error) {
	created, rest, err := openSealedTime(s, opaque, digestOpaqueAAD(sipCallID))
	if err != nil {
		return digestTags{}, time.Time{}, err
	}
	n, size := binary.Uvarint(rest)
	if size <= 0 || n > uint64(len(rest)-size) {
		return digestTags{}, time.Time{}, fmt.Errorf("%w: bad From tag length", sealer.ErrInvalid)
	}
	rest = rest[size:]
	return digestTags{from: RemoteTag(rest[:n]), to: LocalTag(rest[n:])}, created, nil
}

func sealWithTime(s sealer.Sealer, aad []byte, now time.Time, rest []byte) (string, error) {
	plain := binary.BigEndian.AppendUint64(nil, uint64(now.UnixMicro()))
	b, err := s.Seal(nil, append(plain, rest...), aad)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func openSealedTime(s sealer.Sealer, value string, aad []byte) (time.Time, []byte, error) {
	b, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil {
		return time.Time{}, nil, fmt.Errorf("%w: %w", sealer.ErrInvalid, err)
	}
	plain, err := s.Open(nil, b, aad)
	if err != nil {
		return time.Time{}, nil, err
	}
	if len(plain) < 8 {
		return time.Time{}, nil, fmt.Errorf("%w: timestamp length %d", sealer.ErrInvalid, len(plain))
	}
	return time.UnixMicro(int64(binary.BigEndian.Uint64(plain))), plain[8:], nil
}
