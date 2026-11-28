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
	"errors"
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
	"github.com/livekit/protocol/rpc"

	"github.com/livekit/sip/pkg/config"
	"github.com/livekit/sip/pkg/h323/call"
	"github.com/livekit/sip/pkg/h323/h225"
	"github.com/livekit/sip/pkg/h323/h245"
	"github.com/livekit/sip/pkg/h323/q931"
	"github.com/livekit/sip/pkg/registrar"
)

const testDomain = "crc.daakia.ai"

var calleeRTP = netip.MustParseAddrPort("127.0.0.1:41000")

func TestSIPStatusForCause(t *testing.T) {
	require.Equal(t, 486, sipStatusForCause(q931.CauseUserBusy))
	require.Equal(t, 480, sipStatusForCause(q931.CauseNoAnswer))
	require.Equal(t, 480, sipStatusForCause(18))
	require.Equal(t, 603, sipStatusForCause(q931.CauseCallRejected))
	require.Equal(t, 404, sipStatusForCause(q931.CauseUnallocatedNumber))
	require.Equal(t, 404, sipStatusForCause(q931.CauseNoRouteToDest))
	require.Equal(t, 480, sipStatusForCause(0))
	require.Equal(t, q931.CauseUserBusy, int(causeForStatus(486)))
	require.Equal(t, q931.CauseNoAnswer, int(causeForStatus(480)))
}

// testEndpoint is a registered H.323 endpoint that we call: it answers (or refuses) our calls.
type testEndpoint struct {
	ln     net.Listener
	refuse byte // Q.850 cause to refuse with; 0 answers
	calls  chan *call.Call
	media  chan *call.Media
}

func newTestEndpoint(t *testing.T, refuse byte) *testEndpoint {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	e := &testEndpoint{ln: ln, refuse: refuse, calls: make(chan *call.Call, 4), media: make(chan *call.Media, 4)}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				c, err := call.Accept(conn, call.Config{H245Bind: "127.0.0.1", H245Advertise: netip.MustParseAddr("127.0.0.1")}, logger.GetLogger())
				if err != nil {
					return
				}
				e.calls <- c
				_ = c.Alerting()
				if e.refuse != 0 {
					c.Reject(-1, e.refuse)
					return
				}
				time.Sleep(50 * time.Millisecond) // ring a little
				m, err := c.Answer(context.Background(), call.AnswerParams{LocalRTP: calleeRTP, LocalRTCP: netip.AddrPortFrom(calleeRTP.Addr(), calleeRTP.Port()+1)})
				if err == nil {
					e.media <- m
				}
			}()
		}
	}()
	return e
}

// withExtension makes the test a registrar where extension 2002 is the H.323 endpoint ep9,
// reached at e.
func withExtension(t *testing.T, e *testEndpoint) func(tt *h323Test) {
	return func(tt *h323Test) {
		rc := config.RegistrarConfig{Enabled: true, Domain: testDomain}
		require.NoError(t, rc.ApplyDefaultsForTest())
		reg, err := registrar.New(rc, "NE_test", tt.h.manager.conf.ApiSecret, registrar.NewMemStore(), logger.GetLogger())
		require.NoError(t, err)
		now := time.Now()
		_, err = reg.UpdateBindings(context.Background(), "2002", now, func(cur []*registrar.Binding) ([]*registrar.Binding, error) {
			return append(cur, &registrar.Binding{
				AOR:          registrar.AOR("2002", testDomain),
				Protocol:     registrar.ProtocolH323,
				Contact:      "h323:2002@" + e.ln.Addr().String(),
				Received:     e.ln.Addr().String(),
				DeviceID:     "ep9",
				DisplayName:  "Studio",
				ExpiresAt:    now.Add(time.Hour),
				RegisteredAt: now,
			}), nil
		})
		require.NoError(t, err)
		tt.h.manager.registrar = reg
		tt.dir.reach = func(ctx context.Context, endpointID string, callID h225.GUID) (net.Conn, error) {
			if endpointID != "ep9" {
				return nil, errors.New("not registered")
			}
			var d net.Dialer
			return d.DialContext(ctx, "tcp", e.ln.Addr().String())
		}
	}
}

func dialExtension(t *testing.T, tt *h323Test, ext string) *call.Caller {
	called := h225.DialedDigits(ext)
	if !h225.ValidAlias(called) {
		called = h225.H323ID(ext) // an address: "2002@crc.daakia.ai"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := call.Dial(ctx, call.DialParams{
		Addr:       tt.l.Addr().String(),
		Calling:    []h225.AliasAddress{h225.DialedDigits("1001")},
		Called:     []h225.AliasAddress{called},
		EndpointID: "ep1",
		LocalRTP:   netip.MustParseAddrPort("127.0.0.1:42000"),
		LocalRTCP:  netip.MustParseAddrPort("127.0.0.1:42001"),
		Codecs:     []h245.Audio{{Codec: h245.G711Ulaw64k, Frames: 20}},
	})
	require.NoError(t, err)
	t.Cleanup(c.Hangup)
	return c
}

func nextRoom(t *testing.T, tt *h323Test) RoomInterface {
	select {
	case r := <-tt.rooms:
		return r
	case <-time.After(5 * time.Second):
		t.Fatal("no room joined")
		return nil
	}
}

