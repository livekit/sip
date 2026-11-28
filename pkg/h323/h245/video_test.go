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
	"net/netip"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/livekit/sip/pkg/h323/per"
)

func TestH241Levels(t *testing.T) {
	require.Equal(t, 31, LevelIDC(71))
	require.Equal(t, 40, LevelIDC(85))
	require.Equal(t, 9, LevelIDC(19))
	require.Equal(t, 31, LevelIDC(72), "unknown values round down")
	require.Equal(t, 71, H241Level(31))
	require.Equal(t, 85, H241Level(40))
	h := H264{Profiles: H264ProfileBaseline | H264ProfileHigh, Level: 71}
	require.Equal(t, "42e01f", h.ProfileLevelID())
	require.Equal(t, "64001f", H264{Profiles: H264ProfileHigh, Level: 71}.ProfileLevelID())
}

func TestTCSWithVideo(t *testing.T) {
	in := &TerminalCapabilitySet{
		SeqNum:           3,
		Audio:            []Audio{{G722_64k, 20}, {G711Ulaw64k, 20}},
		TelephoneEventPT: 101,
		Video:            []H264{{Profiles: H264ProfileBaseline | H264ProfileHigh, Level: 85, MaxFS: 8192, MaxMBPS: 245500, MaxBitRate: 2048000}},
	}
	m := one(t, EncodeTCS(in))
	require.Equal(t, ReqTCS, m.Type)
	require.False(t, m.TCS.Partial)
	require.Equal(t, in.Audio, m.TCS.Audio)
	require.Len(t, m.TCS.Video, 1)
	v := m.TCS.Video[0]
	require.Equal(t, H264ProfileBaseline|H264ProfileHigh, v.Profiles)
	require.Equal(t, 85, v.Level)
	require.Equal(t, 8192, v.MaxFS)
	require.Equal(t, 245500, v.MaxMBPS)
	require.Equal(t, 2048000, v.MaxBitRate)
	mode0, mode1, known := m.TCS.H264PacketizationModes()
	require.True(t, mode0)
	require.True(t, mode1)
	require.True(t, known)

	// Audio-only sets do not change.
	audio := one(t, EncodeTCS(&TerminalCapabilitySet{SeqNum: 1, Audio: in.Audio, TelephoneEventPT: 101}))
	require.Empty(t, audio.TCS.Video)
	_, _, known = audio.TCS.H264PacketizationModes()
	require.False(t, known)
}

// TestTCSSkipsOtherVideo: endpoints list H.261 and H.263 before H.264.
func TestTCSSkipsOtherVideo(t *testing.T) {
	h264 := H264{Profiles: H264ProfileBaseline, Level: 71, MaxBitRate: 1920000}
	b := encodeMessage(Request, ReqTCS, func(w *per.Writer) {
		w.Bit(false)
		w.Bit(false) // multiplexCapability
		w.Bit(true)  // capabilityTable
		w.Bit(false) // capabilityDescriptors
		w.Constrained(9, 0, 255)
		w.OID(ProtocolID)
		w.ConstrainedLength(5, 1, 256)
		entry := func(n int, alt int, body func()) {
			w.Bit(true)
			w.Constrained(int64(n), 1, 65535)
			w.Choice(alt, 12, true)
			body()
		}
		entry(1, 4, func() { Audio{G711Ulaw64k, 30}.encode(w) })
		entry(2, 1, func() { // receiveVideoCapability: H.261 QCIF and CIF
			w.Choice(1, 5, true)
			w.Bit(false)
			w.Bit(true)
			w.Bit(true)
			w.Constrained(1, 1, 4)
			w.Constrained(1, 1, 4)
			w.Boolean(true)
			w.Constrained(19200, 1, 19200)
			w.Boolean(false)
		})
		entry(3, 1, func() { // H.263 with all optional fields and an extension
			w.Choice(3, 5, true)
			w.Bit(true)
			w.Bits(0x7f, 7)
			for range 5 {
				w.Constrained(2, 1, 32)
			}
			w.Constrained(19200, 1, 192400)
			w.Bits(0x15, 5)
			w.Constrained(1000, 0, 524287)
			w.Constrained(64, 0, 65535)
			w.Extensions([][]byte{per.Encode(func(w *per.Writer) { w.Constrained(10, 1, 3600) })})
		})
		entry(4, 2, func() { H264{Profiles: H264ProfileHigh, Level: 85}.encode(w) }) // transmit only
		entry(5, 3, func() { h264.encode(w) })                                       // receiveAndTransmit
	})
	m := one(t, b)
	require.False(t, m.TCS.Partial)
	require.Len(t, m.TCS.Audio, 1)
	require.Len(t, m.TCS.Video, 1, "transmit-only capabilities are not what it receives")
	require.Equal(t, 71, m.TCS.Video[0].Level)
	require.Equal(t, 1920000, m.TCS.Video[0].MaxBitRate)
}

