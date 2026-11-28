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

package registrar

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	esip "github.com/emiago/sipgo/sip"
	"github.com/icholy/digest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/livekit/protocol/logger"
	"github.com/livekit/sipgo/sip"

	"github.com/livekit/sip/pkg/config"
)

var testPolicy = Policy{DefaultExpires: 3600, MinExpires: 60, MaxExpires: 3600, NATMaxExpires: 120, MaxContacts: 3}

func regReq(contacts ...ContactSpec) RegisterRequest {
	return RegisterRequest{
		AOR: "1001@crc.daakia.ai", Contacts: contacts, CallID: "call-1", CSeq: 1,
		Source: "203.0.113.5:5060", Transport: "udp", NodeID: "NE_1",
	}
}

func contact(uri, host string) ContactSpec { return ContactSpec{URI: uri, Host: host} }

func TestApplyRegister(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	pub := contact("sip:1001@203.0.113.5:5060", "203.0.113.5")

	t.Run("new binding with default expiry", func(t *testing.T) {
		res := applyRegister(nil, regReq(pub), testPolicy, now)
		require.Equal(t, 200, res.Status)
		require.Len(t, res.Bindings, 1)
		b := res.Bindings[0]
		assert.Equal(t, now.Add(time.Hour), b.ExpiresAt)
		assert.Equal(t, "203.0.113.5:5060", b.Received)
		assert.Equal(t, "NE_1", b.NodeID)
		assert.Equal(t, ProtocolSIP, b.Protocol)
	})

	t.Run("expiry from contact, then header", func(t *testing.T) {
		c := pub
		c.Expires, c.HasExpires = 600, true
		req := regReq(c)
		req.Expires, req.HasExpires = 300, true
		res := applyRegister(nil, req, testPolicy, now)
		assert.Equal(t, now.Add(600*time.Second), res.Bindings[0].ExpiresAt, "the contact parameter wins")
		req = regReq(pub)
		req.Expires, req.HasExpires = 300, true
		res = applyRegister(nil, req, testPolicy, now)
		assert.Equal(t, now.Add(300*time.Second), res.Bindings[0].ExpiresAt)
	})

	t.Run("too brief", func(t *testing.T) {
		req := regReq(pub)
		req.Expires, req.HasExpires = 30, true
		res := applyRegister(nil, req, testPolicy, now)
		assert.Equal(t, 423, res.Status)
		assert.Equal(t, 60, res.MinExpires)
	})

	t.Run("capped, shorter behind NAT", func(t *testing.T) {
		req := regReq(pub)
		req.Expires, req.HasExpires = 99999, true
		assert.Equal(t, now.Add(time.Hour), applyRegister(nil, req, testPolicy, now).Bindings[0].ExpiresAt)
		req = regReq(contact("sip:1001@192.168.1.9:5060", "192.168.1.9"))
		req.Expires, req.HasExpires = 3600, true
		assert.Equal(t, now.Add(120*time.Second), applyRegister(nil, req, testPolicy, now).Bindings[0].ExpiresAt,
			"a private contact refreshes often enough to keep the NAT binding open")
	})

	t.Run("refresh keeps registration time, CSeq must grow", func(t *testing.T) {
		first := applyRegister(nil, regReq(pub), testPolicy, now).Bindings
		req := regReq(pub)
		req.CSeq = 2
		res := applyRegister(first, req, testPolicy, now.Add(time.Minute))
		require.Equal(t, 200, res.Status)
		assert.Equal(t, now, res.Bindings[0].RegisteredAt)
		assert.Equal(t, now.Add(time.Minute+time.Hour), res.Bindings[0].ExpiresAt)

		req.CSeq = 1
		assert.Equal(t, 500, applyRegister(res.Bindings, req, testPolicy, now).Status, "out of order")
		req.CallID, req.CSeq = "rebooted", 1
		assert.Equal(t, 200, applyRegister(res.Bindings, req, testPolicy, now).Status, "a new Call-ID starts over")
	})

	t.Run("remove one contact", func(t *testing.T) {
		other := contact("sip:1001@203.0.113.6:5060", "203.0.113.6")
		cur := applyRegister(nil, regReq(pub, other), testPolicy, now).Bindings
		require.Len(t, cur, 2)
		gone := pub
		gone.Expires, gone.HasExpires = 0, true
		req := regReq(gone)
		req.CSeq = 2
		res := applyRegister(cur, req, testPolicy, now)
		require.Len(t, res.Bindings, 1)
		assert.Equal(t, other.URI, res.Bindings[0].Contact)
	})

	t.Run("wildcard", func(t *testing.T) {
		cur := applyRegister(nil, regReq(pub), testPolicy, now).Bindings
		req := regReq(ContactSpec{Wildcard: true})
		req.CSeq = 2
		req.Expires, req.HasExpires = 0, true
		res := applyRegister(cur, req, testPolicy, now)
		assert.Equal(t, 200, res.Status)
		assert.Empty(t, res.Bindings)
		req.Expires = 60
		assert.Equal(t, 400, applyRegister(cur, req, testPolicy, now).Status, "wildcard needs Expires: 0")
	})

	t.Run("SIP leaves the extension's H.323 devices alone", func(t *testing.T) {
		h323 := &Binding{AOR: "1001@crc.daakia.ai", Protocol: ProtocolH323, Contact: "h323:1001@10.0.0.5:1720",
			DeviceID: "ep1", ExpiresAt: now.Add(time.Minute), RegisteredAt: now.Add(-time.Minute)}
		cur := append(applyRegister(nil, regReq(pub), testPolicy, now).Bindings, h323)
		require.Len(t, cur, 2)
		assert.Equal(t, "h323:ep1", h323.Key())
		assert.Len(t, SIPOnly(cur), 1)

		req := regReq(ContactSpec{Wildcard: true})
		req.CSeq = 2
		req.Expires, req.HasExpires = 0, true
		res := applyRegister(cur, req, testPolicy, now)
		require.Equal(t, 200, res.Status)
		require.Len(t, res.Bindings, 1)
		assert.Equal(t, ProtocolH323, res.Bindings[0].Protocol)

		other := contact("sip:1001@203.0.113.9:5060", "203.0.113.9")
		res = applyRegister(cur, regReq(other), testPolicy, now)
		require.Len(t, res.Bindings, 3)
	})

	t.Run("instance replaces the device's previous contact", func(t *testing.T) {
		a := pub
		a.Instance = "urn:uuid:a"
		cur := applyRegister(nil, regReq(a), testPolicy, now).Bindings
		moved := contact("sip:1001@203.0.113.9:5070", "203.0.113.9")
		moved.Instance = "urn:uuid:a"
		req := regReq(moved)
		req.CallID = "after-ip-change"
		res := applyRegister(cur, req, testPolicy, now)
		require.Len(t, res.Bindings, 1)
		assert.Equal(t, moved.URI, res.Bindings[0].Contact)
	})

	t.Run("contact limit drops the oldest", func(t *testing.T) {
		var cur []*Binding
		for i := range 4 {
			c := contact(fmt.Sprintf("sip:1001@203.0.113.%d:5060", 10+i), fmt.Sprintf("203.0.113.%d", 10+i))
			req := regReq(c)
			req.CallID = fmt.Sprintf("dev-%d", i)
			cur = applyRegister(cur, req, testPolicy, now.Add(time.Duration(i)*time.Second)).Bindings
		}
		require.Len(t, cur, 3)
		assert.Equal(t, "sip:1001@203.0.113.11:5060", cur[0].Contact)
	})

	t.Run("query lists bindings", func(t *testing.T) {
		cur := applyRegister(nil, regReq(pub), testPolicy, now).Bindings
		res := applyRegister(cur, regReq(), testPolicy, now)
		assert.Equal(t, 200, res.Status)
		assert.Len(t, res.Bindings, 1)
	})
}

