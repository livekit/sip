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
	"encoding/hex"
	"net/netip"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/livekit/sip/pkg/h323/per"
)

func ta(s string) TransportAddress { return NewTransportAddress(netip.MustParseAddrPort(s)) }

func roundTrip[T Message](t *testing.T, m T) T {
	t.Helper()
	enc, err := Encode(m)
	require.NoError(t, err)
	dec, err := Decode(enc)
	require.NoError(t, err, "%s: %s", m.Tag(), hex.EncodeToString(enc))
	out, ok := dec.(T)
	require.True(t, ok, "decoded %T", dec)
	return out
}

func TestGRQRoundTrip(t *testing.T) {
	in := &GatekeeperRequest{
		RequestSeqNum:  7,
		ProtocolID:     ProtocolID,
		RASAddress:     ta("192.168.1.9:1719"),
		EndpointType:   EndpointType{Terminal: true, Vendor: &VendorIdentifier{ProductID: []byte("Studio X30"), VersionID: []byte("4.1")}},
		GatekeeperID:   "crc.daakia.ai",
		EndpointAlias:  []AliasAddress{DialedDigits("1001"), H323ID("Room A"), {Kind: AliasEmail, Value: "room@x.org"}},
		AuthCapability: []int{AuthPwdHash, AuthPwdHash},
		AlgorithmOIDs:  []per.OID{per.ParseOID("1.2.840.113549.2.5"), per.ParseOID("0.0.8.235.0.2.6")},
	}
	out := roundTrip(t, in)
	require.Equal(t, in.RequestSeqNum, out.RequestSeqNum)
	require.Equal(t, in.RASAddress, out.RASAddress)
	require.Equal(t, in.GatekeeperID, out.GatekeeperID)
	require.Len(t, out.EndpointAlias, 3)
	for i := range in.EndpointAlias {
		require.True(t, in.EndpointAlias[i].Equal(out.EndpointAlias[i]), "%v != %v", in.EndpointAlias[i], out.EndpointAlias[i])
	}
	require.True(t, out.EndpointType.Terminal)
	require.Equal(t, "Studio X30 4.1", out.EndpointType.Vendor.String())
	require.Equal(t, in.AuthCapability, out.AuthCapability)
	require.Equal(t, "0.0.8.235.0.2.6", out.AlgorithmOIDs[1].String())
}

func TestRRQRoundTrip(t *testing.T) {
	ts := uint32(1764300000)
	rnd := int64(12345)
	in := &RegistrationRequest{
		RequestSeqNum:     65535,
		ProtocolID:        ProtocolID,
		DiscoveryComplete: true,
		CallSignalAddress: []TransportAddress{ta("10.0.0.5:1720")},
		RASAddress:        []TransportAddress{ta("10.0.0.5:1719"), ta("[2001:db8::5]:1719")},
		TerminalType:      EndpointType{Terminal: true, MC: false},
		TerminalAlias:     []AliasAddress{DialedDigits("1001"), H323ID("Room A")},
		GatekeeperID:      "gk",
		EndpointVendor:    VendorIdentifier{Vendor: H221NonStandard{CountryCode: 181, Manufacturer: 9009}, ProductID: []byte("P"), VersionID: []byte("1")},
		TimeToLive:        600,
		Tokens:            []ClearToken{{TokenOID: per.ParseOID("0.0.8.235.0.2.5"), TimeStamp: ts, Random: &rnd, GeneralID: "gk", SendersID: "Room A"}},
		CryptoTokens: []CryptoH323Token{
			{Kind: CryptoEPPwdHash, Alias: H323ID("Room A"), TimeStamp: ts, Token: Hashed{AlgorithmOID: per.ParseOID("1.2.840.113549.2.5"), Hash: make([]byte, 16), HashBits: 128}},
			{Kind: CryptoNestedToken, Nested: CryptoToken{
				Kind: CryptoHashedToken, TokenOID: per.ParseOID("0.0.8.235.0.2.1"),
				HashedVals: ClearToken{TokenOID: per.ParseOID("0.0.8.235.0.2.5"), TimeStamp: ts, SendersID: "Room A"},
				Token:      Hashed{AlgorithmOID: per.ParseOID("0.0.8.235.0.2.6"), Hash: []byte("tWelVe~byteS"), HashBits: 96},
			}},
		},
		KeepAlive:  false,
		EndpointID: "abcd",
	}
	out := roundTrip(t, in)
	require.Equal(t, in.RequestSeqNum, out.RequestSeqNum)
	require.True(t, out.DiscoveryComplete)
	require.Equal(t, in.CallSignalAddress, out.CallSignalAddress)
	require.Equal(t, in.RASAddress, out.RASAddress)
	require.Equal(t, in.GatekeeperID, out.GatekeeperID)
	require.Equal(t, in.TimeToLive, out.TimeToLive)
	require.Equal(t, "abcd", out.EndpointID)
	require.Equal(t, "P 1", out.EndpointVendor.String())
	require.Equal(t, uint16(9009), out.EndpointVendor.Vendor.Manufacturer)
	require.Len(t, out.Tokens, 1)
	require.Equal(t, "Room A", out.Tokens[0].SendersID)
	require.Equal(t, rnd, *out.Tokens[0].Random)
	require.Len(t, out.CryptoTokens, 2)
	require.Equal(t, "Room A", out.CryptoTokens[0].Alias.Value)
	require.Equal(t, ts, out.CryptoTokens[0].TimeStamp)
	n := out.CryptoTokens[1].Nested
	require.Equal(t, CryptoHashedToken, n.Kind)
	require.Equal(t, "Room A", n.HashedVals.SendersID)
	require.Equal(t, []byte("tWelVe~byteS"), n.Token.Hash)
	require.Equal(t, 96, n.Token.HashBits)
}

