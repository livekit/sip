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

package sip

import (
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/rtp"
	psdp "github.com/pion/sdp/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/livekit/media-sdk/sdp"
	"github.com/livekit/sipgo/sip"
)

const reinviteAudioOnlyOffer = `v=0
o=peer 100 1 IN IP4 127.0.0.1
s=-
c=IN IP4 127.0.0.1
t=0 0
m=audio 5004 RTP/AVP 0 8
a=rtpmap:0 PCMU/8000
a=rtpmap:8 PCMA/8000
a=sendrecv
`

// The same call escalated to video: m=video appended at the end (RFC 3264 §8.1).
const reinviteVideoOffer = `v=0
o=peer 100 2 IN IP4 127.0.0.1
s=-
c=IN IP4 127.0.0.1
t=0 0
m=audio 5004 RTP/AVP 0 8
a=rtpmap:0 PCMU/8000
a=rtpmap:8 PCMA/8000
a=sendrecv
m=video 5006 RTP/AVP 126
a=rtpmap:126 H264/90000
a=fmtp:126 profile-level-id=42e01f;packetization-mode=1
a=rtcp-fb:* ccm fir
a=sendrecv
`

func mlines(t *testing.T, data []byte) []string {
	t.Helper()
	var out []string
	for _, l := range strings.Split(string(data), "\r\n") {
		if strings.HasPrefix(l, "m=") {
			out = append(out, l)
		}
	}
	return out
}

func origin(t *testing.T, data []byte) psdp.Origin {
	t.Helper()
	return parseSDP(t, data).Origin
}

func TestReinviteAnswer(t *testing.T) {
	m := newVideoTestPort(t, sdp.EncryptionNone)

	// Call setup: audio only.
	first, err := m.GenerateAnswer(crlfSDP(reinviteAudioOnlyOffer))
	require.NoError(t, err)
	require.Len(t, mlines(t, first), 1)
	assert.Nil(t, m.Video())

	t.Run("session refresh returns the same SDP", func(t *testing.T) {
		next, err := m.GenerateAnswer(crlfSDP(reinviteAudioOnlyOffer))
		require.NoError(t, err)
		assert.Equal(t, first, reinviteAnswer(first, next), "byte-identical, o= version unchanged")
	})

	// Re-INVITE adds video.
	next, err := m.GenerateAnswer(crlfSDP(reinviteVideoOffer))
	require.NoError(t, err)
	reply := reinviteAnswer(first, next)
	lines := mlines(t, reply)
	require.Len(t, lines, 2, "answer matches the new offer line for line")
	assert.Equal(t, mlines(t, first)[0], lines[0], "audio m-line kept from the running call")
	assert.True(t, strings.HasPrefix(lines[1], "m=video "))
	assert.NotContains(t, lines[1], "m=video 0 ")
	o1, o2 := origin(t, first), origin(t, reply)
	assert.Equal(t, o1.SessionID, o2.SessionID, "same session")
	assert.Equal(t, o1.SessionVersion+1, o2.SessionVersion, "version goes up because the SDP changed")

	v := m.Video()
	require.NotNil(t, v, "video started by the re-INVITE")
	assert.True(t, v.Config().PeerReceives())

	// Repeating the same re-INVITE changes nothing.
	again, err := m.GenerateAnswer(crlfSDP(reinviteVideoOffer))
	require.NoError(t, err)
	assert.Equal(t, reply, reinviteAnswer(reply, again))

	// Hold: the peer sends sendonly on video.
	hold := strings.Replace(reinviteVideoOffer, "a=rtcp-fb:* ccm fir\na=sendrecv", "a=rtcp-fb:* ccm fir\na=sendonly", 1)
	_, err = m.GenerateAnswer(crlfSDP(hold))
	require.NoError(t, err)
	assert.False(t, v.Config().PeerReceives(), "peer on hold does not want our video")
	assert.True(t, v.Config().PeerSends())

	// Resume.
	_, err = m.GenerateAnswer(crlfSDP(reinviteVideoOffer))
	require.NoError(t, err)
	assert.True(t, v.Config().PeerReceives())

	// The peer drops video (port 0): we stop sending.
	drop := strings.Replace(reinviteVideoOffer, "m=video 5006", "m=video 0", 1)
	next, err = m.GenerateAnswer(crlfSDP(drop))
	require.NoError(t, err)
	reply2 := reinviteAnswer(reply, next)
	assert.Equal(t, "m=video 0 RTP/AVP 126", mlines(t, reply2)[1])
	assert.False(t, v.Config().PeerReceives())
	assert.False(t, v.Config().PeerSends())
	assert.Nil(t, v.WriteRTP(&rtpHeaderForTest, []byte{0x65}), "writes are dropped, not errors")
}