func TestDigestNonce(t *testing.T) {
	d := newDigester("crc.daakia.ai", "secret", 5*time.Minute)
	now := time.Unix(2_000_000, 0)
	d.now = func() time.Time { return now }
	n := d.nonce()
	valid, fresh := d.checkNonce(n)
	assert.True(t, valid)
	assert.True(t, fresh)

	other := newDigester("crc.daakia.ai", "secret", 5*time.Minute)
	other.now = d.now
	valid, _ = other.checkNonce(n)
	assert.True(t, valid, "any node with the same secret accepts it")

	foreign := newDigester("crc.daakia.ai", "other-secret", 5*time.Minute)
	valid, _ = foreign.checkNonce(n)
	assert.False(t, valid)
	flip := func(s string, i int) string {
		c := byte('A')
		if s[i] == 'A' {
			c = 'B'
		}
		return s[:i] + string(c) + s[i+1:]
	}
	valid, _ = d.checkNonce(flip(n, len(n)/2))
	assert.False(t, valid, "tampered")
	// The last character carries unused bits: another spelling of the same bytes is refused,
	// or it would slip past the nonce count replay check as a "new" nonce.
	last := n[len(n)-1]
	for _, c := range "AEIMQUYcgkosw048" { // differ only in the unused low bits
		if byte(c) == last || (strings.IndexByte("ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_", byte(c))>>4) != (strings.IndexByte("ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_", last)>>4) {
			continue
		}
		valid, _ = d.checkNonce(n[:len(n)-1] + string(c))
		assert.False(t, valid, "alternate spelling %q of the same nonce", string(c))
	}

	now = now.Add(6 * time.Minute)
	valid, fresh = d.checkNonce(n)
	assert.True(t, valid)
	assert.False(t, fresh, "expired: stale")

	assert.True(t, d.useNonceCount(n, 1))
	assert.True(t, d.useNonceCount(n, 2))
	assert.False(t, d.useNonceCount(n, 2), "replayed nonce count")
}

