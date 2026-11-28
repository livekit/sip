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
	"fmt"
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/livekit/protocol/logger"

	"github.com/livekit/sip/pkg/config"
	"github.com/livekit/sip/pkg/h323/h225"
	"github.com/livekit/sip/pkg/h323/h235"
	"github.com/livekit/sip/pkg/h323/per"
	"github.com/livekit/sip/pkg/registrar"
)

const (
	domain = "crc.daakia.ai"
	device = "10.0.0.5" // the endpoint, on a public address unless a test says otherwise
)

var testNow = time.Now().Truncate(time.Second)

// passwords is an account service: username -> password.
type passwords map[string]string

func (p passwords) Lookup(_ context.Context, req registrar.AuthRequest) (registrar.AuthResult, error) {
	pw, ok := p[req.Username]
	if !ok {
		return registrar.AuthResult{}, nil
	}
	return registrar.AuthResult{Allowed: true, Password: pw}, nil
}

type testGK struct {
	*Server
	reg *registrar.Registrar
	ids int
}

func newTestGK(t *testing.T, auth registrar.Authenticator) *testGK {
	t.Helper()
	conf := config.Config{Registrar: config.RegistrarConfig{Enabled: true, Domain: domain}}
	conf.Registrar.H323.Enabled = true
	require.NoError(t, conf.Init())
	reg, err := registrar.New(conf.Registrar, "NE_test", "api-secret", registrar.NewMemStore(), logger.GetLogger())
	require.NoError(t, err)
	if auth != nil {
		reg.SetAuthenticator(auth)
	}
	s, err := New(reg, NewMemEndpointStore(), logger.GetLogger())
	require.NoError(t, err)
	g := &testGK{Server: s, reg: reg}
	s.now = func() time.Time { return testNow }
	s.newID = func() string { g.ids++; return fmt.Sprintf("ep%d", g.ids) }
	s.rasAddr = netip.MustParseAddrPort("203.0.113.1:1719")
	return g
}

func addr(s string) h225.TransportAddress {
	return h225.NewTransportAddress(netip.MustParseAddrPort(s))
}

// send hands a request to the gatekeeper as if it came from src, and decodes the answer.
func (g *testGK) send(t *testing.T, m h225.Message, src string, sign ...string) h225.Message {
	t.Helper()
	raw, err := h225.Encode(m)
	require.NoError(t, err)
	if len(sign) > 0 {
		require.NoError(t, h235.SignAnnexD(raw, sign[0]))
	}
	return g.sendRaw(t, raw, src)
}

func (g *testGK) sendRaw(t *testing.T, raw []byte, src string) h225.Message {
	t.Helper()
	resp, _ := g.Handle(context.Background(), raw, netip.MustParseAddrPort(src), false)
	if resp == nil {
		return nil
	}
	m, err := h225.Decode(resp)
	require.NoError(t, err)
	return m
}

func rrq(seq uint16, aliases ...h225.AliasAddress) *h225.RegistrationRequest {
	return &h225.RegistrationRequest{
		RequestSeqNum:     seq,
		DiscoveryComplete: true,
		CallSignalAddress: []h225.TransportAddress{addr(device + ":1720")},
		RASAddress:        []h225.TransportAddress{addr(device + ":1719")},
		TerminalType:      h225.EndpointType{Terminal: true},
		TerminalAlias:     aliases,
		EndpointVendor:    h225.VendorIdentifier{ProductID: []byte("Studio X30"), VersionID: []byte("4.1")},
	}
}

func keepAlive(seq uint16, id string) *h225.RegistrationRequest {
	return &h225.RegistrationRequest{
		RequestSeqNum: seq,
		KeepAlive:     true,
		EndpointID:    id,
		RASAddress:    []h225.TransportAddress{addr(device + ":1719")},
		TerminalType:  h225.EndpointType{Terminal: true},
	}
}

