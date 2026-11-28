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

package call

import (
	"context"
	"net/netip"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/livekit/sip/pkg/h323/h225"
	"github.com/livekit/sip/pkg/h323/h245"
	"github.com/livekit/sip/pkg/h323/q931"
)

var (
	ourVideo  = netip.MustParseAddrPort("203.0.113.1:30010")
	ourVRTCP  = netip.MustParseAddrPort("203.0.113.1:30011")
	polyVideo = netip.MustParseAddrPort("192.168.1.20:2328")
	polyVRTCP = netip.MustParseAddrPort("192.168.1.20:2329")
)

func localVideo(rtp, rtcp netip.AddrPort) *LocalVideo {
	return &LocalVideo{
		RTP:     rtp,
		RTCP:    rtcp,
		Receive: h245.H264{Profiles: h245.H264ProfileBaseline | h245.H264ProfileHigh, Level: 85, MaxBitRate: 2048000},
		Send:    h245.H264{Profiles: h245.H264ProfileBaseline, Level: 71, MaxBitRate: 2048000},
	}
}

// Our caller calls our answering side, both with video.
func TestVideoCallerToCall(t *testing.T) {
	l, calls := listen(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	p := production(nil, l.Addr().String())
	p.Video = localVideo(ourVideo, ourVRTCP)
	caller, err := Dial(ctx, p)
	require.NoError(t, err)
	defer caller.Hangup()
	c := next(t, calls)

	answered := make(chan *Media, 1)
	go func() {
		m, err := c.Answer(ctx, AnswerParams{LocalRTP: polyRTP, LocalRTCP: polyRTCP, Video: localVideo(polyVideo, polyVRTCP)})
		require.NoError(t, err)
		answered <- m
	}()
	_, err = caller.Wait(ctx)
	require.NoError(t, err)
	<-answered

	cv := caller.Video(ctx, 5*time.Second)
	require.NotNil(t, cv)
	require.True(t, cv.Sends)
	require.True(t, cv.Receives)
	require.Equal(t, polyVideo, cv.Remote)
	require.Equal(t, polyVRTCP, cv.RemoteRTCP)
	require.Equal(t, 1, cv.PacketizationMode)
	require.Equal(t, 85, cv.PeerReceive.Level)
	require.Equal(t, 71, cv.PeerSends.Level, "the answering side sends within its Send cap")

	av := c.Video(ctx, 5*time.Second)
	require.NotNil(t, av)
	require.True(t, av.Sends)
	require.True(t, av.Receives)
	require.Equal(t, ourVideo, av.Remote)
	require.Equal(t, videoPayloadType, av.ReceivePT)

	// Fast updates both ways.
	gotCall, gotCaller := make(chan struct{}, 1), make(chan struct{}, 1)
	c.OnVideoFastUpdate(func() { gotCall <- struct{}{} })
	caller.OnVideoFastUpdate(func() { gotCaller <- struct{}{} })
	caller.RequestVideoFastUpdate()
	waitCh(t, gotCall, "the answering side got no fast update")
	c.RequestVideoFastUpdate()
	waitCh(t, gotCaller, "the caller got no fast update")
}

// Video off on one side: audio works, video is nil.
func TestVideoOneSided(t *testing.T) {
	l, calls := listen(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	p := production(nil, l.Addr().String())
	p.Video = localVideo(ourVideo, ourVRTCP)
	caller, err := Dial(ctx, p)
	require.NoError(t, err)
	defer caller.Hangup()
	c := next(t, calls)
	go func() { _, _ = c.Answer(ctx, AnswerParams{LocalRTP: polyRTP, LocalRTCP: polyRTCP}) }()
	_, err = caller.Wait(ctx)
	require.NoError(t, err)
	require.Nil(t, caller.Video(ctx, 300*time.Millisecond))
	require.Nil(t, c.Video(ctx, 300*time.Millisecond))
}

// A Poly-style callee with video: it refuses packetization mode 1, opens its own H.264, limits our
// bit rate, and tries a second video channel (as for content), which is refused.
func TestVideoPolyStyle(t *testing.T) {
	ln, conns := listenTCP(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	p := production(nil, ln.Addr().String())
	p.Video = localVideo(ourVideo, ourVRTCP)
	caller, err := Dial(ctx, p)
	require.NoError(t, err)
	defer caller.Hangup()
	f := newFakeCallee(t, <-conns)
	f.readSetup()
	f.answer(h225.BodyAlerting, netip.AddrPort{})

	f.connectH245(f.setup.H245Address.AddrPort)
	// It receives H.264 level 3.1, 1 Mbit/s (sent after its audio capability set).
	f.write(h245.EncodeTCS(&h245.TerminalCapabilitySet{SeqNum: 2, Audio: f.caps,
		Video: []h245.H264{{Profiles: h245.H264ProfileBaseline, Level: 71, MaxBitRate: 1000000}}}))
	f.answer(h225.BodyConnect, netip.AddrPort{})

	// Our first video channel, in mode 1, is refused; the second is in mode 0 and accepted.
	isVideoOLC := func(m *h245.Message) bool {
		return m.Kind == h245.Request && m.Type == h245.ReqOLC && m.OLC.Forward.Video != nil
	}
	first := f.expect(isVideoOLC)
	require.Equal(t, 1, first.OLC.ForwardParams.MediaPacketization.PacketizationMode())
	require.Equal(t, 71, first.OLC.Forward.Video.H264.Level, "capped by what it receives")
	require.Equal(t, 1000000, first.OLC.Forward.Video.H264.MaxBitRate)
	require.Equal(t, ourVRTCP, first.OLC.ForwardParams.MediaControlChannel)
	f.write(h245.EncodeOLCReject(first.OLC.Channel, h245.OLCRejectDataTypeNotSupported))
	second := f.expect(isVideoOLC)
	require.Equal(t, 0, second.OLC.ForwardParams.MediaPacketization.PacketizationMode())
	f.write(h245.EncodeOLCAck(&h245.OpenLogicalChannelAck{Channel: second.OLC.Channel, SessionID: h245.VideoSession, MediaChannel: polyVideo, MediaControlChannel: polyVRTCP}))

	// Its H.264 channel is accepted with our video addresses.
	h := h245.H264{Profiles: h245.H264ProfileHigh, Level: 85}
	f.write(h245.EncodeOLC(&h245.OpenLogicalChannel{Channel: 3, Forward: h245.DataType{Video: &h245.Video{H264: &h}},
		ForwardParams: &h245.ChannelParams{SessionID: h245.VideoSession, MediaControlChannel: polyVRTCP, DynamicPayloadType: 109, MediaPacketization: h245.H264Packetization(1, 109)}}))
	ack := f.expect(func(m *h245.Message) bool {
		return m.Kind == h245.Response && m.Type == h245.RespOLCAck && m.OLCAck.Channel == 3
	})
	require.Equal(t, ourVideo, ack.OLCAck.MediaChannel)
	require.Equal(t, ourVRTCP, ack.OLCAck.MediaControlChannel)

	_, err = caller.Wait(ctx)
	require.NoError(t, err)
	v := caller.Video(ctx, 5*time.Second)
	require.NotNil(t, v)
	require.True(t, v.Sends)
	require.True(t, v.Receives)
	require.Equal(t, 0, v.PacketizationMode)
	require.Equal(t, 109, v.ReceivePT)
	require.Equal(t, videoPayloadType, v.SendPT)
	require.Equal(t, polyVideo, v.Remote)
	require.Equal(t, 85, v.PeerSends.Level)

	// Flow control on our channel lowers what we may send.
	f.write(h245.EncodeFlowControl(second.OLC.Channel, 512000))
	require.Eventually(t, func() bool { return caller.Video(ctx, 0).MaxBitRate == 512000 }, 2*time.Second, 10*time.Millisecond)

	// Our fast update goes to its channel.
	caller.RequestVideoFastUpdate()
	vfu := f.expect(func(m *h245.Message) bool { return m.Kind == h245.Command && m.VideoFastUpdate })
	require.EqualValues(t, 3, vfu.Channel)

	// A second H.264 channel is refused, the call goes on.
	f.write(h245.EncodeOLC(&h245.OpenLogicalChannel{Channel: 4, Forward: h245.DataType{Video: &h245.Video{H264: &h}},
		ForwardParams: &h245.ChannelParams{SessionID: 32}}))
	rej := f.expect(func(m *h245.Message) bool { return m.Kind == h245.Response && m.Type == h245.RespOLCReject })
	require.EqualValues(t, 4, rej.OLCReject.Channel)
	select {
	case <-caller.Done():
		t.Fatal("call ended")
	default:
	}
	caller.Release(q931.CauseNormalClearing)
}