func TestHA1AndResponse(t *testing.T) {
	// RFC 7616 §3.9.1 uses HTTP, but the computation is the same for SIP.
	ha1, err := HA1("MD5", "Mufasa", "http-auth@example.org", "Circle of Life")
	require.NoError(t, err)
	cred := &digest.Credentials{
		Username: "Mufasa", Realm: "http-auth@example.org", URI: "/dir/index.html", Algorithm: "MD5",
		Nonce: "7ypf/xlj9XXwfDPEoM4URrv/xwf94BcCAzFZH4GiTo0v", Cnonce: "f2/wE4q74E6zIJEtWaHKaf5wv/H5QzzpXusqGemxURZJ",
		QOP: "auth", Nc: 1,
	}
	got, err := expectedResponse(cred, "GET", ha1)
	require.NoError(t, err)
	assert.Equal(t, "8ca523f5e9506fed4657c9700eebdbec", got)

	ha1, err = HA1("SHA-256", "Mufasa", "http-auth@example.org", "Circle of Life")
	require.NoError(t, err)
	cred.Algorithm = "SHA-256"
	got, err = expectedResponse(cred, "GET", ha1)
	require.NoError(t, err)
	assert.Equal(t, "753927fa0e85d155564e2e272a28d1802ca10daf4496794697cf8db5856cb6c1", got)
}

func TestLimiter(t *testing.T) {
	now := time.Unix(3_000_000, 0)
	l := newLimiter(3, time.Minute, 10*time.Minute)
	l.now = func() time.Time { return now }
	assert.False(t, l.fail("1.2.3.4"))
	assert.False(t, l.fail("1.2.3.4"))
	assert.True(t, l.fail("1.2.3.4"), "third failure bans")
	assert.True(t, l.banned("1.2.3.4"))
	assert.False(t, l.banned("5.6.7.8"))
	l.succeed("1.2.3.4")
	assert.True(t, l.banned("1.2.3.4"), "success does not lift a ban")
	now = now.Add(11 * time.Minute)
	assert.False(t, l.banned("1.2.3.4"), "released")
}

