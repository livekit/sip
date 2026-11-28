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
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/livekit/sip/pkg/h323/per"
)

func TestFeatureSetVectors(t *testing.T) {
	// GnuGk's RCF featureSet: supportedFeatures {18}.
	f := &FeatureSet{Supported: []GenericData{{ID: GenericIdentifier{Standard: FeatureH46018}}}}
	require.Equal(t, "1001000012", hex.EncodeToString(featureSetEnc(f)))

	// The Poly Studio X30's RRQ featureSet: supportedFeatures {9, 18}.
	b, _ := hex.DecodeString("1002000009000012")
	got := decodeFeatureSet(per.NewReader(b))
	require.Len(t, got.Supported, 2)
	require.Equal(t, FeatureH4609, got.Supported[0].ID.Standard)
	require.True(t, got.Has(FeatureH46018))
	require.False(t, got.Has(FeatureH46019))
	require.False(t, (*FeatureSet)(nil).Has(FeatureH46018))
}

func TestRRQRCFFeatureSet(t *testing.T) {
	fs := &FeatureSet{
		Desired:   []GenericData{{ID: GenericIdentifier{Standard: FeatureH46019}}},
		Supported: []GenericData{{ID: GenericIdentifier{Standard: FeatureH4609}}, {ID: GenericIdentifier{Standard: FeatureH46018}}},
	}
	rrq := roundTrip(t, &RegistrationRequest{
		RequestSeqNum:     3,
		CallSignalAddress: []TransportAddress{ta("10.0.0.5:1720")},
		RASAddress:        []TransportAddress{ta("10.0.0.5:1719")},
		TerminalType:      EndpointType{Terminal: true},
		TerminalAlias:     []AliasAddress{DialedDigits("1001")},
		TimeToLive:        300,
		FeatureSet:        fs,
	})
	require.True(t, rrq.FeatureSet.Has(FeatureH46018))
	require.True(t, rrq.FeatureSet.Has(FeatureH46019))
	require.Equal(t, uint32(300), rrq.TimeToLive)

	rcf := roundTrip(t, &RegistrationConfirm{
		RequestSeqNum:     3,
		CallSignalAddress: []TransportAddress{ta("10.0.0.5:1720")},
		GatekeeperID:      "gk",
		EndpointID:        "ep",
		TimeToLive:        20,
		FeatureSet:        &FeatureSet{Supported: []GenericData{{ID: GenericIdentifier{Standard: FeatureH46018}}}},
	})
	require.True(t, rcf.FeatureSet.Has(FeatureH46018))
	require.Equal(t, uint32(20), rcf.TimeToLive)

	plain := roundTrip(t, &RegistrationConfirm{RequestSeqNum: 4, EndpointID: "ep"})
	require.Nil(t, plain.FeatureSet)
}

func TestServiceControl(t *testing.T) {
	callID := GUID{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}
	ici := IncomingCallIndication{CallSignallingAddress: ta("203.0.113.7:1720"), CallID: callID}
	dec, err := DecodeIncomingCallIndication(ici.Encode())
	require.NoError(t, err)
	require.Equal(t, ici, dec)

	sci := roundTrip(t, &ServiceControlIndication{RequestSeqNum: 42, GenericData: []GenericData{H46018IncomingCall(ici)}})
	require.Equal(t, uint16(42), sci.SeqNum())
	got, ok := sci.IncomingCall()
	require.True(t, ok)
	require.Equal(t, ici, got)

	scr := roundTrip(t, &ServiceControlResponse{RequestSeqNum: 42, Result: -1})
	require.Equal(t, uint16(42), scr.SeqNum())
	require.Equal(t, -1, scr.Result)
	scr = roundTrip(t, &ServiceControlResponse{RequestSeqNum: 43, Result: 0})
	require.Equal(t, 0, scr.Result)

	// SCI and SCR are extension alternatives: their first octet is the extension bit and the
	// alternative's number (SCI = 5, SCR = 6).
	enc, err := Encode(&ServiceControlResponse{RequestSeqNum: 1, Result: -1})
	require.NoError(t, err)
	require.Equal(t, byte(0x86), enc[0])
}

func TestFacilityStartH245(t *testing.T) {
	callID := GUID{9}
	in := &UserInformation{Body: BodyFacility, Facility: &Facility{
		Reason:         FacilityStartH245,
		CallIdentifier: callID,
		H245Address:    ta("203.0.113.7:40000"),
	}}
	enc, err := in.Encode()
	require.NoError(t, err)
	out, err := DecodeUserInformation(enc)
	require.NoError(t, err)
	require.Equal(t, FacilityStartH245, out.Facility.Reason)
	require.Equal(t, callID, out.Facility.CallIdentifier)
	require.Equal(t, in.Facility.H245Address, out.Facility.H245Address)
}