func TestReinviteAnswerKeepsAudioCodec(t *testing.T) {
	prev := crlfSDP(`v=0
o=- 7 9 IN IP4 127.0.0.1
s=LiveKit
c=IN IP4 127.0.0.1
t=0 0
m=audio 20000 RTP/AVP 8
a=rtpmap:8 PCMA/8000
a=sendrecv
`)
	// The new answer picked another codec; the running pipeline still uses PCMA.
	next := crlfSDP(`v=0
o=- 100 102 IN IP4 127.0.0.1
s=LiveKit
c=IN IP4 127.0.0.1
t=0 0
m=audio 20000 RTP/AVP 0
a=rtpmap:0 PCMU/8000
a=sendrecv
`)
	assert.Equal(t, prev, reinviteAnswer(prev, next))

	assert.Equal(t, prev, reinviteAnswer(prev, []byte("garbage")), "unusable answer: keep the previous one")
	assert.Equal(t, prev, reinviteAnswer(prev, nil), "offerless re-INVITE")
}

func TestPictureFastUpdate(t *testing.T) {
	invite := sip.NewRequest(sip.INVITE, sip.Uri{User: "bob", Host: "198.51.100.7"})
	invite.AppendHeader(&sip.ViaHeader{ProtocolName: "SIP", ProtocolVersion: "2.0", Transport: "UDP", Host: "192.0.2.1", Port: 5060, Params: sip.NewParams()})
	invite.AppendHeader(fromTag(sip.Uri{User: "alice", Host: "192.0.2.1"}, "a1"))
	invite.AppendHeader(&sip.ToHeader{Address: sip.Uri{User: "bob", Host: "198.51.100.7"}, Params: sip.NewParams()})
	callID := sip.CallIDHeader("call-1")
	invite.AppendHeader(&callID)
	invite.AppendHeader(&sip.CSeqHeader{SeqNo: 1, MethodName: sip.INVITE})
	ok := sip.NewResponseFromRequest(invite, sip.StatusOK, "OK", nil)

	req := newInDialogRequest(sip.INFO, invite, ok, &sip.ContactHeader{Address: sip.Uri{Host: "192.0.2.1"}})
	setPictureFastUpdateBody(req)
	assert.Equal(t, sip.INFO, req.Method)
	assert.Equal(t, sip.INFO, req.CSeq().MethodName)
	assert.Equal(t, uint32(2), req.CSeq().SeqNo)
	assert.Equal(t, mediaControlContentType, req.ContentType().Value())
	assert.True(t, isPictureFastUpdate(req))

	// REFER built from the same dialog still carries Refer-To.
	refer := NewReferRequest(invite, ok, &sip.ContactHeader{Address: sip.Uri{Host: "192.0.2.1"}}, "sip:carol@example.com", nil)
	assert.Equal(t, sip.REFER, refer.CSeq().MethodName)
	assert.Equal(t, "sip:carol@example.com", refer.GetHeader("Refer-To").Value())

	dtmf := sip.NewRequest(sip.INFO, sip.Uri{})
	dtmf.AppendHeader(sip.NewHeader("Content-Type", "application/dtmf-relay"))
	dtmf.SetBody([]byte("Signal=5\r\nDuration=160\r\n"))
	assert.False(t, isPictureFastUpdate(dtmf))
}

func TestHandleInfoUnknownCall(t *testing.T) {
	h := NewTestSIP(t, TestSIPConfig{})
	req := sip.NewRequest(sip.INFO, sip.Uri{User: "test", Host: "127.0.0.1"})
	req.AppendHeader(fromTag(sip.Uri{User: "a", Host: "x"}, "remote"))
	to := &sip.ToHeader{Address: sip.Uri{User: "b", Host: "y"}, Params: sip.NewParams()}
	to.Params.Add("tag", "SCL_nonexistent")
	req.AppendHeader(to)
	callID := sip.CallIDHeader("no-such-call")
	req.AppendHeader(&callID)
	req.AppendHeader(&sip.CSeqHeader{SeqNo: 2, MethodName: sip.INFO})
	setPictureFastUpdateBody(req)
	res := h.Handle(req).WaitResponseTimeout(t, time.Second)
	assert.Equal(t, sip.StatusCallTransactionDoesNotExists, res.StatusCode)
}

func TestVideoInfoKeyframeFallback(t *testing.T) {
	// A legacy endpoint that negotiated no RTCP keyframe feedback.
	offer := strings.Replace(reinviteVideoOffer, "a=rtcp-fb:* ccm fir\n", "", 1)
	m := newVideoTestPort(t, sdp.EncryptionNone)
	_, err := m.GenerateAnswer(crlfSDP(offer))
	require.NoError(t, err)
	v := m.Video()
	require.NotNil(t, v)
	require.False(t, v.Config().Feedback.FIR || v.Config().Feedback.PLI)

	var infos atomic.Int32
	v.SetSignalingKeyframeRequest(func() { infos.Add(1) })
	v.RequestKeyframe()
	v.RequestKeyframe()
	assert.Equal(t, int32(1), infos.Load(), "SIP INFO is rate-limited")

	// Keyframe requests arriving by SIP INFO reach the room side.
	var requested atomic.Int32
	v.OnKeyframeRequest(func() { requested.Add(1) })
	v.KeyframeRequested()
	assert.Equal(t, int32(1), requested.Load())
}

var rtpHeaderForTest = rtp.Header{Version: 2, SequenceNumber: 1, Timestamp: 1}

func fromTag(addr sip.Uri, tag string) *sip.FromHeader {
	h := &sip.FromHeader{Address: addr, Params: sip.NewParams()}
	h.Params.Add("tag", tag)
	return h
}
