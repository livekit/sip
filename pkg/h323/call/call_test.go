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
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/livekit/protocol/logger"

	"github.com/livekit/sip/pkg/h323/h225"
	"github.com/livekit/sip/pkg/h323/h245"
	"github.com/livekit/sip/pkg/h323/q931"
)

var (
	ourRTP     = netip.MustParseAddrPort("203.0.113.1:30000")
	ourRTCP    = netip.MustParseAddrPort("203.0.113.1:30001")
	callerRTP  = netip.MustParseAddrPort("192.168.1.9:3230")
	callerRTCP = netip.MustParseAddrPort("192.168.1.9:3231")
)

// listen starts a listener whose calls are delivered on the returned channel.
func listen(t *testing.T) (*Listener, chan *Call) {
	t.Helper()
	l, err := Listen("127.0.0.1:0", Config{
		Vendor:        h225.VendorIdentifier{ProductID: []byte("test")},
		DisplayName:   "LiveKit",
		H245Bind:      "127.0.0.1",
		H245Advertise: netip.MustParseAddr("127.0.0.1"),
	}, logger.GetLogger())
	require.NoError(t, err)
	calls := make(chan *Call, 1)
	go func() { _ = l.Serve(func(c *Call) { calls <- c }) }()
	t.Cleanup(func() { _ = l.Close() })
	return l, calls
}

func dial(t *testing.T, l *Listener, noFastStart bool, noTunneling ...bool) *Caller {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := Dial(ctx, DialParams{
		Addr:        l.Addr().String(),
		Calling:     []h225.AliasAddress{h225.DialedDigits("52798953"), h225.H323ID("Studio")},
		Called:      []h225.AliasAddress{h225.H323ID("my-test-room")},
		EndpointID:  "ep1",
		LocalRTP:    callerRTP,
		LocalRTCP:   callerRTCP,
		Codecs:      []h245.Audio{{Codec: h245.G711Ulaw64k, Frames: 20}, {Codec: h245.G722_64k, Frames: 20}},
		NoFastStart: noFastStart,
		NoTunneling: len(noTunneling) > 0 && noTunneling[0],
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.conn.Close() })
	return c
}

func next(t *testing.T, calls chan *Call) *Call {
	t.Helper()
	select {
	case c := <-calls:
		return c
	case <-time.After(5 * time.Second):
		t.Fatal("no call")
		return nil
	}
}

func waitDone(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("call did not end")
	}
}

func TestFastStartCall(t *testing.T) {
	l, calls := listen(t)
	caller := dial(t, l, false)
	c := next(t, calls)

	s := c.Setup()
	require.Equal(t, "my-test-room", s.Destination())
	require.Equal(t, "52798953", s.Calling[0].Value)
	require.Equal(t, "ep1", s.EndpointID)
	require.True(t, s.Tunneling)
	require.Len(t, s.FastStart, 4)
	require.Equal(t, caller.p.CallIdentifier, s.CallIdentifier)

	require.NoError(t, c.Proceeding())
	ctx := context.Background()
	m, err := c.Answer(ctx, AnswerParams{LocalRTP: ourRTP, LocalRTCP: ourRTCP})
	require.NoError(t, err)
	require.True(t, m.FastStart)
	require.Equal(t, h245.G722_64k, m.Codec)
	require.Equal(t, callerRTP, m.Remote)

	cm, err := caller.Wait(ctx)
	require.NoError(t, err)
	require.Equal(t, h245.G722_64k, cm.Codec)
	require.Equal(t, ourRTP, cm.Remote)

	// DTMF from the caller.
	caller.SendDigit("7")
	select {
	case d := <-c.DTMF():
		require.Equal(t, "7", d)
	case <-time.After(5 * time.Second):
		t.Fatal("no DTMF")
	}

	// The caller hangs up.
	caller.Hangup()
	waitDone(t, c.Done())
	require.True(t, c.EndReason().ByRemote)
	require.Equal(t, "remote hangup", c.EndReason().Reason)
}

func TestCodecPreference(t *testing.T) {
	l, calls := listen(t)
	caller := dial(t, l, false)
	c := next(t, calls)
	m, err := c.Answer(context.Background(), AnswerParams{LocalRTP: ourRTP, LocalRTCP: ourRTCP, Codecs: []h245.AudioCodec{h245.G711Ulaw64k}})
	require.NoError(t, err)
	require.Equal(t, h245.G711Ulaw64k, m.Codec)
	cm, err := caller.Wait(context.Background())
	require.NoError(t, err)
	require.Equal(t, h245.G711Ulaw64k, cm.Codec)
}

