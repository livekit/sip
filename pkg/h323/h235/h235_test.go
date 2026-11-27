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

package h235

import (
	"crypto/md5"
	"encoding/hex"
	"net/netip"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/livekit/sip/pkg/h323/h225"
	"github.com/livekit/sip/pkg/h323/per"
)

// The clear token hashed by H235AuthSimpleMD5, PER-encoded by hand (X.691):
//
//	0 (no extensions), presence 1 1 0 0 0 0 1 0 (timeStamp, password, generalID), then
//	tokenOID {0 0}: 01 00, timeStamp 1: 00 00, password "p\0": 02 0070 0000,
//	generalID "a\0": 02 0061 0000.
func TestMD5ClearTokenEncoding(t *testing.T) {
	ct := h225.ClearToken{TokenOID: per.OID{0, 0}, TimeStamp: 1, Password: "p\x00", GeneralID: "a\x00"}
	require.Equal(t, "61000100000002007000000200610000", hex.EncodeToString(ct.Encode()))
	want := md5.Sum(ct.Encode())
	require.Equal(t, want[:], MD5Hash("a", "p", 1))
}

func encodeRRQ(t *testing.T, tok h225.CryptoH323Token) []byte {
	t.Helper()
	enc, err := h225.Encode(&h225.RegistrationRequest{
		RequestSeqNum:     9,
		CallSignalAddress: []h225.TransportAddress{h225.NewTransportAddress(netip.MustParseAddrPort("10.0.0.5:1720"))},
		RASAddress:        []h225.TransportAddress{h225.NewTransportAddress(netip.MustParseAddrPort("10.0.0.5:1719"))},
		TerminalType:      h225.EndpointType{Terminal: true},
		TerminalAlias:     []h225.AliasAddress{h225.H323ID("Room A"), h225.DialedDigits("1001")},
		CryptoTokens:      []h225.CryptoH323Token{tok},
	})
	require.NoError(t, err)
	return enc
}

func findIn(t *testing.T, raw []byte) *Credential {
	t.Helper()
	m, err := h225.Decode(raw)
	require.NoError(t, err)
	c, err := Find(m.(*h225.RegistrationRequest).CryptoTokens, raw)
	require.NoError(t, err)
	return c
}

func TestMD5Token(t *testing.T) {
	raw := encodeRRQ(t, NewMD5Token(h225.H323ID("Room A"), "secret", 1764300000))
	c := findIn(t, raw)
	require.Equal(t, MechanismMD5, c.Mechanism)
	require.Equal(t, "Room A", c.Username)
	require.EqualValues(t, 1764300000, c.TimeStamp)
	require.NoError(t, c.Verify("secret"))
	require.ErrorIs(t, c.Verify("wrong"), ErrBadPassword)
}

func TestAnnexDToken(t *testing.T) {
	raw := encodeRRQ(t, AnnexDToken(2, "Room A", "crc.daakia.ai", 1764300000, 42))
	require.NoError(t, SignAnnexD(raw, "secret"))
	c := findIn(t, raw)
	require.Equal(t, MechanismAnnex, c.Mechanism)
	require.Equal(t, "Room A", c.Username)
	require.Equal(t, "crc.daakia.ai", c.GeneralID)
	require.EqualValues(t, 2, c.Version)
	require.NoError(t, c.Verify("secret"))
	require.ErrorIs(t, c.Verify("wrong"), ErrBadPassword)

	// Any change to the message breaks the hash.
	tampered := append([]byte(nil), raw...)
	tampered[len(tampered)-1] ^= 1
	c = findIn(t, tampered)
	require.Error(t, c.Verify("secret"))
}

func TestAnnexDVersion1(t *testing.T) {
	raw := encodeRRQ(t, AnnexDToken(1, "Room A", "gk", 1764300000, 7))
	require.NoError(t, SignAnnexD(raw, "pw"))
	c := findIn(t, raw)
	require.EqualValues(t, 1, c.Version)
	require.NoError(t, c.Verify("pw"))
}

func TestNoToken(t *testing.T) {
	_, err := Find(nil, nil)
	require.ErrorIs(t, err, ErrNoToken)
}