// An H.323 endpoint calls an extension whose device is an H.323 endpoint.
func TestH323CallsH323Extension(t *testing.T) {
	e := newTestEndpoint(t, 0)
	tt := newH323Test(t, true, withExtension(t, e))
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	caller := dialExtension(t, tt, "2002")
	select {
	case <-caller.Alerting():
	case <-time.After(5 * time.Second):
		t.Fatal("caller not alerted")
	}

	// The callee gets our Setup: the caller's extension, its dialed extension, no fast start.
	var callee *call.Call
	select {
	case callee = <-e.calls:
	case <-time.After(5 * time.Second):
		t.Fatal("callee not called")
	}
	s := callee.Setup()
	require.Equal(t, "2002", s.Destination())
	require.Equal(t, "1001", s.Calling[0].Value)
	require.Empty(t, s.FastStart)
	require.False(t, s.Tunneling)

	m, err := caller.Wait(ctx)
	require.NoError(t, err, "the caller is connected once the callee answers")
	require.True(t, m.FastStart)
	cm := <-e.media
	require.Equal(t, h245.G722_64k, cm.Codec, "our preferred codec, which it accepts")

	// Both legs are in the caller's room; the dispatch rules were not used.
	require.Equal(t, "ext-1001", nextRoom(t, tt).Participant().RoomName)
	require.Equal(t, "ext-1001", nextRoom(t, tt).Participant().RoomName)
	tt.mu.Lock()
	require.Empty(t, tt.dispatch)
	tt.mu.Unlock()
	require.Eventually(t, func() bool {
		ac := tt.h.manager.ActiveCalls()
		return ac.Inbound == 1 && ac.Outbound == 1
	}, 2*time.Second, 20*time.Millisecond)

	// The callee hangs up: so is the caller.
	callee.Hangup()
	select {
	case <-caller.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("caller not hung up")
	}
	require.Eventually(t, func() bool {
		ac := tt.h.manager.ActiveCalls()
		return ac.Inbound == 0 && ac.Outbound == 0
	}, 5*time.Second, 20*time.Millisecond)
}

// An H.323 endpoint dials the extension as an address of our domain, as a Poly does.
func TestH323CallsExtensionByAddress(t *testing.T) {
	e := newTestEndpoint(t, 0)
	tt := newH323Test(t, true, withExtension(t, e))
	caller := dialExtension(t, tt, "2002@"+testDomain)
	select {
	case callee := <-e.calls:
		require.Equal(t, "2002", callee.Setup().Destination())
	case <-time.After(5 * time.Second):
		t.Fatal("the extension did not ring")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := caller.Wait(ctx)
	require.NoError(t, err)
	tt.mu.Lock()
	require.Empty(t, tt.dispatch, "not a meeting")
	tt.mu.Unlock()
}

func TestH323ExtensionBusy(t *testing.T) {
	e := newTestEndpoint(t, q931.CauseUserBusy)
	tt := newH323Test(t, true, withExtension(t, e))
	caller := dialExtension(t, tt, "2002")
	select {
	case <-caller.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("call not refused")
	}
	require.EqualValues(t, q931.CauseUserBusy, caller.Cause())
}

func roomRequest(ext string, wait bool) *rpc.InternalCreateSIPParticipantRequest {
	return &rpc.InternalCreateSIPParticipantRequest{
		SipCallId:           "SCL_roomcall1234",
		CallTo:              ext,
		Address:             testDomain,
		Number:              "livekit",
		RoomName:            "my-test-room",
		ParticipantIdentity: "poly",
		ParticipantName:     "Poly",
		WaitUntilAnswered:   wait,
	}
}

// A room calls an extension (CreateSIPParticipant through a trunk addressed to our domain).
func TestRoomCallsH323Extension(t *testing.T) {
	e := newTestEndpoint(t, 0)
	tt := newH323Test(t, true, withExtension(t, e))
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	resp, err := tt.h.manager.CreateSIPParticipant(ctx, roomRequest("2002", true))
	require.NoError(t, err)
	require.Equal(t, "poly", resp.ParticipantIdentity, "one device: it takes the requested identity")
	select {
	case m := <-e.media:
		require.Equal(t, h245.G722_64k, m.Codec)
	case <-time.After(5 * time.Second):
		t.Fatal("not answered")
	}
	r := nextRoom(t, tt)
	require.Eventually(t, func() bool { return tt.h.manager.ActiveCalls().Outbound == 1 }, 2*time.Second, 20*time.Millisecond)

	// The room ends the call: the endpoint is hung up.
	callee := <-e.calls
	r.(*recordingRoom).RoomInterface.(*testRoom).simulateRoomClosed(0)
	select {
	case <-callee.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("callee not hung up")
	}
	require.True(t, callee.EndReason().ByRemote)
}

func TestRoomCallsExtensionFailures(t *testing.T) {
	e := newTestEndpoint(t, q931.CauseUserBusy)
	tt := newH323Test(t, true, withExtension(t, e))
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	_, err := tt.h.manager.CreateSIPParticipant(ctx, roomRequest("2002", true))
	var st *livekit.SIPStatus
	require.ErrorAs(t, err, &st)
	require.Equal(t, livekit.SIPStatusCode_SIP_STATUS_BUSY_HERE, st.Code)

	// Not registered.
	_, err = tt.h.manager.CreateSIPParticipant(ctx, roomRequest("3003", true))
	require.ErrorAs(t, err, &st)
	require.Equal(t, livekit.SIPStatusCode_SIP_STATUS_TEMPORARILY_UNAVAILABLE, st.Code)
}