func TestMemStoreExpiry(t *testing.T) {
	s := NewMemStore()
	ctx := context.Background()
	now := time.Unix(4_000_000, 0)
	_, err := s.Update(ctx, "a@x", now, func(cur []*Binding) ([]*Binding, error) {
		return []*Binding{{AOR: "a@x", Contact: "sip:a@1.1.1.1", ExpiresAt: now.Add(time.Minute)}}, nil
	})
	require.NoError(t, err)
	bs, _ := s.Get(ctx, "a@x", now)
	assert.Len(t, bs, 1)
	bs, _ = s.Get(ctx, "a@x", now.Add(2*time.Minute))
	assert.Empty(t, bs, "expired bindings are filtered on read")
}

// fakeTx records responses.
type fakeTx struct{ res []*sip.Response }

func (t *fakeTx) Terminate()                   {}
func (t *fakeTx) Done() <-chan struct{}        { return nil }
func (t *fakeTx) Err() error                   { return nil }
func (t *fakeTx) Acks() <-chan *sip.Request    { return nil }
func (t *fakeTx) Cancels() <-chan *sip.Request { return nil }
func (t *fakeTx) Respond(r *sip.Response) error {
	t.res = append(t.res, r)
	return nil
}
func (t *fakeTx) last() *sip.Response { return t.res[len(t.res)-1] }

func parseReq(t *testing.T, raw, source string) *sip.Request {
	t.Helper()
	msg, err := esip.ParseMessage([]byte(strings.ReplaceAll(raw, "\n", "\r\n")))
	require.NoError(t, err)
	req := msg.(*esip.Request)
	req.SetSource(source)
	return req
}

func register(user string, cseq int, contact, expires, authz string) string {
	s := fmt.Sprintf(`REGISTER sip:crc.daakia.ai SIP/2.0
Via: SIP/2.0/UDP 192.168.1.9:5060;branch=z9hG4bK-%d;rport
Max-Forwards: 70
From: "Room A" <sip:%s@crc.daakia.ai>;tag=t1
To: <sip:%s@crc.daakia.ai>
Call-ID: reg-%s
CSeq: %d REGISTER
Contact: %s
Expires: %s
User-Agent: PolycomStudioX30/4.7.2
`, cseq, user, user, user, cseq, contact, expires)
	if authz != "" {
		s += "Authorization: " + authz + "\n"
	}
	return s + "Content-Length: 0\n\n"
}

// answer computes the client's digest response to a challenge, as a client reusing the
// nonce would: each use takes the next nonce count.
func answer(t *testing.T, chal, method, uri, user, password string) string {
	t.Helper()
	c, err := digest.ParseChallenge(chal)
	require.NoError(t, err)
	nonceUses[c.Nonce]++
	cred, err := digest.Digest(c, digest.Options{Method: method, URI: uri, Username: user, Password: password, Count: nonceUses[c.Nonce]})
	require.NoError(t, err)
	return cred.String()
}

var nonceUses = map[string]int{}

func newTestRegistrar(t *testing.T, auth Authenticator, algs ...string) *Registrar {
	t.Helper()
	conf := config.Config{Registrar: config.RegistrarConfig{Enabled: true, Domain: "crc.daakia.ai", Aliases: []string{"148.113.58.122"}}}
	conf.Registrar.Auth.Algorithms = algs
	require.NoError(t, conf.Init())
	r, err := New(conf.Registrar, "NE_test", "api-secret", NewMemStore(), logger.GetLogger())
	require.NoError(t, err)
	if auth != nil {
		r.auth = auth
	}
	return r
}

