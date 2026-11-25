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

package sdp_test

import (
	"net/netip"
	"strings"
	"testing"

	"github.com/pion/sdp/v3"
	"github.com/stretchr/testify/require"

	. "github.com/livekit/media-sdk/sdp"
)

// Shaped like an offer from a Cisco CE/RoomOS endpoint: audio, main video,
// slides video, BFCP and the Cisco iX channel.
const ciscoStyleOffer = `v=0
o=tandberg 3 1 IN IP4 192.0.2.10
s=-
c=IN IP4 192.0.2.10
b=AS:6000
t=0 0
m=audio 51510 RTP/AVP 107 8 0 101
b=TIAS:64000
a=rtpmap:107 MP4A-LATM/90000
a=fmtp:107 profile-level-id=24;object=23;bitrate=64000
a=rtpmap:8 PCMA/8000
a=rtpmap:0 PCMU/8000
a=rtpmap:101 telephone-event/8000
a=fmtp:101 0-15
a=sendrecv
m=video 51512 RTP/AVP 97 126
b=TIAS:6000000
a=rtpmap:97 H264/90000
a=fmtp:97 profile-level-id=428016;max-mbps=245000;max-fs=8160;max-smbps=245000
a=rtpmap:126 H264/90000
a=fmtp:126 profile-level-id=428016;packetization-mode=1;max-mbps=245000;max-fs=8160
a=rtcp-fb:* nack pli
a=rtcp-fb:* ccm fir
a=content:main
a=label:11
a=sendrecv
m=video 51514 RTP/AVP 97 126
b=TIAS:6000000
a=rtpmap:97 H264/90000
a=fmtp:97 profile-level-id=428016
a=rtpmap:126 H264/90000
a=fmtp:126 profile-level-id=428016;packetization-mode=1
a=content:slides
a=label:12
a=sendrecv
m=application 5070 UDP/BFCP *
a=floorctrl:c-s
a=confid:1
a=userid:2
a=floorid:2 mstrm:12
a=setup:actpass
a=connection:new
m=application 51516 RTP/AVP 100
a=rtpmap:100 xdata/90000
a=sendrecv
`

func crlf(s string) []byte {
	return []byte(strings.ReplaceAll(s, "\n", "\r\n"))
}

func TestAnswerRejectsNonAudioMediaLines(t *testing.T) {
	offer, err := ParseOfferWith(codecSet(), crlf(ciscoStyleOffer))
	require.NoError(t, err)
	require.Equal(t, 0, offer.AudioIndex)

	ip := netip.MustParseAddr("198.51.100.1")
	answer, mc, err := offer.Answer(ip, 20000, EncryptionNone)
	require.NoError(t, err)
	require.Contains(t, []string{"PCMU", "PCMA"}, mc.Audio.Info.SDPName())

	ms := answer.SDP.MediaDescriptions
	require.Len(t, ms, len(offer.SDP.MediaDescriptions), "RFC 3264: same number of m-lines")
	for i, m := range ms {
		om := offer.SDP.MediaDescriptions[i]
		require.Equal(t, om.MediaName.Media, m.MediaName.Media, "m-line %d: same media type", i)
		require.Equal(t, om.MediaName.Protos, m.MediaName.Protos, "m-line %d: same transport", i)
		require.NotEmpty(t, m.MediaName.Formats, "m-line %d: at least one format", i)
		if i == 0 {
			require.Equal(t, 20000, m.MediaName.Port.Value)
			continue
		}
		require.Equal(t, 0, m.MediaName.Port.Value, "m-line %d must be rejected", i)
		require.Empty(t, m.Attributes, "m-line %d: rejected stream carries no attributes", i)
	}
	require.Equal(t, []string{"*"}, ms[3].MediaName.Formats)

	// Round-trip through the wire format.
	data, err := answer.SDP.Marshal()
	require.NoError(t, err)
	var parsed sdp.SessionDescription
	require.NoError(t, parsed.Unmarshal(data))
	require.Len(t, parsed.MediaDescriptions, 5)
	require.Contains(t, string(data), "m=video 0 RTP/AVP 97 126\r\n")
	require.Contains(t, string(data), "m=application 0 UDP/BFCP *\r\n")
}

func TestAnswerAudioNotFirstMediaLine(t *testing.T) {
	const offerSDP = `v=0
o=- 1 1 IN IP4 192.0.2.10
s=-
c=IN IP4 192.0.2.10
t=0 0
m=video 40000 RTP/AVP 96
a=rtpmap:96 H264/90000
m=audio 40002 RTP/AVP 0
a=rtpmap:0 PCMU/8000
`
	offer, err := ParseOfferWith(codecSet(), crlf(offerSDP))
	require.NoError(t, err)
	require.Equal(t, 1, offer.AudioIndex)
	require.Equal(t, uint16(40002), offer.Addr.Port())

	answer, _, err := offer.Answer(netip.MustParseAddr("198.51.100.1"), 20000, EncryptionNone)
	require.NoError(t, err)
	require.Equal(t, 1, answer.AudioIndex)
	ms := answer.SDP.MediaDescriptions
	require.Len(t, ms, 2)
	require.Equal(t, "video", ms[0].MediaName.Media)
	require.Equal(t, 0, ms[0].MediaName.Port.Value)
	require.Equal(t, "audio", ms[1].MediaName.Media)
	require.Equal(t, 20000, ms[1].MediaName.Port.Value)
}

func TestParseSkipsDisabledAudioMediaLine(t *testing.T) {
	const offerSDP = `v=0
o=- 1 1 IN IP4 192.0.2.10
s=-
c=IN IP4 192.0.2.10
t=0 0
m=audio 0 RTP/AVP 0
m=audio 40002 RTP/AVP 8
a=rtpmap:8 PCMA/8000
`
	offer, err := ParseOfferWith(codecSet(), crlf(offerSDP))
	require.NoError(t, err)
	require.Equal(t, 1, offer.AudioIndex)

	answer, _, err := offer.Answer(netip.MustParseAddr("198.51.100.1"), 20000, EncryptionNone)
	require.NoError(t, err)
	ms := answer.SDP.MediaDescriptions
	require.Len(t, ms, 2)
	require.Equal(t, 0, ms[0].MediaName.Port.Value)
	require.Equal(t, 20000, ms[1].MediaName.Port.Value)
}
