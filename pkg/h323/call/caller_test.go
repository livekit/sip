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
	polyRTP  = netip.MustParseAddrPort("192.168.1.20:2326")
	polyRTCP = netip.MustParseAddrPort("192.168.1.20:2327")
)

// production are the parameters of our calls to endpoints.
func production(conn net.Conn, addr string) DialParams {
	return DialParams{
		Addr:          addr,
		Conn:          conn,
		Calling:       []h225.AliasAddress{h225.DialedDigits("55555")},
		DisplayName:   "Alice",
		Called:        []h225.AliasAddress{h225.DialedDigits("52798953")},
		LocalRTP:      ourRTP,
		LocalRTCP:     ourRTCP,
		Codecs:        []h245.Audio{{Codec: h245.G722_64k}, {Codec: h245.G711Ulaw64k}, {Codec: h245.G711Alaw64k}},
		NoFastStart:   true,
		NoTunneling:   true,
		H245Bind:      "127.0.0.1",
		H245Advertise: netip.MustParseAddr("127.0.0.1"),
		Log:           logger.GetLogger(),
	}
}

// fakeCallee is an endpoint answering our call the way a Poly does: separate H.245, which it
// connects to the address we give.
type fakeCallee struct {
	t    *testing.T
	conn net.Conn
	ref  uint16
	// opens is the codec of the channel it opens; caps what it announces.
	opens h245.AudioCodec
	caps  []h245.Audio
	setup *h225.Setup
	q931  *q931.Message
	h245  net.Conn
	got   chan *h245.Message
}

func newFakeCallee(t *testing.T, conn net.Conn) *fakeCallee {
	f := &fakeCallee{t: t, conn: conn, opens: h245.G722_64k, got: make(chan *h245.Message, 32),
		caps: []h245.Audio{{Codec: h245.G722_64k, Frames: 20}, {Codec: h245.G711Ulaw64k, Frames: 20}}}
	t.Cleanup(func() { _ = conn.Close() })
	return f
}

func (f *fakeCallee) readMsg() (*q931.Message, *h225.UserInformation) {
	f.t.Helper()
	_ = f.conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	pkt, err := q931.ReadTPKT(f.conn)
	require.NoError(f.t, err)
	m, err := q931.Decode(pkt)
	require.NoError(f.t, err)
	ui, err := h225.DecodeUserInformation(m.UserUser)
	require.NoError(f.t, err)
	return m, ui
}

func (f *fakeCallee) readSetup() {
	m, ui := f.readMsg()
	require.Equal(f.t, q931.Setup, m.Type)
	f.q931, f.setup, f.ref = m, ui.Setup, m.CallRef
}

func (f *fakeCallee) send(t q931.MessageType, ui *h225.UserInformation, prepare func(*q931.Message)) {
	f.t.Helper()
	m := &q931.Message{Type: t, CallRef: f.ref, FromDestination: true}
	enc, err := ui.Encode()
	require.NoError(f.t, err)
	m.UserUser = enc
	if prepare != nil {
		prepare(m)
	}
	require.NoError(f.t, q931.WriteTPKT(f.conn, m.Encode()))
}

func (f *fakeCallee) answer(b h225.Body, h245Addr netip.AddrPort) {
	f.t.Helper()
	t := map[h225.Body]q931.MessageType{h225.BodyCallProceeding: q931.CallProceeding, h225.BodyAlerting: q931.Alerting, h225.BodyConnect: q931.Connect}[b]
	a := &h225.Answer{CallIdentifier: f.setup.CallIdentifier, ConferenceID: f.setup.ConferenceID, DestinationInfo: h225.EndpointType{Terminal: true}}
	if h245Addr.IsValid() {
		a.H245Address = h225.NewTransportAddress(h245Addr)
	}
	f.send(t, &h225.UserInformation{Body: b, Answer: a}, nil)
}