func rcfOf(t *testing.T, m h225.Message) *h225.RegistrationConfirm {
	t.Helper()
	require.NotNil(t, m)
	rcf, ok := m.(*h225.RegistrationConfirm)
	if !ok {
		if rrj, isRRJ := m.(*h225.RegistrationReject); isRRJ {
			t.Fatalf("RRJ reason %d", rrj.Reason)
		}
		t.Fatalf("got %s", m.Tag())
	}
	return rcf
}

func rrjReason(t *testing.T, m h225.Message) int {
	t.Helper()
	require.NotNil(t, m)
	rrj, ok := m.(*h225.RegistrationReject)
	require.True(t, ok, "got %s", m.Tag())
	return rrj.Reason
}

func TestDiscovery(t *testing.T) {
	g := newTestGK(t, nil)
	grq := &h225.GatekeeperRequest{
		RequestSeqNum: 1,
		ProtocolID:    h225.ProtocolID,
		RASAddress:    addr(device + ":1719"),
		EndpointType:  h225.EndpointType{Terminal: true},
		EndpointAlias: []h225.AliasAddress{h225.H323ID("Room A")},
	}
	gcf, ok := g.send(t, grq, device+":1719").(*h225.GatekeeperConfirm)
	require.True(t, ok)
	assert.Equal(t, domain, gcf.GatekeeperID)
	assert.Equal(t, "203.0.113.1:1719", gcf.RASAddress.String())
	assert.Equal(t, -1, gcf.AuthMode, "accept_all asks for no token")

	grq.ProtocolID = per.ParseOID("0.0.8.2250.0.1")
	grj, ok := g.send(t, grq, device+":1719").(*h225.GatekeeperReject)
	require.True(t, ok)
	assert.Equal(t, h225.GRJInvalidRevision, grj.Reason)

	// A multicast GRQ for another gatekeeper is not ours to answer.
	grq.ProtocolID = h225.ProtocolID
	grq.GatekeeperID = "other-gk"
	raw, err := h225.Encode(grq)
	require.NoError(t, err)
	resp, _ := g.Handle(context.Background(), raw, netip.MustParseAddrPort(device+":1719"), true)
	assert.Nil(t, resp)
}

func TestGCFAuthMode(t *testing.T) {
	conf := config.Config{Registrar: config.RegistrarConfig{Enabled: true, Domain: domain}}
	conf.Registrar.H323.Enabled = true
	conf.Registrar.Auth.Mode = config.RegistrarAuthHTTP
	conf.Registrar.Auth.URL = "http://accounts.invalid"
	require.NoError(t, conf.Init())
	reg, err := registrar.New(conf.Registrar, "NE_test", "api-secret", registrar.NewMemStore(), logger.GetLogger())
	require.NoError(t, err)
	s, err := New(reg, NewMemEndpointStore(), logger.GetLogger())
	require.NoError(t, err)
	grq := &h225.GatekeeperRequest{RequestSeqNum: 1, ProtocolID: h225.ProtocolID, RASAddress: addr(device + ":1719"),
		AlgorithmOIDs: []per.OID{h235.OIDMD5, h235.OIDAnnexDU}}
	gcf := s.onGRQ(grq, netip.MustParseAddrPort(device+":1719"), false).(*h225.GatekeeperConfirm)
	assert.Equal(t, h225.AuthPwdHash, gcf.AuthMode)
	assert.Equal(t, h235.OIDAnnexDU.String(), gcf.AlgorithmOID.String())

	grq.AlgorithmOIDs = []per.OID{h235.OIDMD5}
	gcf = s.onGRQ(grq, netip.MustParseAddrPort(device+":1719"), false).(*h225.GatekeeperConfirm)
	assert.Equal(t, h235.OIDMD5.String(), gcf.AlgorithmOID.String())
}