func TestVideoOLC(t *testing.T) {
	h := H264{Profiles: H264ProfileBaseline, Level: 71, MaxBitRate: 1024000}
	in := &OpenLogicalChannel{
		Channel: 102,
		Forward: DataType{Video: &Video{H264: &h}},
		ForwardParams: &ChannelParams{
			SessionID:           VideoSession,
			MediaControlChannel: netip.MustParseAddrPort("203.0.113.1:30003"),
			DynamicPayloadType:  97,
			MediaPacketization:  H264Packetization(1, 97),
		},
	}
	m := one(t, EncodeOLC(in))
	require.Equal(t, ReqOLC, m.Type)
	require.NotNil(t, m.OLC.Forward.Video)
	require.NotNil(t, m.OLC.Forward.Video.H264)
	require.Equal(t, h, *m.OLC.Forward.Video.H264)
	p := m.OLC.ForwardParams
	require.Equal(t, VideoSession, p.SessionID)
	require.Equal(t, 97, p.DynamicPayloadType)
	require.Equal(t, 1, p.MediaPacketization.PacketizationMode())
	require.Equal(t, 97, p.MediaPacketization.PayloadType)
	require.Equal(t, netip.MustParseAddrPort("203.0.113.1:30003"), p.MediaControlChannel)

	in.ForwardParams.MediaPacketization = H264Packetization(0, -1)
	m = one(t, EncodeOLC(in))
	require.Equal(t, 0, m.OLC.ForwardParams.MediaPacketization.PacketizationMode())
	require.Equal(t, -1, m.OLC.ForwardParams.MediaPacketization.PayloadType)
}

// An H.239 content channel (extendedVideoCapability) decodes, to be refused.
func TestExtendedVideoOLC(t *testing.T) {
	b := encodeMessage(Request, ReqOLC, func(w *per.Writer) {
		w.Bit(false)
		w.Bit(false)
		w.Constrained(5, 1, 65535)
		w.Bit(false)
		w.Bit(false)
		w.Choice(2, 6, true)               // videoData
		w.ChoiceExt(1, []byte{0x12, 0x34}) // extendedVideoCapability (contents skipped)
		w.ChoiceExt(0, per.Encode(ChannelParams{SessionID: 3}.encode))
	})
	m := one(t, b)
	require.NotNil(t, m.OLC)
	require.Nil(t, m.OLC.Forward.Video.H264)
	require.Equal(t, "extended", m.OLC.Forward.Video.Kind)
}

func TestVideoCommands(t *testing.T) {
	m := one(t, EncodeVideoFastUpdate(101))
	require.Equal(t, Command, m.Kind)
	require.Equal(t, CmdMiscellaneous, m.Type)
	require.True(t, m.VideoFastUpdate)
	require.EqualValues(t, 101, m.Channel)

	m = one(t, EncodeFlowControl(7, 512000))
	require.Equal(t, CmdFlowControl, m.Type)
	require.EqualValues(t, 7, m.Channel)
	require.Equal(t, 512000, m.FlowControl.MaxBitRate)
	m = one(t, EncodeFlowControl(7, 0))
	require.Equal(t, 0, m.FlowControl.MaxBitRate)

	// A fast update followed by another message in the same buffer: both decode.
	ms, err := Decode(append(EncodeVideoFastUpdate(3), EncodeTCSAck(4)...))
	require.NoError(t, err)
	require.Len(t, ms, 2)
	require.True(t, ms[0].VideoFastUpdate)
	require.Equal(t, RespTCSAck, ms[1].Type)
}

// An OLC we cannot decode (a T.120 data channel) still reports its channel number, to be refused.
func TestUndecodableOLCChannel(t *testing.T) {
	b := encodeMessage(Request, ReqOLC, func(w *per.Writer) {
		w.Bit(false)
		w.Bit(false)
		w.Constrained(7, 1, 65535)
		w.Bit(false)
		w.Bit(false)
		w.Choice(4, 6, true) // data: DataApplicationCapability, not decoded
		w.Bits(0, 16)
	})
	ms, err := Decode(b)
	require.Error(t, err)
	require.Len(t, ms, 1)
	require.Equal(t, ReqOLC, ms[0].Type)
	require.Nil(t, ms[0].OLC)
	require.EqualValues(t, 7, ms[0].Channel)
}