// connectH245 connects to addr and runs H.245 as the called endpoint.
func (f *fakeCallee) connectH245(addr netip.AddrPort) {
	f.t.Helper()
	conn, err := net.Dial("tcp", addr.String())
	require.NoError(f.t, err)
	f.t.Cleanup(func() { _ = conn.Close() })
	f.h245 = conn
	f.write(h245.EncodeTCS(&h245.TerminalCapabilitySet{SeqNum: 1, Audio: f.caps}),
		h245.EncodeMSD(h245.MasterSlaveDetermination{TerminalType: h245.TerminalTypeTerminal, StatusDeterminationNumber: 77}))
	go func() {
		opened := false
		for {
			pkt, err := q931.ReadH245(conn)
			if err != nil {
				return
			}
			ms, _ := h245.Decode(pkt)
			for _, m := range ms {
				f.got <- m
				switch {
				case m.Kind == h245.Request && m.Type == h245.ReqTCS:
					f.write(h245.EncodeTCSAck(m.TCS.SeqNum))
				case m.Kind == h245.Request && m.Type == h245.ReqMSD:
					f.write(h245.EncodeMSDAck(false))
				case m.Kind == h245.Request && m.Type == h245.ReqOLC:
					f.write(h245.EncodeOLCAck(&h245.OpenLogicalChannelAck{Channel: m.OLC.Channel, SessionID: h245.AudioSession, MediaChannel: polyRTP, MediaControlChannel: polyRTCP}))
				}
				if !opened && m.Kind == h245.Response && m.Type == h245.RespMSDAck {
					opened = true
					a := h245.Audio{Codec: f.opens, Frames: 20}
					f.write(h245.EncodeOLC(&h245.OpenLogicalChannel{Channel: 1, Forward: h245.DataType{Audio: &a},
						ForwardParams: &h245.ChannelParams{SessionID: h245.AudioSession, MediaControlChannel: polyRTCP}}))
				}
			}
		}
	}()
}

func (f *fakeCallee) write(pdus ...[]byte) {
	for _, p := range pdus {
		_ = q931.WriteTPKT(f.h245, p)
	}
}

// expect waits for an H.245 message from us.
func (f *fakeCallee) expect(match func(*h245.Message) bool) *h245.Message {
	f.t.Helper()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case m := <-f.got:
			if match(m) {
				return m
			}
		case <-timeout:
			f.t.Fatal("expected H.245 message not received")
			return nil
		}
	}
}

func waitCh(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatal(what)
	}
}

// listenTCP returns a listener and the channel of its first connection.
func listenTCP(t *testing.T) (net.Listener, chan net.Conn) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	conns := make(chan net.Conn, 1)
	go func() {
		if c, err := ln.Accept(); err == nil {
			conns <- c
		}
	}()
	return ln, conns
}

