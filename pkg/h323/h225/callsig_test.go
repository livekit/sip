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
	"testing"

	"github.com/stretchr/testify/require"
)

func uiRoundTrip(t *testing.T, u *UserInformation) *UserInformation {
	t.Helper()
	enc, err := u.Encode()
	require.NoError(t, err)
	out, err := DecodeUserInformation(enc)
	require.NoError(t, err)
	require.Equal(t, u.Body, out.Body)
	require.Equal(t, u.H245Tunneling, out.H245Tunneling)
	require.Equal(t, u.H245Control, out.H245Control)
	return out
}

func TestSetupRoundTrip(t *testing.T) {
	conf, callID := GUID{1, 2, 3}, GUID{9, 8, 7}
	u := uiRoundTrip(t, &UserInformation{
		Body: BodySetup,
		Setup: &Setup{
			SourceAddress:        []AliasAddress{DialedDigits("52798953"), H323ID("Studio")},
			SourceInfo:           EndpointType{Terminal: true, Vendor: &VendorIdentifier{ProductID: []byte("Poly")}},
			DestinationAddress:   []AliasAddress{H323ID("my-test-room")},
			DestCallSignalAddr:   ta("203.0.113.1:1720"),
			ConferenceID:         conf,
			SourceCallSignalAddr: ta("192.168.1.9:1720"),
			CallIdentifier:       callID,
			FastStart:            [][]byte{{1, 2, 3}, {4, 5}},
			MediaWaitForConnect:  true,
			EndpointID:           "ep1",
		},
		H245Tunneling: true,
		H245Control:   [][]byte{{0x21, 0x80, 0x01}},
	})
	s := u.Setup
	require.Equal(t, "52798953", s.SourceAddress[0].Value)
	require.Equal(t, "my-test-room", s.DestinationAddress[0].Value)
	require.Equal(t, "203.0.113.1:1720", s.DestCallSignalAddr.String())
	require.Equal(t, conf, s.ConferenceID)
	require.Equal(t, callID, s.CallIdentifier)
	require.Equal(t, "192.168.1.9:1720", s.SourceCallSignalAddr.String())
	require.Equal(t, [][]byte{{1, 2, 3}, {4, 5}}, s.FastStart)
	require.True(t, s.MediaWaitForConnect)
	require.Equal(t, "ep1", s.EndpointID)
	require.True(t, s.SourceInfo.Terminal)
}

func TestAnswersRoundTrip(t *testing.T) {
	callID := GUID{5}
	for _, b := range []Body{BodyCallProceeding, BodyAlerting, BodyConnect} {
		for _, refused := range []bool{false, true} {
			u := uiRoundTrip(t, &UserInformation{
				Body: b,
				Answer: &Answer{
					DestinationInfo:    EndpointType{Terminal: true},
					ConferenceID:       GUID{3},
					CallIdentifier:     callID,
					FastStart:          [][]byte{{7}},
					FastConnectRefused: refused,
				},
				H245Tunneling: true,
			})
			require.Equal(t, callID, u.Answer.CallIdentifier, b.String())
			require.Equal(t, [][]byte{{7}}, u.Answer.FastStart)
			require.Equal(t, refused, u.Answer.FastConnectRefused, b.String())
			if b == BodyConnect {
				require.Equal(t, GUID{3}, u.Answer.ConferenceID)
			}
		}
	}
}

func TestReleaseFacilityStatusRoundTrip(t *testing.T) {
	u := uiRoundTrip(t, &UserInformation{Body: BodyReleaseComplete, ReleaseComplete: &ReleaseComplete{Reason: RCSecurityDenied, CallIdentifier: GUID{1}}})
	require.Equal(t, RCSecurityDenied, u.ReleaseComplete.Reason)
	require.Equal(t, GUID{1}, u.ReleaseComplete.CallIdentifier)
	u = uiRoundTrip(t, &UserInformation{Body: BodyReleaseComplete, ReleaseComplete: &ReleaseComplete{Reason: -1}})
	require.Equal(t, -1, u.ReleaseComplete.Reason)

	u = uiRoundTrip(t, &UserInformation{Body: BodyFacility, Facility: &Facility{Reason: FacilityUndefinedReason, CallIdentifier: GUID{2}}, H245Tunneling: true, H245Control: [][]byte{{1}, {2, 3}}})
	require.Equal(t, FacilityUndefinedReason, u.Facility.Reason)

	uiRoundTrip(t, &UserInformation{Body: BodyEmpty, H245Tunneling: true, H245Control: [][]byte{{0x20, 0x00}}})

	u = uiRoundTrip(t, &UserInformation{Body: BodyStatus, Status: &Status{CallIdentifier: GUID{4}}})
	require.Equal(t, GUID{4}, u.Status.CallIdentifier)
	u = uiRoundTrip(t, &UserInformation{Body: BodyStatusInquiry, Status: &Status{CallIdentifier: GUID{4}}})
	require.Equal(t, GUID{4}, u.Status.CallIdentifier)
}

func TestUserInformationGarbage(t *testing.T) {
	enc, err := (&UserInformation{Body: BodySetup, Setup: &Setup{SourceInfo: EndpointType{Terminal: true}}}).Encode()
	require.NoError(t, err)
	for i := range enc {
		_, _ = DecodeUserInformation(enc[:i])
	}
	_, err = DecodeUserInformation([]byte{0xff, 0xff})
	require.Error(t, err)
}