func TestRegistrationLifecycle(t *testing.T) {
	g := newTestGK(t, nil)
	ctx := context.Background()
	src := device + ":1719"

	rcf := rcfOf(t, g.send(t, rrq(1, h225.DialedDigits("1001"), h225.H323ID("Room A")), src))
	assert.EqualValues(t, 1, rcf.RequestSeqNum)
	assert.Equal(t, "ep1", rcf.EndpointID)
	assert.Equal(t, domain, rcf.GatekeeperID)
	assert.EqualValues(t, 300, rcf.TimeToLive)
	require.Len(t, rcf.TerminalAlias, 2)
	assert.Equal(t, device+":1720", rcf.CallSignalAddress[0].String())

	all, err := g.reg.LookupAll(ctx, "1001")
	require.NoError(t, err)
	require.Len(t, all, 1)
	b := all[0]
	assert.Equal(t, registrar.ProtocolH323, b.Protocol)
	assert.Equal(t, "1001@"+domain, b.AOR)
	assert.Equal(t, "h323:1001@"+device+":1720", b.Contact)
	assert.Equal(t, src, b.Received)
	assert.Equal(t, "ep1", b.DeviceID)
	assert.Equal(t, "Room A", b.DisplayName)
	assert.Equal(t, "Studio X30 4.1", b.UserAgent)
	assert.Equal(t, testNow.Add(300*time.Second+keepaliveGrace), b.ExpiresAt)

	sipOnly, err := g.reg.Lookup(ctx, "1001")
	require.NoError(t, err)
	assert.Empty(t, sipOnly, "SIP calls do not ring H.323 devices")

	// Keepalive.
	ka := keepAlive(2, "ep1")
	ka.TimeToLive = 60
	rcf = rcfOf(t, g.send(t, ka, src))
	assert.Equal(t, "ep1", rcf.EndpointID)
	assert.EqualValues(t, 60, rcf.TimeToLive)
	all, _ = g.reg.LookupAll(ctx, "1001")
	require.Len(t, all, 1)
	assert.Equal(t, testNow.Add(60*time.Second+keepaliveGrace), all[0].ExpiresAt)

	// A keepalive for an unknown endpoint must register in full.
	assert.Equal(t, h225.RRJFullRegistrationRequired, rrjReason(t, g.send(t, keepAlive(3, "nope"), src)))

	// Unregistration.
	urq := &h225.UnregistrationRequest{RequestSeqNum: 4, CallSignalAddress: []h225.TransportAddress{addr(device + ":1720")}, EndpointID: "ep1", Reason: -1}
	_, ok := g.send(t, urq, src).(*h225.UnregistrationConfirm)
	require.True(t, ok)
	all, _ = g.reg.LookupAll(ctx, "1001")
	assert.Empty(t, all)
	urj, ok := g.send(t, urq, src).(*h225.UnregistrationReject)
	require.True(t, ok)
	assert.Equal(t, h225.URJNotCurrentlyRegistered, urj.Reason)
	assert.Equal(t, h225.RRJFullRegistrationRequired, rrjReason(t, g.send(t, keepAlive(5, "ep1"), src)))
}

