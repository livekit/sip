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

package gatekeeper

import (
	"context"
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/livekit/sip/pkg/h323/h225"
)

var polyFeatures = &h225.FeatureSet{Supported: []h225.GenericData{
	{ID: h225.GenericIdentifier{Standard: h225.FeatureH4609}},
	{ID: h225.GenericIdentifier{Standard: h225.FeatureH46018}},
}}

func TestH46018Registration(t *testing.T) {
	g := newTestGK(t, nil)
	ctx := context.Background()
	nat := "198.51.100.7:40000" // the RRQ comes through NAT; the endpoint declares 10.0.0.5

	m := rrq(1, h225.DialedDigits("1001"))
	m.TimeToLive = 300
	m.FeatureSet = polyFeatures
	rcf := rcfOf(t, g.send(t, m, nat))
	assert.True(t, rcf.FeatureSet.Has(h225.FeatureH46018))
	assert.EqualValues(t, 20, rcf.TimeToLive)
	ep, err := g.EndpointOf(ctx, rcf.EndpointID)
	require.NoError(t, err)
	assert.True(t, ep.H46018)
	assert.True(t, ep.NATed)
	assert.Equal(t, nat, ep.Source)

	// Keepalives keep the short TTL, and record where they come from now.
	ka := keepAlive(2, rcf.EndpointID)
	ka.TimeToLive = 300
	rcf = rcfOf(t, g.send(t, ka, "198.51.100.7:40002"))
	assert.EqualValues(t, 20, rcf.TimeToLive)
	ep, _ = g.EndpointOf(ctx, rcf.EndpointID)
	assert.Equal(t, "198.51.100.7:40002", ep.Source)
	assert.True(t, ep.H46018)

	// Without H.460.18: the NAT cap only, no featureSet.
	m = rrq(3, h225.DialedDigits("1002"))
	m.TimeToLive = 300
	rcf = rcfOf(t, g.send(t, m, "198.51.100.8:40000"))
	assert.Nil(t, rcf.FeatureSet)
	assert.EqualValues(t, 120, rcf.TimeToLive)

	// With H.460.18 on a public address: enabled, without the NAT cap.
	m = rrq(4, h225.DialedDigits("1003"))
	m.TimeToLive = 300
	m.FeatureSet = polyFeatures
	rcf = rcfOf(t, g.send(t, m, device+":1719"))
	assert.True(t, rcf.FeatureSet.Has(h225.FeatureH46018))
	assert.EqualValues(t, 300, rcf.TimeToLive)
}

// startGK starts a gatekeeper on the loopback interface.
func startGK(t *testing.T) *testGK {
	t.Helper()
	g := newTestGK(t, nil)
	g.conf.RASPort = 0
	require.NoError(t, g.Start(netip.MustParseAddr("127.0.0.1"), netip.MustParseAddr("127.0.0.1")))
	t.Cleanup(g.Stop)
	return g
}

// fakeEndpoint is an H.323 endpoint's RAS socket.
type fakeEndpoint struct {
	t    *testing.T
	conn *net.UDPConn
	gk   *net.UDPAddr
}

func newFakeEndpoint(t *testing.T, g *testGK) *fakeEndpoint {
	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return &fakeEndpoint{t: t, conn: conn, gk: net.UDPAddrFromAddrPort(g.LocalAddr())}
}

func (e *fakeEndpoint) send(m h225.Message) {
	raw, err := h225.Encode(m)
	require.NoError(e.t, err)
	_, err = e.conn.WriteToUDP(raw, e.gk)
	require.NoError(e.t, err)
}

func (e *fakeEndpoint) read(timeout time.Duration) h225.Message {
	_ = e.conn.SetReadDeadline(time.Now().Add(timeout))
	buf := make([]byte, 4096)
	n, err := e.conn.Read(buf)
	if err != nil {
		return nil
	}
	m, err := h225.Decode(buf[:n])
	require.NoError(e.t, err)
	return m
}

// register registers the endpoint, declaring a private RAS address (behind NAT).
func (e *fakeEndpoint) register(ext string, features *h225.FeatureSet, callSignal string) *h225.RegistrationConfirm {
	m := rrq(1, h225.DialedDigits(ext))
	m.FeatureSet = features
	m.CallSignalAddress = []h225.TransportAddress{addr(callSignal)}
	e.send(m)
	return rcfOf(e.t, e.read(2*time.Second))
}