type passwordAuth map[string]string

func (p passwordAuth) Lookup(_ context.Context, req AuthRequest) (AuthResult, error) {
	pw, ok := p[req.Username]
	return AuthResult{Allowed: ok, Password: pw}, nil
}

func TestHandleRegister(t *testing.T) {
	ctx := context.Background()
	r := newTestRegistrar(t, passwordAuth{"1001": "pw"}, "MD5", "SHA-256")
	src := "106.222.209.124:3981"
	contactURI := "<sip:1001@192.168.1.9:5060>"

	tx := &fakeTx{}
	r.HandleRegister(ctx, parseReq(t, register("1001", 1, contactURI, "3600", ""), src), tx)
	res := tx.last()
	require.Equal(t, sip.StatusUnauthorized, res.StatusCode)
	chals := res.GetHeaders("WWW-Authenticate")
	require.Len(t, chals, 2, "MD5 and SHA-256")
	assert.Contains(t, chals[0].Value(), "algorithm=MD5")
	assert.Contains(t, chals[1].Value(), "algorithm=SHA-256")

	// Wrong password: challenged again.
	authz := answer(t, chals[0].Value(), "REGISTER", "sip:crc.daakia.ai", "1001", "nope")
	tx = &fakeTx{}
	r.HandleRegister(ctx, parseReq(t, register("1001", 2, contactURI, "3600", authz), src), tx)
	assert.Equal(t, sip.StatusUnauthorized, tx.last().StatusCode)

	// Right password, SHA-256.
	authz = answer(t, chals[1].Value(), "REGISTER", "sip:crc.daakia.ai", "1001", "pw")
	tx = &fakeTx{}
	r.HandleRegister(ctx, parseReq(t, register("1001", 3, contactURI, "3600", authz), src), tx)
	res = tx.last()
	require.Equal(t, sip.StatusOK, res.StatusCode)
	contacts := res.GetHeaders("Contact")
	require.Len(t, contacts, 1)
	assert.Contains(t, contacts[0].Value(), "expires=120", "private contact behind NAT: short expiry")
	require.NotNil(t, res.GetHeader("Date"))

	bs, err := r.Lookup(ctx, "1001")
	require.NoError(t, err)
	require.Len(t, bs, 1)
	assert.Equal(t, src, bs[0].Received)
	assert.Equal(t, "PolycomStudioX30/4.7.2", bs[0].UserAgent)
	assert.Equal(t, "Room A", bs[0].DisplayName)
	addr, tr, ok := DestinationOf(bs[0])
	assert.True(t, ok)
	assert.Equal(t, src, addr)
	assert.Equal(t, "udp", tr)

	// Replaying the same credentials (same nonce count) is refused.
	tx = &fakeTx{}
	r.HandleRegister(ctx, parseReq(t, register("1001", 4, contactURI, "3600", authz), src), tx)
	assert.Equal(t, sip.StatusUnauthorized, tx.last().StatusCode)

	// Registering someone else's address is forbidden: 1001 authenticates for AOR 1002.
	tx = &fakeTx{}
	authz = answer(t, chals[1].Value(), "REGISTER", "sip:crc.daakia.ai", "1001", "pw")
	r.HandleRegister(ctx, parseReq(t, register("1002", 4, contactURI, "3600", authz), src), tx)
	assert.Equal(t, sip.StatusForbidden, tx.last().StatusCode)

	// Another domain.
	tx = &fakeTx{}
	r.HandleRegister(ctx, parseReq(t, strings.ReplaceAll(register("1001", 5, contactURI, "3600", ""), "crc.daakia.ai", "example.com"), src), tx)
	assert.Equal(t, sip.StatusNotFound, tx.last().StatusCode)

	// Unregister everything.
	tx = &fakeTx{}
	authz = answer(t, chals[1].Value(), "REGISTER", "sip:crc.daakia.ai", "1001", "pw")
	r.HandleRegister(ctx, parseReq(t, register("1001", 6, "*", "0", authz), src), tx)
	assert.Equal(t, sip.StatusOK, tx.last().StatusCode)
	bs, _ = r.Lookup(ctx, "1001")
	assert.Empty(t, bs)
}

