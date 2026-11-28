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
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/rtp"
	"github.com/stretchr/testify/require"

	msdk "github.com/livekit/media-sdk"
	"github.com/livekit/protocol/logger"
	"github.com/livekit/protocol/rpc"

	"github.com/livekit/sip/pkg/h323/call"
	"github.com/livekit/sip/pkg/h323/h225"
	"github.com/livekit/sip/pkg/h323/h245"
	"github.com/livekit/sip/pkg/h323/q931"
)

// fakeDirectory is a gatekeeper where ep1 (extension 1001) is registered, when registered.
type fakeDirectory struct {
	registered bool
	reach      func(ctx context.Context, endpointID string, callID h225.GUID) (net.Conn, error)
	signal     netip.AddrPort
}

func (d *fakeDirectory) CallerOf(_ context.Context, _ netip.Addr, _ h225.GUID, endpointID string) (H323Caller, bool) {
	return H323Caller{EndpointID: endpointID, Extension: "1001"}, d.registered && endpointID == "ep1"
}

func (d *fakeDirectory) Reach(ctx context.Context, endpointID string, callID h225.GUID) (net.Conn, error) {
	if d.reach == nil {
		return nil, net.ErrClosed
	}
	return d.reach(ctx, endpointID, callID)
}

func (d *fakeDirectory) CallSignalAddress() netip.AddrPort { return d.signal }

func TestH323Codecs(t *testing.T) {
	require.Equal(t, []h245.AudioCodec{h245.G722_64k, h245.G711Ulaw64k, h245.G711Alaw64k}, h323AllowedCodecs(defaultCodecs))
	local, remote := netip.MustParseAddrPort("10.0.0.1:20000"), netip.MustParseAddrPort("10.0.0.2:3230")
	for codec, want := range map[h245.AudioCodec]byte{h245.G722_64k: 9, h245.G711Ulaw64k: 0, h245.G711Alaw64k: 8} {
		mc, err := h323MediaConfig(defaultCodecs, codec, local, remote)
		require.NoError(t, err, codec.String())
		require.Equal(t, want, mc.Audio.Type)
		require.NotNil(t, mc.Audio.Codec)
		require.NotNil(t, mc.Audio.DTMF)
		require.EqualValues(t, h323TelephoneEventPT, mc.Audio.DTMF.Type)
		require.Equal(t, remote, mc.Remote)
	}
	_, err := h323MediaConfig(defaultCodecs, h245.AudioOther, local, remote)
	require.Error(t, err)
}

// recordingRoom counts the audio the call publishes into the room.
type recordingRoom struct {
	RoomInterface
	samples *atomic.Int64
}

func (r *recordingRoom) GetInboundAudioWriter() (msdk.PCM16Writer, error) {
	return msdk.NewFuncWriteCloser(RoomSampleRate, func(s msdk.PCM16Sample) error {
		r.samples.Add(int64(len(s)))
		return nil
	}), nil
}

type h323Test struct {
	h        *testSIPHarness
	l        *call.Listener
	dir      *fakeDirectory
	samples  atomic.Int64
	mu       sync.Mutex
	dispatch []*rpc.SIPCall
	ended    chan string
	rooms    chan RoomInterface
}

func newH323Test(t *testing.T, registered bool, setup ...func(tt *h323Test)) *h323Test {
	tt := &h323Test{ended: make(chan string, 4), rooms: make(chan RoomInterface, 8), dir: &fakeDirectory{registered: registered}}
	tt.h = NewTestSIP(t, TestSIPConfig{
		GetRoom: func(log logger.Logger, st *RoomStats) RoomInterface {
			r := &recordingRoom{RoomInterface: newTestRoomWithConfig(log, st, nil), samples: &tt.samples}
			tt.rooms <- r
			return r
		},
		Handler: &TestHandler{
			DispatchCallFunc: func(ctx context.Context, info *CallInfo) CallDispatch {
				tt.mu.Lock()
				tt.dispatch = append(tt.dispatch, info.Call)
				tt.mu.Unlock()
				return CallDispatch{
					Result: DispatchAccept,
					Room: RoomConfig{
						RoomName:    info.Call.To.User,
						Participant: ParticipantConfig{Identity: "h323_" + info.Call.From.User},
					},
				}
			},
			OnSessionEndFunc: func(ctx context.Context, id *CallIdentifier, state *CallState, reason string) {
				tt.ended <- reason
			},
		},
	})
	l, err := call.Listen("127.0.0.1:0", call.Config{DisplayName: "LiveKit", H245Bind: "127.0.0.1", H245Advertise: netip.MustParseAddr("127.0.0.1")}, logger.GetLogger())
	require.NoError(t, err)
	tt.l = l
	for _, fn := range setup {
		fn(tt)
	}
	go func() {
		_ = tt.h.manager.ServeH323(l, tt.dir)
	}()
	require.Eventually(t, func() bool { return tt.h.manager.h323Env() != nil }, time.Second, time.Millisecond)
	t.Cleanup(func() { _ = l.Close() })
	return tt
}

func (tt *h323Test) dial(t *testing.T, rtpAddr netip.AddrPort, polyStyle ...bool) *call.Caller {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := call.Dial(ctx, call.DialParams{
		Addr:       tt.l.Addr().String(),
		Calling:    []h225.AliasAddress{h225.DialedDigits("1001")},
		Called:     []h225.AliasAddress{h225.H323ID("my-test-room")},
		EndpointID: "ep1",
		LocalRTP:   rtpAddr,
		LocalRTCP:  netip.AddrPortFrom(rtpAddr.Addr(), rtpAddr.Port()+1),
		Codecs:     []h245.Audio{{Codec: h245.G711Ulaw64k, Frames: 20}},
		// A Poly: no fast start, H.245 on its own connection.
		NoFastStart: len(polyStyle) > 0 && polyStyle[0],
		NoTunneling: len(polyStyle) > 0 && polyStyle[0],
	})
	require.NoError(t, err)
	t.Cleanup(c.Hangup)
	return c
}