func TestReachH46018(t *testing.T) {
	g := startGK(t)
	ep := newFakeEndpoint(t, g)
	rcf := ep.register("1001", polyFeatures, "10.0.0.5:1720")
	require.True(t, rcf.FeatureSet.Has(h225.FeatureH46018))

	// What our call listener accepts: the endpoint's connection to us.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()

	callID := h225.GUID{0xca, 0x11}
	type result struct {
		conn net.Conn
		err  error
	}
	done := make(chan result, 1)
	go func() {
		c, err := g.Reach(context.Background(), rcf.EndpointID, callID)
		done <- result{c, err}
	}()

	// The SCI announces the call; it is retransmitted until answered.
	sci, ok := ep.read(2 * time.Second).(*h225.ServiceControlIndication)
	require.True(t, ok)
	ici, ok := sci.IncomingCall()
	require.True(t, ok)
	assert.Equal(t, callID, ici.CallID)
	assert.Equal(t, g.CallSignalAddress(), ici.CallSignallingAddress.AddrPort)
	ep.send(&h225.ServiceControlResponse{RequestSeqNum: sci.RequestSeqNum, Result: 0})

	// The endpoint connects; the listener hands the connection over by call identifier.
	client, err := net.Dial("tcp", ln.Addr().String())
	require.NoError(t, err)
	defer client.Close()
	server, err := ln.Accept()
	require.NoError(t, err)
	assert.False(t, g.OnFacility(h225.GUID{1}, server), "another call")
	require.True(t, g.OnFacility(callID, server))
	r := <-done
	require.NoError(t, r.err)
	assert.Equal(t, server, r.conn)
	assert.False(t, g.OnFacility(callID, server), "only once")

	// The endpoint may answer that call, and only that one.
	answer := arq(5, rcf.EndpointID, callID)
	answer.AnswerCall = true
	ep.send(answer)
	_, ok = ep.read(2 * time.Second).(*h225.AdmissionConfirm)
	assert.True(t, ok)
	answer = arq(6, rcf.EndpointID, h225.GUID{2})
	answer.AnswerCall = true
	ep.send(answer)
	_, ok = ep.read(2 * time.Second).(*h225.AdmissionReject)
	assert.True(t, ok)
}

func TestReachH46018Unanswered(t *testing.T) {
	defer func(i, c time.Duration) { sciInterval, reachConnectTimeout = i, c }(sciInterval, reachConnectTimeout)
	sciInterval, reachConnectTimeout = 50*time.Millisecond, 100*time.Millisecond

	g := startGK(t)
	ep := newFakeEndpoint(t, g)
	rcf := ep.register("1001", polyFeatures, "10.0.0.5:1720")

	// No SCR: three SCIs, then unreachable.
	start := time.Now()
	_, err := g.Reach(context.Background(), rcf.EndpointID, h225.GUID{1})
	require.ErrorIs(t, err, ErrUnreachable)
	assert.Less(t, time.Since(start), 2*time.Second)
	n := 0
	for ep.read(50*time.Millisecond) != nil {
		n++
	}
	assert.Equal(t, sciAttempts, n)

	// An SCR but no connection.
	go func() {
		if sci, ok := ep.read(2 * time.Second).(*h225.ServiceControlIndication); ok {
			ep.send(&h225.ServiceControlResponse{RequestSeqNum: sci.RequestSeqNum, Result: -1})
		}
	}()
	_, err = g.Reach(context.Background(), rcf.EndpointID, h225.GUID{2})
	require.ErrorIs(t, err, ErrUnreachable)
	assert.Contains(t, err.Error(), "after the SCR")

	_, err = g.Reach(context.Background(), "unknown", h225.GUID{3})
	require.ErrorIs(t, err, ErrNotRegistered)
}

func TestReachDirect(t *testing.T) {
	g := startGK(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()

	// Registered from where it declares (no NAT), without H.460.18: dialed directly.
	m := rrq(1, h225.DialedDigits("1001"))
	m.CallSignalAddress = []h225.TransportAddress{addr(ln.Addr().String())}
	rcf := rcfOf(t, g.send(t, m, device+":1719"))
	conn, err := g.Reach(context.Background(), rcf.EndpointID, h225.GUID{4})
	require.NoError(t, err)
	defer conn.Close()
	accepted, err := ln.Accept()
	require.NoError(t, err)
	_ = accepted.Close()

	// Nothing listening there: unreachable.
	_ = ln.Close()
	_, err = g.Reach(context.Background(), rcf.EndpointID, h225.GUID{5})
	require.ErrorIs(t, err, ErrUnreachable)
}