func TestRegistrationRules(t *testing.T) {
	ctx := context.Background()

	t.Run("behind NAT the TTL is capped", func(t *testing.T) {
		g := newTestGK(t, nil)
		m := rrq(1, h225.DialedDigits("1001"))
		m.TimeToLive = 3600
		rcf := rcfOf(t, g.send(t, m, "198.51.100.7:40000")) // declares 10.0.0.5, arrives from a NAT
		assert.EqualValues(t, 120, rcf.TimeToLive)
		all, _ := g.reg.LookupAll(ctx, "1001")
		assert.Equal(t, "198.51.100.7:40000", all[0].Received, "reach it where its RRQ came from")
	})

	t.Run("TTL bounds", func(t *testing.T) {
		g := newTestGK(t, nil)
		m := rrq(1, h225.DialedDigits("1001"))
		m.TimeToLive = 5
		assert.EqualValues(t, 30, rcfOf(t, g.send(t, m, device+":1719")).TimeToLive)
		m.TimeToLive = 99999
		assert.EqualValues(t, 3600, rcfOf(t, g.send(t, m, device+":1719")).TimeToLive)
	})

	t.Run("a device registering again keeps one registration and its identifier", func(t *testing.T) {
		g := newTestGK(t, nil)
		rcfOf(t, g.send(t, rrq(1, h225.DialedDigits("1001")), device+":1719"))
		rcf := rcfOf(t, g.send(t, rrq(1, h225.DialedDigits("1001")), device+":1719"))
		assert.Equal(t, "ep1", rcf.EndpointID)
		all, _ := g.reg.LookupAll(ctx, "1001")
		require.Len(t, all, 1)
		assert.Equal(t, "ep1", all[0].DeviceID)
		rcfOf(t, g.send(t, keepAlive(2, "ep1"), device+":1719"))
	})

	t.Run("moving to another extension frees the old one", func(t *testing.T) {
		g := newTestGK(t, nil)
		rcfOf(t, g.send(t, rrq(1, h225.DialedDigits("1001")), device+":1719"))
		m := rrq(2, h225.DialedDigits("1002"))
		m.EndpointID = "ep1"
		assert.Equal(t, "ep2", rcfOf(t, g.send(t, m, device+":1719")).EndpointID)
		all, _ := g.reg.LookupAll(ctx, "1002")
		assert.Len(t, all, 1)
		all, _ = g.reg.LookupAll(ctx, "1001")
		assert.Empty(t, all)
	})

	t.Run("a full RRQ with its identifier keeps it", func(t *testing.T) {
		g := newTestGK(t, nil)
		rcfOf(t, g.send(t, rrq(1, h225.DialedDigits("1001")), device+":1719"))
		m := rrq(2, h225.DialedDigits("1001"))
		m.EndpointID = "ep1"
		assert.Equal(t, "ep1", rcfOf(t, g.send(t, m, device+":1719")).EndpointID)
	})

	t.Run("devices of an extension", func(t *testing.T) {
		g := newTestGK(t, nil)
		rcfOf(t, g.send(t, rrq(1, h225.DialedDigits("1001")), device+":1719"))
		other := rrq(1, h225.DialedDigits("1001"))
		other.CallSignalAddress = []h225.TransportAddress{addr("10.0.0.6:1720")}
		rcfOf(t, g.send(t, other, "10.0.0.6:1719"))
		all, _ := g.reg.LookupAll(ctx, "1001")
		assert.Len(t, all, 2)
	})

	t.Run("extension from the name alias", func(t *testing.T) {
		g := newTestGK(t, nil)
		rcf := rcfOf(t, g.send(t, rrq(1, h225.H323ID("roomA")), device+":1719"))
		assert.Equal(t, "ep1", rcf.EndpointID)
		all, _ := g.reg.LookupAll(ctx, "roomA")
		assert.Len(t, all, 1)
	})

	t.Run("no usable alias", func(t *testing.T) {
		g := newTestGK(t, nil)
		assert.Equal(t, h225.RRJInvalidAlias, rrjReason(t, g.send(t, rrq(1, h225.H323ID("Room A")), device+":1719")))
	})

	t.Run("no call signalling address", func(t *testing.T) {
		g := newTestGK(t, nil)
		m := rrq(1, h225.DialedDigits("1001"))
		m.CallSignalAddress = nil
		assert.Equal(t, h225.RRJInvalidCallSignalAddress, rrjReason(t, g.send(t, m, device+":1719")))
	})

	t.Run("URQ only from the registered address", func(t *testing.T) {
		g := newTestGK(t, nil)
		rcfOf(t, g.send(t, rrq(1, h225.DialedDigits("1001")), device+":1719"))
		urq := &h225.UnregistrationRequest{RequestSeqNum: 2, EndpointID: "ep1", Reason: -1}
		urj, ok := g.send(t, urq, "192.0.2.66:1719").(*h225.UnregistrationReject)
		require.True(t, ok)
		assert.Equal(t, h225.URJSecurityDenial, urj.Reason)
		// Without an identifier, by alias from the registered address.
		urq = &h225.UnregistrationRequest{RequestSeqNum: 3, EndpointAlias: []h225.AliasAddress{h225.DialedDigits("1001")}, Reason: -1}
		_, ok = g.send(t, urq, device+":1719").(*h225.UnregistrationConfirm)
		require.True(t, ok)
	})
}

