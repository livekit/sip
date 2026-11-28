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

package h245

import (
	"encoding/hex"
	"net/netip"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/livekit/sip/pkg/h323/per"
)

func one(t *testing.T, b []byte) *Message {
	t.Helper()
	ms, err := Decode(b)
	require.NoError(t, err, hex.EncodeToString(b))
	require.Len(t, ms, 1)
	return ms[0]
}

// Encodings computed by hand from X.691 (ALIGNED variant).
func TestVectors(t *testing.T) {
	// MultimediaSystemControlMessage: ext bit, 2-bit index. ResponseMessage: ext bit, 5-bit index
	// (19 root alternatives). TerminalCapabilitySetAck: ext bit, then sequenceNumber (range 256:
	// one aligned octet).
	//   0 01 0 00011 0 -> 0010 0001 1 + pad -> 21 80, then 07
	require.Equal(t, "218007", hex.EncodeToString(EncodeTCSAck(7)))
	// MSDAck: 0 01 0 00001 0 d -> master: 0010 0000 100 -> 20 80; slave: 20 a0
	require.Equal(t, "2080", hex.EncodeToString(EncodeMSDAck(true)))
	require.Equal(t, "20a0", hex.EncodeToString(EncodeMSDAck(false)))
	// RoundTripDelayResponse (index 16): 0 01 0 10000 0 + pad, seq -> 28 00 09
	require.Equal(t, "280009", hex.EncodeToString(EncodeRoundTripDelayResponse(9)))
	// EndSessionCommand: 0 10 | 0 101 (7 root: 3 bits) | 0 01 (3 root: 2 bits) -> 0100 1010 01 -> 4a 40
	require.Equal(t, "4a40", hex.EncodeToString(EncodeEndSession()))
	// CloseLogicalChannelAck (index 7): 0 01 0 00111 0 + pad, channel-1 in 16 bits -> 23 80 00 64
	require.Equal(t, "23800064", hex.EncodeToString(EncodeCLCAck(101)))
}

func TestRoundTrips(t *testing.T) {
	m := one(t, EncodeMSD(MasterSlaveDetermination{TerminalType: 50, StatusDeterminationNumber: 0xabcdef}))
	require.Equal(t, Request, m.Kind)
	require.Equal(t, ReqMSD, m.Type)
	require.Equal(t, 50, m.MSD.TerminalType)
	require.EqualValues(t, 0xabcdef, m.MSD.StatusDeterminationNumber)

	m = one(t, EncodeMSDAck(false))
	require.False(t, m.MSDAck.Master)

	m = one(t, EncodeTCSAck(3))
	require.Equal(t, RespTCSAck, m.Type)
	require.EqualValues(t, 3, m.SeqNum)

	m = one(t, EncodeTCS(&TerminalCapabilitySet{SeqNum: 1, Audio: []Audio{{G722_64k, 20}, {G711Ulaw64k, 30}}, TelephoneEventPT: 101}))
	require.Equal(t, ReqTCS, m.Type)
	require.EqualValues(t, 1, m.TCS.SeqNum)
	require.Equal(t, []Audio{{G722_64k, 20}, {G711Ulaw64k, 30}}, m.TCS.Audio)
	require.False(t, m.TCS.Partial)
	require.True(t, m.TCS.HasAudio(G711Ulaw64k))
	require.False(t, m.TCS.HasAudio(G711Alaw64k))

	m = one(t, EncodeRoundTripDelayRequest(5))
	require.Equal(t, ReqRoundTripDelay, m.Type)
	require.EqualValues(t, 5, m.SeqNum)

	m = one(t, EncodeCLC(4))
	require.Equal(t, ReqCLC, m.Type)
	require.EqualValues(t, 4, m.Channel)

	m = one(t, EncodeEndSession())
	require.True(t, m.EndSession)

	m = one(t, EncodeUserInput("5"))
	require.Equal(t, "5", m.UserInput)

	rtp, rtcp := netip.MustParseAddrPort("10.0.0.5:5004"), netip.MustParseAddrPort("10.0.0.5:5005")
	m = one(t, EncodeOLCAck(&OpenLogicalChannelAck{Channel: 1, SessionID: 1, MediaChannel: rtp, MediaControlChannel: rtcp}))
	require.Equal(t, RespOLCAck, m.Type)
	require.EqualValues(t, 1, m.OLCAck.Channel)
	require.Equal(t, rtp, m.OLCAck.MediaChannel)
	require.Equal(t, rtcp, m.OLCAck.MediaControlChannel)

	m = one(t, EncodeOLCReject(3, OLCRejectDataTypeNotSupported))
	require.Equal(t, OLCRejectDataTypeNotSupported, m.OLCReject.Cause)

	olc := &OpenLogicalChannel{Channel: 9, Forward: DataType{Audio: &Audio{G711Alaw64k, 20}}, ForwardParams: &ChannelParams{SessionID: 1, MediaControlChannel: rtcp, DynamicPayloadType: 101}}
	m = one(t, EncodeOLC(olc))
	require.EqualValues(t, 9, m.OLC.Channel)
	require.Equal(t, G711Alaw64k, m.OLC.Forward.Audio.Codec)
	require.Equal(t, 20, m.OLC.Forward.Audio.Frames)
	require.Equal(t, rtcp, m.OLC.ForwardParams.MediaControlChannel)
	require.Equal(t, 101, m.OLC.ForwardParams.DynamicPayloadType)
}