func TestH323CallIntoRoom(t *testing.T) {
	tt := newH323Test(t, true)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// The caller's RTP socket.
	udp, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero})
	require.NoError(t, err)
	defer udp.Close()
	mediaIP := tt.h.manager.sconf.MediaIP
	rtpAddr := netip.AddrPortFrom(mediaIP, uint16(udp.LocalAddr().(*net.UDPAddr).Port))

	caller := tt.dial(t, rtpAddr)
	m, err := caller.Wait(ctx)
	require.NoError(t, err)
	require.True(t, m.FastStart)
	require.Equal(t, h245.G711Ulaw64k, m.Codec)
	require.Equal(t, mediaIP, m.Remote.Addr(), "we advertise the media IP")

	tt.mu.Lock()
	require.Len(t, tt.dispatch, 1)
	d := tt.dispatch[0]
	tt.mu.Unlock()
	require.Equal(t, "1001", d.From.User)
	require.Equal(t, "my-test-room", d.To.User)
	require.Equal(t, 1, tt.h.manager.ActiveCalls().Inbound)

	// Caller → room: PCMU packets are decoded and published.
	payload := make([]byte, 160)
	for i := range payload {
		payload[i] = 0xff // µ-law silence
	}
	for i := range 25 {
		pkt := &rtp.Packet{Header: rtp.Header{Version: 2, PayloadType: 0, SequenceNumber: uint16(i), Timestamp: uint32(160 * i), SSRC: 1234}, Payload: payload}
		b, err := pkt.Marshal()
		require.NoError(t, err)
		_, err = udp.WriteToUDPAddrPort(b, m.Remote)
		require.NoError(t, err)
		time.Sleep(20 * time.Millisecond)
	}
	require.Eventually(t, func() bool { return tt.samples.Load() > 0 }, 3*time.Second, 50*time.Millisecond, "audio reaches the room")

	// Room → caller: audio played into the room comes back as PCMU RTP.
	room := <-tt.rooms
	track := room.NewTrack()
	require.NotNil(t, track)
	go func() {
		frame := make(msdk.PCM16Sample, track.SampleRate()/50)
		for i := range frame {
			frame[i] = int16(1000 * (i % 2))
		}
		for range 50 {
			_ = track.WriteSample(frame)
			time.Sleep(20 * time.Millisecond)
		}
	}()
	buf := make([]byte, 1500)
	require.NoError(t, udp.SetReadDeadline(time.Now().Add(3*time.Second)))
	n, _, err := udp.ReadFromUDPAddrPort(buf)
	require.NoError(t, err, "RTP from the room reaches the caller")
	var got rtp.Packet
	require.NoError(t, got.Unmarshal(buf[:n]))
	require.EqualValues(t, 0, got.PayloadType)

	// The caller hangs up: the call ends and is no longer active.
	caller.Hangup()
	select {
	case <-tt.ended:
	case <-time.After(5 * time.Second):
		t.Fatal("session did not end")
	}
	require.Eventually(t, func() bool { return tt.h.manager.ActiveCalls().Inbound == 0 }, 2*time.Second, 20*time.Millisecond)
}

func TestH323RoomEndsCall(t *testing.T) {
	tt := newH323Test(t, true)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	caller := tt.dial(t, netip.MustParseAddrPort("127.0.0.1:40000"))
	_, err := caller.Wait(ctx)
	require.NoError(t, err)
	room := (<-tt.rooms).(*recordingRoom)
	room.RoomInterface.(*testRoom).simulateRoomClosed(0)
	select {
	case <-caller.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("caller not hung up")
	}
	require.EqualValues(t, q931.CauseNormalClearing, caller.Cause())
}

func TestH323UnregisteredCaller(t *testing.T) {
	tt := newH323Test(t, false)
	caller := tt.dial(t, netip.MustParseAddrPort("127.0.0.1:40000"))
	select {
	case <-caller.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("call not refused")
	}
	require.EqualValues(t, q931.CauseCallRejected, caller.Cause())
	tt.mu.Lock()
	defer tt.mu.Unlock()
	require.Empty(t, tt.dispatch, "never dispatched")
}

func TestH323PolyStyleCall(t *testing.T) {
	tt := newH323Test(t, true)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	udp, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero})
	require.NoError(t, err)
	defer udp.Close()
	mediaIP := tt.h.manager.sconf.MediaIP
	caller := tt.dial(t, netip.AddrPortFrom(mediaIP, uint16(udp.LocalAddr().(*net.UDPAddr).Port)), true)
	m, err := caller.Wait(ctx)
	require.NoError(t, err)
	require.False(t, m.FastStart)
	require.Equal(t, mediaIP, m.Remote.Addr())

	// Room → caller audio.
	room := <-tt.rooms
	track := room.NewTrack()
	require.NotNil(t, track)
	go func() {
		frame := make(msdk.PCM16Sample, track.SampleRate()/50)
		for range 50 {
			_ = track.WriteSample(frame)
			time.Sleep(20 * time.Millisecond)
		}
	}()
	buf := make([]byte, 1500)
	require.NoError(t, udp.SetReadDeadline(time.Now().Add(3*time.Second)))
	_, _, err = udp.ReadFromUDPAddrPort(buf)
	require.NoError(t, err, "RTP from the room reaches the caller")

	caller.Hangup()
	select {
	case <-tt.ended:
	case <-time.After(5 * time.Second):
		t.Fatal("session did not end")
	}
}