func arq(seq uint16, epid string, callID h225.GUID) *h225.AdmissionRequest {
	return &h225.AdmissionRequest{
		RequestSeqNum:   seq,
		CallModel:       -1,
		EndpointID:      epid,
		DestinationInfo: []h225.AliasAddress{h225.H323ID("my-test-room")},
		SrcInfo:         []h225.AliasAddress{h225.DialedDigits("1001")},
		BandWidth:       7680,
		CallIdentifier:  callID,
	}
}

func TestAdmission(t *testing.T) {
	g := newTestGK(t, nil)
	ctx := context.Background()
	src := device + ":1719"
	rcfOf(t, g.send(t, rrq(1, h225.DialedDigits("1001")), src))
	callID := h225.GUID{7, 7, 7}

	acf, ok := g.send(t, arq(2, "ep1", callID), src).(*h225.AdmissionConfirm)
	require.True(t, ok)
	assert.Equal(t, "203.0.113.1:1720", acf.DestCallSignalAddr.String())
	assert.Equal(t, h225.CallModelDirect, acf.CallModel)
	assert.EqualValues(t, 7680, acf.BandWidth)

	// The Setup that follows is matched to the registered endpoint, from its address only.
	c, ok := g.CallerOf(ctx, netip.MustParseAddr(device), callID, "")
	require.True(t, ok)
	assert.Equal(t, "1001", c.Extension)
	assert.Equal(t, "ep1", c.EndpointID)
	_, ok = g.CallerOf(ctx, netip.MustParseAddr("192.0.2.66"), callID, "")
	assert.False(t, ok, "another address")
	_, ok = g.CallerOf(ctx, netip.MustParseAddr("192.0.2.66"), h225.GUID{1}, "ep1")
	assert.False(t, ok, "an endpoint identifier from another address")
	_, ok = g.CallerOf(ctx, netip.MustParseAddr(device), h225.GUID{1}, "ep1")
	assert.True(t, ok, "by endpoint identifier, without an admission")
	_, ok = g.CallerOf(ctx, netip.MustParseAddr(device), h225.GUID{1}, "")
	assert.False(t, ok, "neither")

	// Bandwidth changes are granted; disengage forgets the admission.
	bcf, ok := g.send(t, &h225.BandwidthRequest{RequestSeqNum: 3, EndpointID: "ep1", BandWidth: 10240}, src).(*h225.BandwidthConfirm)
	require.True(t, ok)
	assert.EqualValues(t, 10240, bcf.BandWidth)
	_, ok = g.send(t, &h225.DisengageRequest{RequestSeqNum: 4, EndpointID: "ep1", Reason: h225.DRQNormalDrop, CallIdentifier: callID}, src).(*h225.DisengageConfirm)
	require.True(t, ok)
	_, ok = g.CallerOf(ctx, netip.MustParseAddr(device), callID, "")
	assert.False(t, ok)

	// Refusals.
	arj, ok := g.send(t, arq(5, "nope", callID), src).(*h225.AdmissionReject)
	require.True(t, ok)
	assert.Equal(t, h225.ARJCallerNotRegistered, arj.Reason)
	answer := arq(6, "ep1", callID)
	answer.AnswerCall = true
	arj, ok = g.send(t, answer, src).(*h225.AdmissionReject)
	require.True(t, ok)
	assert.Equal(t, h225.ARJRequestDenied, arj.Reason)
	g.conf.DisableCalls = true
	arj, ok = g.send(t, arq(7, "ep1", callID), src).(*h225.AdmissionReject)
	require.True(t, ok)
	assert.Equal(t, h225.ARJRequestDenied, arj.Reason)

	// Garbage is dropped.
	resp, _ := g.Handle(ctx, []byte{0xff, 0x01}, netip.MustParseAddrPort(src), false)
	assert.Nil(t, resp)
}