func TestSeveralPDUs(t *testing.T) {
	b := append(append(EncodeMSDAck(true), EncodeTCSAck(2)...), EncodeRoundTripDelayRequest(1)...)
	ms, err := Decode(b)
	require.NoError(t, err)
	require.Len(t, ms, 3)
	require.Equal(t, RespMSDAck, ms[0].Type)
	require.Equal(t, RespTCSAck, ms[1].Type)
	require.Equal(t, ReqRoundTripDelay, ms[2].Type)
	require.Equal(t, EncodeTCSAck(2), ms[1].Raw)
}

func TestFunctionNotUnderstood(t *testing.T) {
	// A RequestMode (request index 8) we do not model.
	req := per.Encode(func(w *per.Writer) {
		w.Choice(0, 4, true)
		w.Choice(8, 11, true)
		w.Bits(0xabc, 12)
	})
	m := one(t, req)
	require.Equal(t, 8, m.Type)
	fnu, ok := EncodeFunctionNotUnderstood(m)
	require.True(t, ok)
	got := one(t, fnu)
	require.Equal(t, Indication, got.Kind)
	require.Equal(t, IndFNU, got.Type)
	_, ok = EncodeFunctionNotUnderstood(&Message{Kind: Indication, Raw: []byte{1}})
	require.False(t, ok)
}

func TestDetermine(t *testing.T) {
	ours := MasterSlaveDetermination{TerminalType: TerminalTypeOurs, StatusDeterminationNumber: 5}
	master, ok := Determine(ours, MasterSlaveDetermination{TerminalType: TerminalTypeTerminal, StatusDeterminationNumber: 1})
	require.True(t, ok)
	require.False(t, master, "the endpoint's higher terminal type wins")
	master, ok = Determine(MasterSlaveDetermination{TerminalType: 50, StatusDeterminationNumber: 1}, MasterSlaveDetermination{TerminalType: 50, StatusDeterminationNumber: 2})
	require.True(t, ok)
	require.True(t, master)
	_, ok = Determine(MasterSlaveDetermination{TerminalType: 50, StatusDeterminationNumber: 7}, MasterSlaveDetermination{TerminalType: 50, StatusDeterminationNumber: 7})
	require.False(t, ok)
}

func TestFastStart(t *testing.T) {
	callerRTP, callerRTCP := netip.MustParseAddrPort("192.168.1.9:3230"), netip.MustParseAddrPort("192.168.1.9:3231")
	offer := Offer([]Audio{{G711Ulaw64k, 20}, {G722_64k, 20}, {G711Alaw64k, 20}}, callerRTP, callerRTCP, 1)
	require.Len(t, offer, 6)
	// A video proposal we cannot decode is dropped, not fatal.
	video := per.Encode(func(w *per.Writer) {
		w.Bit(false)
		w.Bit(false)
		w.Constrained(20, 1, 65535)
		w.Bit(false)
		w.Bit(false)
		w.Choice(2, 6, true) // videoData
		w.Bits(0, 8)
	})
	olcs, dropped := ParseFastStart(append(offer, video))
	require.Len(t, olcs, 6)
	require.Equal(t, 1, dropped)

	fs, ok := SelectFastStart(olcs, Preferred)
	require.True(t, ok)
	require.Equal(t, G722_64k, fs.Codec, "G.722 is preferred over the caller's first choice")
	require.Equal(t, callerRTP, fs.RemoteRTP)
	require.Equal(t, callerRTCP, fs.RemoteRTCP)
	require.Equal(t, 20, fs.Frames)

	_, ok = SelectFastStart(olcs, []AudioCodec{AudioOther})
	require.False(t, ok)

	ourRTP, ourRTCP := netip.MustParseAddrPort("203.0.113.1:30000"), netip.MustParseAddrPort("203.0.113.1:30001")
	answer := fs.Answer(ourRTP, ourRTCP, 101)
	codec, rtp, ok := Accepted(answer)
	require.True(t, ok)
	require.Equal(t, G722_64k, codec)
	require.Equal(t, ourRTP, rtp)

	back, _ := ParseFastStart(answer)
	require.Len(t, back, 2)
	require.Equal(t, fs.Receive.Channel, back[0].Channel)
	require.EqualValues(t, 101, back[1].Channel)
	require.True(t, back[1].Forward.Null)
	require.Nil(t, back[1].ForwardParams)
	require.Equal(t, ourRTCP, back[1].ReverseParams.MediaControlChannel)
}