func TestKeepAliveRoundTrip(t *testing.T) {
	in := &RegistrationRequest{
		RequestSeqNum:  2,
		KeepAlive:      true,
		EndpointID:     "0123456789abcdef",
		TerminalType:   EndpointType{Terminal: true},
		EndpointVendor: VendorIdentifier{},
	}
	out := roundTrip(t, in)
	require.True(t, out.KeepAlive)
	require.Equal(t, in.EndpointID, out.EndpointID)
	require.Empty(t, out.CallSignalAddress)
}

func TestResponsesRoundTrip(t *testing.T) {
	gcf := roundTrip(t, &GatekeeperConfirm{RequestSeqNum: 3, GatekeeperID: "gk", RASAddress: ta("203.0.113.1:1719"), AuthMode: AuthPwdHash, AlgorithmOID: per.ParseOID("1.2.840.113549.2.5")})
	require.Equal(t, "gk", gcf.GatekeeperID)
	require.Equal(t, AuthPwdHash, gcf.AuthMode)
	require.Equal(t, "1.2.840.113549.2.5", gcf.AlgorithmOID.String())

	gcf = roundTrip(t, &GatekeeperConfirm{RequestSeqNum: 3, RASAddress: ta("203.0.113.1:1719"), AuthMode: -1})
	require.Equal(t, -1, gcf.AuthMode)

	grj := roundTrip(t, &GatekeeperReject{RequestSeqNum: 4, Reason: GRJSecurityDenial})
	require.Equal(t, GRJSecurityDenial, grj.Reason)

	rcf := roundTrip(t, &RegistrationConfirm{RequestSeqNum: 5, CallSignalAddress: []TransportAddress{ta("10.0.0.5:1720")}, TerminalAlias: []AliasAddress{DialedDigits("1001")}, GatekeeperID: "gk", EndpointID: "ep1", TimeToLive: 120})
	require.Equal(t, "ep1", rcf.EndpointID)
	require.EqualValues(t, 120, rcf.TimeToLive)
	require.Equal(t, "1001", rcf.TerminalAlias[0].Value)

	for _, reason := range []int{RRJDiscoveryRequired, RRJInvalidCallSignalAddress, RRJSecurityDenial, RRJFullRegistrationRequired, RRJInvalidAlias} {
		rrj := roundTrip(t, &RegistrationReject{RequestSeqNum: 6, Reason: reason, GatekeeperID: "gk"})
		require.Equal(t, reason, rrj.Reason)
		require.Equal(t, "gk", rrj.GatekeeperID)
	}
	rrj := roundTrip(t, &RegistrationReject{RequestSeqNum: 6, Reason: RRJDuplicateAlias, DuplicateAliases: []AliasAddress{DialedDigits("1001")}})
	require.Equal(t, "1001", rrj.DuplicateAliases[0].Value)

	urq := roundTrip(t, &UnregistrationRequest{RequestSeqNum: 7, CallSignalAddress: []TransportAddress{ta("10.0.0.5:1720")}, EndpointAlias: []AliasAddress{DialedDigits("1001")}, EndpointID: "ep1", GatekeeperID: "gk", Reason: URQMaintenance})
	require.Equal(t, "ep1", urq.EndpointID)
	require.Equal(t, "gk", urq.GatekeeperID)
	require.Equal(t, URQMaintenance, urq.Reason)

	ucf := roundTrip(t, &UnregistrationConfirm{RequestSeqNum: 8})
	require.EqualValues(t, 8, ucf.RequestSeqNum)
	urj := roundTrip(t, &UnregistrationReject{RequestSeqNum: 9, Reason: URJNotCurrentlyRegistered})
	require.Equal(t, URJNotCurrentlyRegistered, urj.Reason)
}