func TestAdmissionNeedsPassword(t *testing.T) {
	g := newTestGK(t, passwords{"Room A": "secret"})
	src := device + ":1719"
	m := rrq(1, h225.DialedDigits("1001"), h225.H323ID("Room A"))
	m.CryptoTokens = []h225.CryptoH323Token{h235.NewMD5Token(h225.H323ID("Room A"), "secret", uint32(testNow.Unix()))}
	rcf := rcfOf(t, g.send(t, m, src))

	a := arq(2, rcf.EndpointID, h225.GUID{9})
	arj, ok := g.send(t, a, src).(*h225.AdmissionReject)
	require.True(t, ok, "no token")
	assert.Equal(t, h225.ARJSecurityDenial, arj.Reason)
	a.RequestSeqNum = 3
	a.CryptoTokens = []h225.CryptoH323Token{h235.NewMD5Token(h225.H323ID("Room A"), "secret", uint32(testNow.Unix())+1)}
	_, ok = g.send(t, a, src).(*h225.AdmissionConfirm)
	require.True(t, ok)
}

func TestMD5Password(t *testing.T) {
	g := newTestGK(t, passwords{"Room A": "secret"})
	src := device + ":1719"
	withToken := func(seq uint16, pw string, ts time.Time) *h225.RegistrationRequest {
		m := rrq(seq, h225.DialedDigits("1001"), h225.H323ID("Room A"))
		m.CryptoTokens = []h225.CryptoH323Token{h235.NewMD5Token(h225.H323ID("Room A"), pw, uint32(ts.Unix()))}
		return m
	}

	assert.Equal(t, h225.RRJSecurityDenial, rrjReason(t, g.send(t, rrq(1, h225.DialedDigits("1001"), h225.H323ID("Room A")), src)), "no token")
	assert.Equal(t, h225.RRJSecurityDenial, rrjReason(t, g.send(t, withToken(2, "wrong", testNow), src)))
	assert.Equal(t, h225.RRJSecurityDenial, rrjReason(t, g.send(t, withToken(3, "secret", testNow.Add(-time.Hour)), src)), "stale")

	ok := withToken(4, "secret", testNow)
	rcf := rcfOf(t, g.send(t, ok, src))
	assert.Empty(t, rcf.CryptoTokens, "MD5 responses are not signed")
	// The account has no extension: the username, when usable, else the E.164 alias.
	all, _ := g.reg.LookupAll(context.Background(), "1001")
	require.Len(t, all, 1)

	// The endpoint may send its token again (a retransmission, or another request in the same
	// second); the same token from another address is a replay.
	rcfOf(t, g.send(t, ok, src))
	ok.RequestSeqNum = 5
	rcfOf(t, g.send(t, ok, src))
	assert.Equal(t, h225.RRJSecurityDenial, rrjReason(t, g.send(t, ok, "192.0.2.66:1719")), "replay")

	// Keepalives must carry a token too.
	assert.Equal(t, h225.RRJSecurityDenial, rrjReason(t, g.send(t, keepAlive(6, rcf.EndpointID), src)))
	ka := keepAlive(7, rcf.EndpointID)
	ka.CryptoTokens = []h225.CryptoH323Token{h235.NewMD5Token(h225.H323ID("Room A"), "secret", uint32(testNow.Unix())+1)}
	rcfOf(t, g.send(t, ka, src))

	// Unknown accounts are refused.
	m := rrq(8, h225.DialedDigits("1002"), h225.H323ID("Room B"))
	m.CryptoTokens = []h225.CryptoH323Token{h235.NewMD5Token(h225.H323ID("Room B"), "x", uint32(testNow.Unix()))}
	assert.Equal(t, h225.RRJSecurityDenial, rrjReason(t, g.send(t, m, "10.0.0.9:1719")))
}