func TestH245Call(t *testing.T) {
	l, calls := listen(t)
	caller := dial(t, l, true)
	c := next(t, calls)
	require.Empty(t, c.Setup().FastStart)
	_, ok := c.SelectCodec(h245.Preferred)
	require.False(t, ok)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	m, err := c.Answer(ctx, AnswerParams{LocalRTP: ourRTP, LocalRTCP: ourRTCP})
	require.NoError(t, err)
	require.False(t, m.FastStart)
	require.Equal(t, h245.G711Ulaw64k, m.Codec, "the caller's channel decides")
	require.Equal(t, callerRTP, m.Remote)

	cm, err := caller.Wait(ctx)
	require.NoError(t, err)
	require.Equal(t, ourRTP, cm.Remote)

	// We hang up: the caller gets ReleaseComplete with normal clearing.
	c.Hangup()
	waitDone(t, caller.Done())
	require.EqualValues(t, q931.CauseNormalClearing, caller.Cause())
	waitDone(t, c.Done())
	require.False(t, c.EndReason().ByRemote)
}

func TestReject(t *testing.T) {
	l, calls := listen(t)
	caller := dial(t, l, false)
	c := next(t, calls)
	c.Reject(h225.RCSecurityDenied, q931.CauseCallRejected)
	waitDone(t, caller.Done())
	require.EqualValues(t, q931.CauseCallRejected, caller.Cause())
	_, err := caller.Wait(context.Background())
	require.Error(t, err)
}

func TestStatusEnquiry(t *testing.T) {
	l, calls := listen(t)
	caller := dial(t, l, false)
	c := next(t, calls)
	_, err := c.Answer(context.Background(), AnswerParams{LocalRTP: ourRTP, LocalRTCP: ourRTCP})
	require.NoError(t, err)
	_, err = caller.Wait(context.Background())
	require.NoError(t, err)

	// StatusEnquiry: the answer is read by the caller's reader, which ignores it; the call
	// stays up.
	require.NoError(t, caller.send(q931.StatusEnquiry, &h225.UserInformation{Body: h225.BodyStatusInquiry, Status: &h225.Status{CallIdentifier: caller.p.CallIdentifier}}, nil))
	time.Sleep(100 * time.Millisecond)
	select {
	case <-c.Done():
		t.Fatal("call ended")
	default:
	}
}

func TestConnectionLost(t *testing.T) {
	l, calls := listen(t)
	caller := dial(t, l, false)
	c := next(t, calls)
	_ = caller.conn.Close()
	waitDone(t, c.Done())
	require.Equal(t, "connection lost", c.EndReason().Reason)
}

func TestGarbage(t *testing.T) {
	l, calls := listen(t)
	for _, b := range [][]byte{{1, 2, 3, 4, 5, 6}, {3, 0, 0, 9, 8, 2, 0, 1, 7}} {
		conn, err := net.Dial("tcp", l.Addr().String())
		require.NoError(t, err)
		_, _ = conn.Write(b)
		_ = conn.Close()
	}
	select {
	case <-calls:
		t.Fatal("garbage made a call")
	case <-time.After(200 * time.Millisecond):
	}
}

// TestSeparateH245 is what a Poly Studio X30 does: no fast start, no tunnelling, no H.245
// address in its Setup. We give ours in the Connect and it connects to it.
func TestSeparateH245(t *testing.T) {
	l, calls := listen(t)
	caller := dial(t, l, true, true)
	c := next(t, calls)
	require.False(t, c.Setup().Tunneling)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	m, err := c.Answer(ctx, AnswerParams{LocalRTP: ourRTP, LocalRTCP: ourRTCP})
	require.NoError(t, err)
	require.False(t, m.FastStart)
	require.Equal(t, h245.G711Ulaw64k, m.Codec)
	require.Equal(t, callerRTP, m.Remote)
	cm, err := caller.Wait(ctx)
	require.NoError(t, err)
	require.Equal(t, ourRTP, cm.Remote)

	// DTMF over the H.245 connection.
	caller.SendDigit("#")
	select {
	case d := <-c.DTMF():
		require.Equal(t, "#", d)
	case <-time.After(5 * time.Second):
		t.Fatal("no DTMF")
	}

	// We hang up: EndSession on H.245, ReleaseComplete on the signalling connection.
	c.Hangup()
	waitDone(t, caller.Done())
	require.EqualValues(t, q931.CauseNormalClearing, caller.Cause())
	waitDone(t, c.Done())
}

func TestSeparateH245RemoteHangup(t *testing.T) {
	l, calls := listen(t)
	caller := dial(t, l, true, true)
	c := next(t, calls)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := c.Answer(ctx, AnswerParams{LocalRTP: ourRTP, LocalRTCP: ourRTCP})
	require.NoError(t, err)
	caller.Hangup()
	waitDone(t, c.Done())
	require.True(t, c.EndReason().ByRemote)
}