func TestHandleRegisterAcceptAllAndLimits(t *testing.T) {
	ctx := context.Background()
	r := newTestRegistrar(t, nil) // accept_all
	src := "203.0.113.5:5060"
	tx := &fakeTx{}
	r.HandleRegister(ctx, parseReq(t, register("2001", 1, "<sip:2001@203.0.113.5:5060>", "30", ""), src), tx)
	chal := tx.last().GetHeaders("WWW-Authenticate")[0].Value()

	authz := answer(t, chal, "REGISTER", "sip:crc.daakia.ai", "2001", "anything")
	tx = &fakeTx{}
	r.HandleRegister(ctx, parseReq(t, register("2001", 2, "<sip:2001@203.0.113.5:5060>", "30", authz), src), tx)
	res := tx.last()
	assert.Equal(t, sip.StatusIntervalToBrief, res.StatusCode)
	assert.Equal(t, "60", res.GetHeader("Min-Expires").Value())

	authz = answer(t, chal, "REGISTER", "sip:crc.daakia.ai", "2001", "anything-else")
	tx = &fakeTx{}
	r.HandleRegister(ctx, parseReq(t, register("2001", 3, "<sip:2001@203.0.113.5:5060>", "600", authz), src), tx)
	assert.Equal(t, sip.StatusOK, tx.last().StatusCode, "accept_all takes any password")
	assert.Contains(t, tx.last().GetHeader("Contact").Value(), "expires=600")

	// Too many failures ban the source.
	strict := newTestRegistrar(t, passwordAuth{"3001": "pw"})
	for i := range 10 {
		tx = &fakeTx{}
		bad := answer(t, chal, "REGISTER", "sip:crc.daakia.ai", "3001", "guess")
		strict.HandleRegister(ctx, parseReq(t, register("3001", 10+i, "<sip:3001@1.2.3.4>", "600", bad), "198.51.100.7:5060"), tx)
	}
	assert.Equal(t, sip.StatusForbidden, tx.last().StatusCode)
	tx = &fakeTx{}
	strict.HandleRegister(ctx, parseReq(t, register("3001", 30, "<sip:3001@1.2.3.4>", "600", ""), "198.51.100.7:5060"), tx)
	assert.Equal(t, sip.StatusForbidden, tx.last().StatusCode, "banned before any challenge")
}

func TestDefaultChallengeIsMD5Only(t *testing.T) {
	// Polycom endpoints answer the last challenge offered and give up on SHA-256.
	r := newTestRegistrar(t, nil)
	tx := &fakeTx{}
	r.HandleRegister(context.Background(), parseReq(t, register("1001", 1, "<sip:1001@1.2.3.4>", "300", ""), "1.2.3.4:5060"), tx)
	assert.Equal(t, "Unauthorized", tx.last().Reason, "endpoints drop a status line without a reason phrase")
	assert.Contains(t, tx.last().StartLine(), "401 Unauthorized")
	chals := tx.last().GetHeaders("WWW-Authenticate")
	require.Len(t, chals, 1)
	assert.Contains(t, chals[0].Value(), "algorithm=MD5")
	assert.Contains(t, chals[0].Value(), `qop="auth"`)
}