func TestAnnexDPassword(t *testing.T) {
	g := newTestGK(t, passwords{"1001": "secret"})
	src := device + ":1719"
	m := rrq(1, h225.DialedDigits("1001"))
	m.CryptoTokens = []h225.CryptoH323Token{h235.AnnexDToken(2, "1001", domain, uint32(testNow.Unix()), 99)}
	raw, err := h225.Encode(m)
	require.NoError(t, err)
	require.NoError(t, h235.SignAnnexD(raw, "secret"))
	resp, _ := g.Handle(context.Background(), raw, netip.MustParseAddrPort(src), false)
	require.NotNil(t, resp)
	dec, err := h225.Decode(resp)
	require.NoError(t, err)
	rcf := rcfOf(t, dec)

	// The RCF is signed with the same password, from the gatekeeper to the endpoint.
	cred, err := h235.Find(rcf.CryptoTokens, resp)
	require.NoError(t, err)
	assert.Equal(t, domain, cred.Username)
	assert.Equal(t, "1001", cred.GeneralID)
	require.NoError(t, cred.Verify("secret"))

	// A wrong password.
	m.RequestSeqNum = 2
	m.CryptoTokens = []h225.CryptoH323Token{h235.AnnexDToken(2, "1001", domain, uint32(testNow.Unix()), 100)}
	assert.Equal(t, h225.RRJSecurityDenial, rrjReason(t, g.send(t, m, src, "wrong")))

	// Signed keepalive.
	ka := keepAlive(3, rcf.EndpointID)
	ka.CryptoTokens = []h225.CryptoH323Token{h235.AnnexDToken(2, "1001", domain, uint32(testNow.Unix()), 101)}
	rcfOf(t, g.send(t, ka, src, "secret"))
}

func TestBanAfterFailures(t *testing.T) {
	g := newTestGK(t, passwords{"Room A": "secret"})
	src := device + ":1719"
	for i := range 10 {
		m := rrq(uint16(i+1), h225.DialedDigits("1001"), h225.H323ID("Room A"))
		m.CryptoTokens = []h225.CryptoH323Token{h235.NewMD5Token(h225.H323ID("Room A"), "guess", uint32(testNow.Unix())+uint32(i))}
		rrjReason(t, g.send(t, m, src))
	}
	m := rrq(20, h225.DialedDigits("1001"), h225.H323ID("Room A"))
	m.CryptoTokens = []h225.CryptoH323Token{h235.NewMD5Token(h225.H323ID("Room A"), "secret", uint32(testNow.Unix())+50)}
	assert.Equal(t, h225.RRJSecurityDenial, rrjReason(t, g.send(t, m, src)), "banned even with the right password")
}

func TestUDP(t *testing.T) {
	g := newTestGK(t, nil)
	g.conf.RASPort = 0
	require.NoError(t, g.Start(netip.MustParseAddr("127.0.0.1"), netip.MustParseAddr("127.0.0.1")))
	defer g.Stop()

	conn, err := net.DialUDP("udp", nil, net.UDPAddrFromAddrPort(g.LocalAddr()))
	require.NoError(t, err)
	defer conn.Close()
	req, err := h225.Encode(&h225.GatekeeperRequest{RequestSeqNum: 9, ProtocolID: h225.ProtocolID, RASAddress: addr("127.0.0.1:1719")})
	require.NoError(t, err)
	_, err = conn.Write(req)
	require.NoError(t, err)
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(2*time.Second)))
	buf := make([]byte, 2048)
	n, err := conn.Read(buf)
	require.NoError(t, err)
	m, err := h225.Decode(buf[:n])
	require.NoError(t, err)
	gcf, ok := m.(*h225.GatekeeperConfirm)
	require.True(t, ok)
	assert.EqualValues(t, 9, gcf.RequestSeqNum)
	assert.Equal(t, g.LocalAddr().Port(), gcf.RASAddress.Port())
}