func TestOtherSeqNum(t *testing.T) {
	for _, m := range []Message{
		&LocationReject{RequestSeqNum: 12, Reason: LRJRequestDenied},
		&BandwidthReject{RequestSeqNum: 13, Reason: BRJUndefinedReason, AllowedBandwidth: 640},
		&UnknownMessageResponse{RequestSeqNum: 15, MessageNotUnderstood: []byte{1, 2, 3}},
	} {
		enc, err := Encode(m)
		require.NoError(t, err)
		dec, err := Decode(enc)
		require.NoError(t, err, m.Tag().String())
		o, ok := dec.(*Other)
		require.True(t, ok, m.Tag().String())
		require.Equal(t, m.Tag(), o.Tag())
		require.True(t, o.HasSeqNum)
		require.Equal(t, m.SeqNum(), o.SeqNum())
	}
}

func TestAdmissionRoundTrip(t *testing.T) {
	conf := GUID{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}
	callID := GUID{16, 15, 14}
	arq := roundTrip(t, &AdmissionRequest{
		RequestSeqNum:      321,
		CallModel:          -1,
		EndpointID:         "ep1",
		DestinationInfo:    []AliasAddress{H323ID("my-test-room")},
		SrcInfo:            []AliasAddress{DialedDigits("52798953"), H323ID("Studio")},
		SrcCallSignalAddr:  ta("192.168.1.9:1720"),
		BandWidth:          7680,
		CallReferenceValue: 77,
		ConferenceID:       conf,
		CallIdentifier:     callID,
	})
	require.EqualValues(t, 321, arq.RequestSeqNum)
	require.Equal(t, -1, arq.CallModel)
	require.Equal(t, "ep1", arq.EndpointID)
	require.Equal(t, "my-test-room", arq.DestinationInfo[0].Value)
	require.Equal(t, "52798953", arq.SrcInfo[0].Value)
	require.Equal(t, "192.168.1.9:1720", arq.SrcCallSignalAddr.String())
	require.EqualValues(t, 7680, arq.BandWidth)
	require.EqualValues(t, 77, arq.CallReferenceValue)
	require.Equal(t, conf, arq.ConferenceID)
	require.Equal(t, callID, arq.CallIdentifier)
	require.False(t, arq.AnswerCall)

	acf := roundTrip(t, &AdmissionConfirm{RequestSeqNum: 321, BandWidth: 7680, CallModel: CallModelDirect, DestCallSignalAddr: ta("203.0.113.1:1720")})
	require.EqualValues(t, 7680, acf.BandWidth)
	require.Equal(t, CallModelDirect, acf.CallModel)
	require.Equal(t, "203.0.113.1:1720", acf.DestCallSignalAddr.String())

	arj := roundTrip(t, &AdmissionReject{RequestSeqNum: 11, Reason: ARJCallerNotRegistered})
	require.Equal(t, ARJCallerNotRegistered, arj.Reason)

	drq := roundTrip(t, &DisengageRequest{RequestSeqNum: 9, EndpointID: "ep1", ConferenceID: conf, CallReferenceValue: 77, Reason: DRQNormalDrop, CallIdentifier: callID})
	require.Equal(t, "ep1", drq.EndpointID)
	require.Equal(t, DRQNormalDrop, drq.Reason)
	require.Equal(t, callID, drq.CallIdentifier)

	dcf := roundTrip(t, &DisengageConfirm{RequestSeqNum: 9})
	require.EqualValues(t, 9, dcf.RequestSeqNum)

	brq := roundTrip(t, &BandwidthRequest{RequestSeqNum: 10, EndpointID: "ep1", ConferenceID: conf, CallReferenceValue: 77, BandWidth: 10240})
	require.EqualValues(t, 10240, brq.BandWidth)
	require.Equal(t, "ep1", brq.EndpointID)
	bcf := roundTrip(t, &BandwidthConfirm{RequestSeqNum: 10, BandWidth: 10240})
	require.EqualValues(t, 10240, bcf.BandWidth)
}

func TestDecodeGarbage(t *testing.T) {
	for _, b := range [][]byte{nil, {0xff}, {0x0e, 0x00}, {0x06, 0x00, 0x00, 0x00, 0xff, 0xff, 0xff}} {
		_, err := Decode(b)
		require.Error(t, err)
	}
	// Truncations of a valid RRQ never panic.
	enc, err := Encode(&RegistrationRequest{RequestSeqNum: 1, CallSignalAddress: []TransportAddress{ta("10.0.0.5:1720")}, TerminalAlias: []AliasAddress{H323ID("x")}})
	require.NoError(t, err)
	for i := range enc {
		_, _ = Decode(enc[:i])
	}
}