func TestAcceptAllLoginDiffersFromAddress(t *testing.T) {
	// A Poly with sign-in address "daakia" and user name (login) "7777".
	ctx := context.Background()
	r := newTestRegistrar(t, nil)
	src := "106.222.209.124:22847"
	tx := &fakeTx{}
	r.HandleRegister(ctx, parseReq(t, register("daakia", 1, "<sip:daakia@106.222.209.124:22847;transport=udp>", "300", ""), src), tx)
	chal := tx.last().GetHeaders("WWW-Authenticate")[0].Value()
	authz := answer(t, chal, "REGISTER", "sip:crc.daakia.ai", "7777", "whatever")
	tx = &fakeTx{}
	r.HandleRegister(ctx, parseReq(t, register("daakia", 2, "<sip:daakia@106.222.209.124:22847;transport=udp>", "300", authz), src), tx)
	require.Equal(t, sip.StatusOK, tx.last().StatusCode)
	bs, err := r.Lookup(ctx, "daakia")
	require.NoError(t, err)
	assert.Len(t, bs, 1, "registered under the address it asked for")

	// Its calls come from that address too.
	inv := parseReq(t, `INVITE sip:1002@crc.daakia.ai SIP/2.0
Via: SIP/2.0/UDP 192.168.1.9:5060;branch=z9hG4bK-x
Max-Forwards: 70
From: "daakia" <sip:daakia@crc.daakia.ai>;tag=p
To: <sip:1002@crc.daakia.ai>
Call-ID: inv-poly
CSeq: 1 INVITE
Contact: <sip:daakia@106.222.209.124:22847>
Content-Length: 0

`, src)
	tx = &fakeTx{}
	_, ok := r.AuthenticateCall(ctx, inv, tx)
	require.False(t, ok)
	chal = tx.last().GetHeaders("Proxy-Authenticate")[0].Value()
	inv.AppendHeader(sip.NewHeader("Proxy-Authorization", answer(t, chal, "INVITE", "sip:1002@crc.daakia.ai", "7777", "x")))
	tx = &fakeTx{}
	c, ok := r.AuthenticateCall(ctx, inv, tx)
	require.True(t, ok)
	assert.Equal(t, "daakia", c.Extension)
}

func TestAuthenticateCall(t *testing.T) {
	ctx := context.Background()
	r := newTestRegistrar(t, passwordAuth{"1001": "pw"})
	invite := func(authz string) *sip.Request {
		s := `INVITE sip:1002@crc.daakia.ai SIP/2.0
Via: SIP/2.0/TCP 192.168.1.9:5060;branch=z9hG4bK-inv
Max-Forwards: 70
From: "Room A" <sip:1001@crc.daakia.ai>;tag=a
To: <sip:1002@crc.daakia.ai>
Call-ID: inv-1
CSeq: 1 INVITE
Contact: <sip:1001@192.168.1.9:5060;transport=tcp>
`
		if authz != "" {
			s += "Proxy-Authorization: " + authz + "\n"
		}
		return parseReq(t, s+"Content-Length: 0\n\n", "106.222.209.124:3981")
	}
	tx := &fakeTx{}
	_, ok := r.AuthenticateCall(ctx, invite(""), tx)
	require.False(t, ok)
	require.Equal(t, sip.StatusProxyAuthRequired, tx.last().StatusCode)
	chal := tx.last().GetHeaders("Proxy-Authenticate")[0].Value()

	tx = &fakeTx{}
	c, ok := r.AuthenticateCall(ctx, invite(answer(t, chal, "INVITE", "sip:1002@crc.daakia.ai", "1001", "pw")), tx)
	require.True(t, ok)
	assert.Empty(t, tx.res)
	assert.Equal(t, Caller{Extension: "1001", DisplayName: "Room A"}, c)

	tx = &fakeTx{}
	_, ok = r.AuthenticateCall(ctx, invite(answer(t, chal, "REGISTER", "sip:1002@crc.daakia.ai", "1001", "pw")), tx)
	assert.False(t, ok, "a response computed for another method is rejected")
}

func TestSplitHeaderList(t *testing.T) {
	assert.Equal(t, []string{`"A, B" <sip:a@x>;expires=1`, `<sip:b@y;lr>`},
		splitHeaderList(`"A, B" <sip:a@x>;expires=1, <sip:b@y;lr>`))
	assert.Equal(t, []string{"*"}, splitHeaderList("*"))
}