func TestCallerPolyStyle(t *testing.T) {
	ln, conns := listenTCP(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	caller, err := Dial(ctx, production(nil, ln.Addr().String()))
	require.NoError(t, err)
	defer caller.Hangup()
	f := newFakeCallee(t, <-conns)
	f.readSetup()

	// What we ask for: no fast start, no tunnelling, our H.245 address, caller and display.
	require.Empty(t, f.setup.FastStart)
	require.True(t, f.setup.H245Address.IsValid())
	require.Equal(t, "52798953", f.setup.DestinationAddress[0].Value)
	require.Equal(t, "55555", f.setup.SourceAddress[0].Value)
	require.Equal(t, "Alice", f.q931.Display())
	require.Equal(t, "52798953", f.q931.PartyNumber(q931.IECalledParty))
	require.Equal(t, caller.CallIdentifier(), f.setup.CallIdentifier)

	f.answer(h225.BodyCallProceeding, netip.AddrPort{})
	waitCh(t, caller.Proceeding(), "no proceeding")
	f.answer(h225.BodyAlerting, netip.AddrPort{})
	waitCh(t, caller.Alerting(), "no alerting")

	// It connects to our H.245 address while ringing; we open G.722, as it does.
	f.connectH245(f.setup.H245Address.AddrPort)
	olc := f.expect(func(m *h245.Message) bool { return m.Kind == h245.Request && m.Type == h245.ReqOLC })
	require.Equal(t, h245.G722_64k, olc.OLC.Forward.Audio.Codec)

	select {
	case <-caller.Connected():
		t.Fatal("connected before Connect")
	case <-time.After(50 * time.Millisecond):
	}
	f.answer(h225.BodyConnect, netip.AddrPort{})
	m, err := caller.Wait(ctx)
	require.NoError(t, err)
	require.Equal(t, h245.G722_64k, m.Codec)
	require.Equal(t, polyRTP, m.Remote)

	// DTMF both ways over H.245.
	f.write(h245.EncodeUserInput("5"))
	select {
	case d := <-caller.DTMF():
		require.Equal(t, "5", d)
	case <-time.After(5 * time.Second):
		t.Fatal("no DTMF")
	}
	caller.SendDigit("9")
	ui := f.expect(func(m *h245.Message) bool { return m.Kind == h245.Indication && m.Type == h245.IndUserInput })
	require.Equal(t, "9", ui.UserInput)

	// The endpoint hangs up without a cause: the reason is mapped.
	f.send(q931.ReleaseComplete, &h225.UserInformation{Body: h225.BodyReleaseComplete, ReleaseComplete: &h225.ReleaseComplete{Reason: h225.RCInConf}}, nil)
	waitCh(t, caller.Done(), "call did not end")
	require.True(t, caller.EndReason().ByRemote)
	require.EqualValues(t, 17, caller.Cause())
}

// The endpoint gives a private H.245 address (behind NAT) and opens another codec than ours.
func TestCallerStartH245AndCodecSwitch(t *testing.T) {
	ln, conns := listenTCP(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	caller, err := Dial(ctx, production(nil, ln.Addr().String()))
	require.NoError(t, err)
	f := newFakeCallee(t, <-conns)
	f.opens = h245.G711Ulaw64k
	f.readSetup()

	f.answer(h225.BodyAlerting, netip.MustParseAddrPort("10.9.8.7:5000"))
	m, ui := f.readMsg()
	require.Equal(t, q931.Facility, m.Type)
	require.Equal(t, h225.FacilityStartH245, ui.Facility.Reason)
	require.Equal(t, f.setup.H245Address, ui.Facility.H245Address)

	f.connectH245(ui.Facility.H245Address.AddrPort)
	f.answer(h225.BodyConnect, netip.AddrPort{})
	// We opened G.722 (first of ours it receives), then it opened G.711: ours is reopened.
	first := f.expect(func(m *h245.Message) bool { return m.Kind == h245.Request && m.Type == h245.ReqOLC })
	require.Equal(t, h245.G722_64k, first.OLC.Forward.Audio.Codec)
	f.expect(func(m *h245.Message) bool {
		return m.Kind == h245.Request && m.Type == h245.ReqCLC && m.Channel == first.OLC.Channel
	})
	second := f.expect(func(m *h245.Message) bool { return m.Kind == h245.Request && m.Type == h245.ReqOLC })
	require.Equal(t, h245.G711Ulaw64k, second.OLC.Forward.Audio.Codec)
	media, err := caller.Wait(ctx)
	require.NoError(t, err)
	require.Equal(t, h245.G711Ulaw64k, media.Codec)

	// We hang up: EndSession on H.245, ReleaseComplete with our cause.
	caller.Release(q931.CauseNormalClearing)
	f.expect(func(m *h245.Message) bool { return m.Kind == h245.Command && m.EndSession })
	m, _ = f.readMsg()
	require.Equal(t, q931.ReleaseComplete, m.Type)
	cause, _ := m.Cause()
	require.EqualValues(t, q931.CauseNormalClearing, cause)
}

func TestCallerCancelAndBusy(t *testing.T) {
	// We release a ringing call (SIP CANCEL).
	ln, conns := listenTCP(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	caller, err := Dial(ctx, production(nil, ln.Addr().String()))
	require.NoError(t, err)
	f := newFakeCallee(t, <-conns)
	f.readSetup()
	f.answer(h225.BodyAlerting, netip.AddrPort{})
	waitCh(t, caller.Alerting(), "no alerting")
	caller.Release(q931.CauseNormalClearing)
	m, _ := f.readMsg()
	require.Equal(t, q931.ReleaseComplete, m.Type)
	_, err = caller.Wait(ctx)
	require.ErrorIs(t, err, ErrEnded)

	// The endpoint is busy.
	ln, conns = listenTCP(t)
	caller, err = Dial(ctx, production(nil, ln.Addr().String()))
	require.NoError(t, err)
	f = newFakeCallee(t, <-conns)
	f.readSetup()
	f.send(q931.ReleaseComplete, &h225.UserInformation{Body: h225.BodyReleaseComplete, ReleaseComplete: &h225.ReleaseComplete{Reason: -1}}, func(m *q931.Message) {
		m.SetCause(q931.CauseUserBusy)
	})
	_, err = caller.Wait(ctx)
	require.ErrorIs(t, err, ErrEnded)
	require.EqualValues(t, q931.CauseUserBusy, caller.Cause())
}

// TestCallerH46018 places a call on the connection an endpoint behind NAT opened to our
// listener (announced with a Facility), to our own answering side.
func TestCallerH46018(t *testing.T) {
	l, calls := listen(t)
	callID := NewCallIdentifier()
	handed := make(chan net.Conn, 1)
	l.OnFacility(func(id h225.GUID, conn net.Conn) bool {
		if id != callID {
			return false
		}
		handed <- conn
		return true
	})

	// The endpoint: it connects to us, names the call, then answers our Setup.
	answered := make(chan *Media, 1)
	go func() {
		conn, err := net.Dial("tcp", l.Addr().String())
		if err != nil {
			return
		}
		ui := &h225.UserInformation{Body: h225.BodyFacility, Facility: &h225.Facility{Reason: h225.FacilityUndefinedReason, CallIdentifier: callID}}
		enc, _ := ui.Encode()
		_ = q931.WriteTPKT(conn, (&q931.Message{Type: q931.Facility, UserUser: enc}).Encode())
		c, err := Accept(conn, Config{H245Bind: "127.0.0.1", H245Advertise: netip.MustParseAddr("127.0.0.1")}, logger.GetLogger())
		if err != nil {
			return
		}
		_ = c.Alerting()
		m, err := c.Answer(context.Background(), AnswerParams{LocalRTP: polyRTP, LocalRTCP: polyRTCP})
		if err == nil {
			answered <- m
		}
		<-c.Done()
	}()

	var conn net.Conn
	select {
	case conn = <-handed:
	case <-time.After(5 * time.Second):
		t.Fatal("no hand-off")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	p := production(conn, "")
	p.CallIdentifier = callID
	caller, err := Dial(ctx, p)
	require.NoError(t, err)
	waitCh(t, caller.Alerting(), "no alerting")
	m, err := caller.Wait(ctx)
	require.NoError(t, err)
	require.Equal(t, h245.G722_64k, m.Codec)
	require.Equal(t, polyRTP, m.Remote)
	select {
	case am := <-answered:
		require.Equal(t, h245.G722_64k, am.Codec)
		require.Equal(t, ourRTP, am.Remote)
	case <-time.After(5 * time.Second):
		t.Fatal("not answered")
	}
	caller.Hangup()
	select {
	case <-calls:
		t.Fatal("the hand-off became an incoming call")
	default:
	}

	// A Facility for no pending call closes the connection.
	stray, err := net.Dial("tcp", l.Addr().String())
	require.NoError(t, err)
	ui := &h225.UserInformation{Body: h225.BodyFacility, Facility: &h225.Facility{Reason: h225.FacilityUndefinedReason, CallIdentifier: h225.GUID{1}}}
	enc, _ := ui.Encode()
	require.NoError(t, q931.WriteTPKT(stray, (&q931.Message{Type: q931.Facility, UserUser: enc}).Encode()))
	_ = stray.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, err = q931.ReadTPKT(stray)
	require.Error(t, err)
}

func TestRoutable(t *testing.T) {
	remote := netip.MustParseAddr("198.51.100.7")
	require.True(t, routable(remote, remote))
	require.True(t, routable(netip.MustParseAddr("203.0.113.9"), remote))
	require.False(t, routable(netip.MustParseAddr("192.168.1.20"), remote))
	require.True(t, routable(netip.MustParseAddr("192.168.1.20"), netip.MustParseAddr("192.168.1.20")))
	require.False(t, routable(netip.MustParseAddr("0.0.0.0"), remote))
}
