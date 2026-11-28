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
	"context"
	"net/netip"
	"testing"
	"time"

	"github.com/pion/rtp"
	psdp "github.com/pion/sdp/v3"
	"github.com/stretchr/testify/require"

	"github.com/livekit/protocol/logger"

	"github.com/livekit/sip/pkg/h323/call"
	"github.com/livekit/sip/pkg/h323/h225"
	"github.com/livekit/sip/pkg/h323/h245"
)

func TestH323VideoConfig(t *testing.T) {
	vm := &call.VideoMedia{
		Sends: true, Receives: true,
		Remote: netip.MustParseAddrPort("192.0.2.1:2328"), RemoteRTCP: netip.MustParseAddrPort("192.0.2.1:2329"),
		SendPT: 97, ReceivePT: 109, PacketizationMode: 1,
		PeerReceive: h245.H264{Profiles: h245.H264ProfileBaseline, Level: 71, MaxFS: 3600},
		MaxBitRate:  1000000,
	}
	c := h323VideoConfig(vm)
	require.EqualValues(t, 97, c.PayloadType)
	require.EqualValues(t, 109, c.receivePT())
	require.Equal(t, "42e01f", c.Params.ProfileLevelID)
	require.Equal(t, 3600, c.Params.MaxFS)
	require.Equal(t, 1, c.Params.PacketizationMode)
	require.EqualValues(t, 1000000, c.PeerBitrate)
	require.Equal(t, psdp.DirectionSendRecv, c.PeerDirection)
	require.True(t, c.PeerSends())
	require.True(t, c.PeerReceives())

	vm.Sends = false
	require.Equal(t, psdp.DirectionSendOnly, h323VideoConfig(vm).PeerDirection, "it only sends")
	vm.Sends, vm.Receives = true, false
	require.Equal(t, psdp.DirectionRecvOnly, h323VideoConfig(vm).PeerDirection, "it only receives")
	vm.Sends = false
	require.Nil(t, h323VideoConfig(vm))
}

// TestH323VideoPorts negotiates video in H.245 between our caller and an answering endpoint,
// then runs it on two video ports: H.264 RTP flows, and a keyframe request on one side reaches
// the other as an H.245 fast update.
func TestH323VideoPorts(t *testing.T) {
	log := logger.NewTestLogger(t)
	vopts := &VideoOptions{KeyframeMinInterval: time.Millisecond}
	us := newTestPort(t, log, newTestConn(1), &MediaOptions{IP: newIP("127.0.0.1"), Video: vopts}, RoomSampleRate)
	ep := newTestPort(t, log, newTestConn(2), &MediaOptions{IP: newIP("127.0.0.1"), Video: vopts}, RoomSampleRate)
	cm := &callManager{sconf: &ServiceConfig{MediaIP: newIP("127.0.0.1")}}
	usVideo, epVideo := cm.h323LocalVideo(us), cm.h323LocalVideo(ep)
	require.NotNil(t, usVideo)
	require.NotNil(t, epVideo)

	l, err := call.Listen("127.0.0.1:0", call.Config{H245Bind: "127.0.0.1", H245Advertise: newIP("127.0.0.1")}, log)
	require.NoError(t, err)
	defer l.Close()
	calls := make(chan *call.Call, 1)
	go func() { _ = l.Serve(func(c *call.Call) { calls <- c }) }()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	caller, err := call.Dial(ctx, call.DialParams{
		Addr:          l.Addr().String(),
		Calling:       []h225.AliasAddress{h225.DialedDigits("1001")},
		Called:        []h225.AliasAddress{h225.DialedDigits("2002")},
		LocalRTP:      netip.MustParseAddrPort("127.0.0.1:42000"),
		LocalRTCP:     netip.MustParseAddrPort("127.0.0.1:42001"),
		Codecs:        []h245.Audio{{Codec: h245.G711Ulaw64k}},
		NoFastStart:   true,
		NoTunneling:   true,
		H245Bind:      "127.0.0.1",
		H245Advertise: newIP("127.0.0.1"),
		Video:         usVideo,
	})
	require.NoError(t, err)
	defer caller.Hangup()
	var answering *call.Call
	select {
	case answering = <-calls:
	case <-time.After(5 * time.Second):
		t.Fatal("no call")
	}
	go func() {
		_, _ = answering.Answer(ctx, call.AnswerParams{LocalRTP: netip.MustParseAddrPort("127.0.0.1:43000"), LocalRTCP: netip.MustParseAddrPort("127.0.0.1:43001"), Video: epVideo})
	}()
	_, err = caller.Wait(ctx)
	require.NoError(t, err)

	usConf := h323VideoConfig(caller.Video(ctx, 5*time.Second))
	epConf := h323VideoConfig(answering.Video(ctx, 5*time.Second))
	require.NotNil(t, usConf)
	require.NotNil(t, epConf)
	require.Equal(t, psdp.DirectionSendRecv, usConf.PeerDirection)
	require.EqualValues(t, h323VideoReceiveLevel, usConf.Params.Level(), "what the endpoint receives")
	require.NoError(t, us.ConfigureDirectVideo(usConf))
	require.NoError(t, ep.ConfigureDirectVideo(epConf))
	vu, ve := us.Video(), ep.Video()
	require.NotNil(t, vu)
	require.NotNil(t, ve)

	// Keyframe requests: the endpoint's video port asks over H.245 (no RTCP feedback was
	// negotiated); our side receives the fast update as a keyframe request.
	ve.SetSignalingKeyframeRequest(answering.RequestVideoFastUpdate)
	caller.OnVideoFastUpdate(vu.KeyframeRequested)
	keyframe := make(chan struct{}, 1)
	vu.OnKeyframeRequest(func() {
		select {
		case keyframe <- struct{}{}:
		default:
		}
	})

	// We send H.264 to the endpoint.
	sink := &recordingVideoWriter{}
	ve.WriteInboundVideoTo(sink)
	idr := make([]byte, 500)
	idr[0] = 0x65
	require.Eventually(t, func() bool {
		_ = vu.WriteRTP(&rtp.Header{Version: 2, SequenceNumber: 1, Timestamp: 90000, Marker: true}, idr)
		return len(sink.packets()) >= 1
	}, 3*time.Second, 50*time.Millisecond)
	require.Equal(t, idr, sink.packets()[0].Payload)

	ve.RequestKeyframe()
	select {
	case <-keyframe:
	case <-time.After(5 * time.Second):
		t.Fatal("the keyframe request did not arrive as a fast update")
	}
}