func TestExtensionOfRequestURI(t *testing.T) {
	r := newTestRegistrar(t, nil)
	ext, ok := r.ExtensionOf(sip.Uri{User: "1002", Host: "crc.daakia.ai"})
	assert.True(t, ok)
	assert.Equal(t, "1002", ext)
	_, ok = r.ExtensionOf(sip.Uri{User: "1002", Host: "148.113.58.122"})
	assert.True(t, ok, "an alias")
	_, ok = r.ExtensionOf(sip.Uri{User: "1002", Host: "example.com"})
	assert.False(t, ok, "another domain's 1002 is not ours")
	_, ok = r.ExtensionOf(sip.Uri{Host: "crc.daakia.ai"})
	assert.False(t, ok, "no user: not an extension")

	_, ok = r.ExtensionOf(sip.Uri{User: "1002", Host: "10.1.3.210"})
	assert.False(t, ok)
	r.AddAlias("10.1.3.210")
	_, ok = r.ExtensionOf(sip.Uri{User: "1002", Host: "10.1.3.210"})
	assert.True(t, ok, "the node's own IP, added at startup")
}

func TestIsRegisteredSource(t *testing.T) {
	ctx := context.Background()
	r := newTestRegistrar(t, nil)
	src := "198.51.100.7:5060"
	tx := &fakeTx{}
	r.HandleRegister(ctx, parseReq(t, register("2002", 1, "<sip:2002@198.51.100.7:5060>", "300", ""), src), tx)
	chal := tx.last().GetHeaders("WWW-Authenticate")[0].Value()
	tx = &fakeTx{}
	r.HandleRegister(ctx, parseReq(t, register("2002", 2, "<sip:2002@198.51.100.7:5060>", "300", answer(t, chal, "REGISTER", "sip:crc.daakia.ai", "2002", "x")), src), tx)
	require.Equal(t, sip.StatusOK, tx.last().StatusCode)

	// A phone with no SIP domain puts its own IP in From.
	inv := func(source string) *sip.Request {
		return parseReq(t, `INVITE sip:1001@148.113.58.122 SIP/2.0
Via: SIP/2.0/UDP 198.51.100.7:5060;branch=z9hG4bK-y
Max-Forwards: 70
From: <sip:2002@198.51.100.7>;tag=c
To: <sip:1001@148.113.58.122>
Call-ID: inv-cisco
CSeq: 1 INVITE
Content-Length: 0

`, source)
	}
	assert.True(t, r.IsRegisteredSource(ctx, "2002", inv("198.51.100.7:40000")), "same IP, any port")
	assert.False(t, r.IsRegisteredSource(ctx, "2002", inv("203.0.113.1:5060")), "someone else claiming 2002")
	assert.False(t, r.IsRegisteredSource(ctx, "2003", inv("198.51.100.7:5060")), "not registered")
}

func TestAliasUser(t *testing.T) {
	const testDomain = "crc.daakia.ai"
	r := newTestRegistrar(t, nil) // its alias is 148.113.58.122
	for _, c := range []struct {
		alias, user string
		ours        bool
	}{
		{"52798953", "52798953", true},
		{"my-test-room", "my-test-room", true},
		{"52798953@" + testDomain, "52798953", true},
		{"52798953@" + strings.ToUpper(testDomain), "52798953", true},
		{"h323:52798953@148.113.58.122", "52798953", true},
		{"sip:1001@148.113.58.122:5060", "1001", true},
		{"1001@other.example.com", "1001@other.example.com", false},
		{"@" + testDomain, "@" + testDomain, false},
		{"", "", false},
	} {
		user, ours := r.AliasUser(c.alias)
		assert.Equal(t, c.user, user, c.alias)
		assert.Equal(t, c.ours, ours, c.alias)
	}
}
