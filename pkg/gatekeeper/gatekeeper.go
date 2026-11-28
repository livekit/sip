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

// Package gatekeeper is an H.323 gatekeeper: H.323 endpoints discover it, register their aliases
// with it and keep their registration alive over H.225.0 RAS (UDP 1719).
//
// It is the H.323 front end of the registrar (pkg/registrar): an endpoint registers an extension
// of the registrar's domain, e.g. E.164 1001 becomes 1001@crc.daakia.ai, stored as a binding of
// protocol h323 next to the extension's SIP devices. Accounts, the H.235 password checks and
// brute-force bans go through the registrar.
//
// Registered endpoints may call rooms: their admission requests point them at our H.225.0
// call signalling port (pkg/h323/call), where the call joins the room through the SIP service's
// pipeline. Calls to endpoints are placed by the SIP service: Reach opens their call signalling
// connection, directly or, behind NAT, by asking them to connect to us (H.460.18).
package gatekeeper

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hashicorp/golang-lru/v2/expirable"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/livekit/protocol/logger"

	"github.com/livekit/sip/pkg/config"
	"github.com/livekit/sip/pkg/h323/h225"
	"github.com/livekit/sip/pkg/h323/h235"
	"github.com/livekit/sip/pkg/h323/per"
	"github.com/livekit/sip/pkg/registrar"
)

const (
	// DiscoveryGroup is the multicast address of gatekeeper discovery (H.225.0 §7.7).
	DiscoveryGroup = "224.0.1.41:1718"
	// maxInFlight bounds the RAS requests handled at once.
	maxInFlight = 256
	// requestTimeout bounds the handling of one request (account lookups, store updates).
	requestTimeout = 5 * time.Second
	// replayCacheSize bounds the H.235 tokens remembered against replays.
	replayCacheSize = 100000
)

var rasMessages = prometheus.NewCounterVec(prometheus.CounterOpts{
	Namespace: "livekit",
	Subsystem: "sip",
	Name:      "h323_ras_total",
	Help:      "H.323 RAS requests handled by the gatekeeper, by message and outcome",
}, []string{"message", "result"})

func init() {
	if err := prometheus.Register(rasMessages); err != nil {
		var are prometheus.AlreadyRegisteredError
		if errors.As(err, &are) {
			rasMessages = are.ExistingCollector.(*prometheus.CounterVec)
		}
	}
}

// Server is the gatekeeper.
type Server struct {
	conf   config.GatekeeperConfig
	reg    *registrar.Registrar
	eps    EndpointStore
	log    logger.Logger
	now    func() time.Time
	newID  func() string
	replay *expirable.LRU[string, string]

	// rasAddr is the address endpoints are told to reach us at.
	rasAddr netip.AddrPort
	// admitted are calls admitted by ARQ, by call identifier, until their Setup arrives.
	admitted *expirable.LRU[h225.GUID, admission]
	// placed are calls we place to endpoints, by call identifier, for their answering ARQ.
	placed *expirable.LRU[h225.GUID, string]
	// reach tracks calls being announced to endpoints behind NAT (H.460.18).
	reach reachTable

	mu     sync.Mutex
	conn   *net.UDPConn
	mconn  *net.UDPConn
	sem    chan struct{}
	wg     sync.WaitGroup
	closed atomic.Bool
	ctx    context.Context
	cancel context.CancelFunc
}

// New creates the gatekeeper of a registrar, whose config enables it.
func New(reg *registrar.Registrar, eps EndpointStore, log logger.Logger) (*Server, error) {
	conf := reg.Config().H323
	if !conf.Enabled {
		return nil, errors.New("gatekeeper: not enabled")
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Server{
		conf:     conf,
		reg:      reg,
		eps:      eps,
		log:      log.WithComponent("gatekeeper"),
		now:      reg.Now,
		newID:    newEndpointID,
		replay:   expirable.NewLRU[string, string](replayCacheSize, nil, 2*conf.TimestampWindow),
		admitted: expirable.NewLRU[h225.GUID, admission](admissionCacheSize, nil, admissionTTL),
		placed:   expirable.NewLRU[h225.GUID, string](admissionCacheSize, nil, placedTTL),
		reach:    newReachTable(),
		sem:      make(chan struct{}, maxInFlight),
		ctx:      ctx,
		cancel:   cancel,
	}, nil
}

func newEndpointID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// GatekeeperID is the gatekeeperIdentifier sent to endpoints.
func (s *Server) GatekeeperID() string { return s.conf.GatekeeperID }

// Start listens for RAS on bind (any address when invalid) and the configured port.
// advertise is the address endpoints reach us at, sent in GCF.
func (s *Server) Start(bind, advertise netip.Addr) error {
	laddr := &net.UDPAddr{Port: s.conf.RASPort}
	if bind.IsValid() && !bind.IsUnspecified() {
		laddr.IP = bind.AsSlice()
	}
	conn, err := net.ListenUDP("udp", laddr)
	if err != nil {
		return fmt.Errorf("gatekeeper: listen on RAS port: %w", err)
	}
	port := uint16(conn.LocalAddr().(*net.UDPAddr).Port)
	if !advertise.IsValid() {
		advertise = bind
	}
	s.mu.Lock()
	s.conn = conn
	s.rasAddr = netip.AddrPortFrom(advertise, port)
	s.mu.Unlock()
	s.wg.Add(1)
	go s.serve(conn, false)

	if s.conf.MulticastDiscovery {
		gaddr, _ := net.ResolveUDPAddr("udp4", DiscoveryGroup)
		mconn, err := net.ListenMulticastUDP("udp4", nil, gaddr)
		if err != nil {
			s.log.Warnw("cannot join the gatekeeper discovery group", err, "group", DiscoveryGroup)
		} else {
			s.mu.Lock()
			s.mconn = mconn
			s.mu.Unlock()
			s.wg.Add(1)
			go s.serve(mconn, true)
		}
	}
	s.log.Infow("H.323 gatekeeper listening", "ras", conn.LocalAddr().String(), "advertised", s.rasAddr.String(),
		"gatekeeperID", s.conf.GatekeeperID, "multicastDiscovery", s.mconn != nil)
	return nil
}

// LocalAddr is the address the RAS socket is bound to.
func (s *Server) LocalAddr() netip.AddrPort {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.conn == nil {
		return netip.AddrPort{}
	}
	return s.conn.LocalAddr().(*net.UDPAddr).AddrPort()
}

// Stop closes the sockets and waits for requests in progress.
func (s *Server) Stop() {
	if s.closed.Swap(true) {
		return
	}
	s.mu.Lock()
	for _, c := range []*net.UDPConn{s.conn, s.mconn} {
		if c != nil {
			_ = c.Close()
		}
	}
	s.mu.Unlock()
	s.wg.Wait()
	s.cancel()
}

func (s *Server) serve(conn *net.UDPConn, multicast bool) {
	defer s.wg.Done()
	buf := make([]byte, 65536)
	for {
		n, src, err := conn.ReadFromUDPAddrPort(buf)
		if err != nil {
			if s.closed.Load() {
				return
			}
			s.log.Warnw("RAS read failed", err)
			time.Sleep(10 * time.Millisecond)
			continue
		}
		select {
		case s.sem <- struct{}{}:
		default:
			s.log.Warnw("RAS overloaded, dropping a request", nil, "source", src.String())
			continue
		}
		pkt := append([]byte(nil), buf[:n]...)
		s.wg.Add(1)
		go func() {
			defer func() { <-s.sem; s.wg.Done() }()
			ctx, cancel := context.WithTimeout(s.ctx, requestTimeout)
			defer cancel()
			resp, dst := s.Handle(ctx, pkt, src, multicast)
			if resp == nil {
				return
			}
			s.mu.Lock()
			out := s.conn
			s.mu.Unlock()
			if _, err := out.WriteToUDPAddrPort(resp, dst); err != nil && !s.closed.Load() {
				s.log.Warnw("RAS send failed", err, "destination", dst.String())
			}
		}()
	}
}

// Handle answers one RAS datagram from src. It returns the response to send, and where to send
// it; nil when nothing is to be answered.
func (s *Server) Handle(ctx context.Context, raw []byte, src netip.AddrPort, multicast bool) ([]byte, netip.AddrPort) {
	src = netip.AddrPortFrom(src.Addr().Unmap(), src.Port())
	msg, err := h225.Decode(raw)
	if err != nil {
		s.log.Debugw("undecodable RAS message", "source", src.String(), "error", err.Error(), "size", len(raw))
		rasMessages.WithLabelValues("invalid", "dropped").Inc()
		return nil, src
	}
	var (
		resp h225.Message
		sign *signer
		dst  = src
	)
	switch m := msg.(type) {
	case *h225.GatekeeperRequest:
		resp = s.onGRQ(m, src, multicast)
		if multicast && m.RASAddress.IsValid() && !m.RASAddress.Addr().IsUnspecified() {
			dst = m.RASAddress.AddrPort
		}
	case *h225.RegistrationRequest:
		if multicast {
			return nil, src
		}
		if m.KeepAlive {
			resp, sign = s.onKeepAlive(ctx, m, raw, src)
		} else {
			resp, sign = s.onRRQ(ctx, m, raw, src)
		}
	case *h225.UnregistrationRequest:
		if multicast {
			return nil, src
		}
		resp, sign = s.onURQ(ctx, m, raw, src)
	case *h225.AdmissionRequest:
		if multicast {
			return nil, src
		}
		resp = s.onARQ(ctx, m, raw, src)
	case *h225.DisengageRequest:
		if multicast {
			return nil, src
		}
		resp = s.onDRQ(m, src)
	case *h225.BandwidthRequest:
		if multicast {
			return nil, src
		}
		resp = s.onBRQ(m)
	case *h225.ServiceControlResponse:
		if !multicast {
			s.onSCR(m, src)
		}
		return nil, src
	case *h225.Other:
		if multicast {
			return nil, src
		}
		resp = s.onOther(m, raw, src)
	default:
		// Confirmations and rejections: we send no requests that would be answered.
		rasMessages.WithLabelValues(msg.Tag().String(), "ignored").Inc()
		return nil, src
	}
	if resp == nil {
		return nil, src
	}
	rasMessages.WithLabelValues(msg.Tag().String(), resp.Tag().String()).Inc()
	out, err := h225.Encode(resp)
	if err != nil {
		s.log.Errorw("cannot encode RAS response", err, "response", resp.Tag().String())
		return nil, src
	}
	if sign != nil {
		if err := h235.SignAnnexD(out, sign.password); err != nil {
			s.log.Warnw("cannot sign RAS response", err)
		}
	}
	return out, dst
}

// ----------------------------------------------------------------------------------------------
// Discovery

func (s *Server) onGRQ(m *h225.GatekeeperRequest, src netip.AddrPort, multicast bool) h225.Message {
	log := s.log.WithValues("source", src.String(), "aliases", aliasStrings(m.EndpointAlias))
	if m.GatekeeperID != "" && m.GatekeeperID != s.conf.GatekeeperID {
		if multicast {
			return nil // looking for another gatekeeper
		}
		// Unicast to us: we are the gatekeeper at this address, whatever it was told to expect.
		log.Infow("GRQ names another gatekeeper, answering anyway", "requested", m.GatekeeperID, "ours", s.conf.GatekeeperID)
	}
	if len(m.ProtocolID) != 6 || m.ProtocolID[5] < 2 {
		log.Infow("GRQ from an H.323 version 1 endpoint, rejected", "protocol", m.ProtocolID.String())
		return &h225.GatekeeperReject{RequestSeqNum: m.RequestSeqNum, GatekeeperID: s.conf.GatekeeperID, Reason: h225.GRJInvalidRevision}
	}
	gcf := &h225.GatekeeperConfirm{
		RequestSeqNum: m.RequestSeqNum,
		GatekeeperID:  s.conf.GatekeeperID,
		RASAddress:    h225.NewTransportAddress(s.rasAddr),
		AuthMode:      -1,
	}
	if s.reg.Config().Auth.Mode != config.RegistrarAuthAcceptAll {
		// Tell the endpoint which password token to use, among those it offers: H.235.1 over
		// the MD5 password hash.
		var pick per.OID
		for _, o := range m.AlgorithmOIDs {
			switch {
			case len(o) == len(h235.OIDAnnexDU) && o[len(o)-1] == 6 && o[3] == 235:
				pick = o
			case o.Equal(h235.OIDMD5) && pick == nil:
				pick = o
			}
		}
		if pick != nil {
			gcf.AuthMode, gcf.AlgorithmOID = h225.AuthPwdHash, pick
		}
	}
	log.Debugw("GRQ answered", "endpointType", m.EndpointType.Kind())
	return gcf
}

// ----------------------------------------------------------------------------------------------
// Authentication

// signer signs a response with H.235.1, when the request was signed that way.
type signer struct {
	password string
}

// authOutcome is the result of checking a request's H.235 token.
type authOutcome struct {
	username string
	account  registrar.AuthResult
	cred     *h235.Credential
	// verified is true when a token was checked against the account's password.
	verified bool
	sign     *signer
	// reject is the reason to refuse the request, when non-empty.
	reject  string
	lookupE bool // the account service failed: answer "resource unavailable"
}

// authenticate checks a request's H.235 tokens. fallbackUser names the endpoint when the
// tokens do not (no token, accept_all).
func (s *Server) authenticate(ctx context.Context, log logger.Logger, tokens []h225.CryptoH323Token, raw []byte, src netip.AddrPort, fallbackUser, vendor string) authOutcome {
	ip := src.Addr().String()
	cred, credErr := h235.Find(tokens, raw)
	out := authOutcome{username: fallbackUser, cred: cred}
	if cred != nil && cred.Username != "" {
		out.username = cred.Username
	}
	if s.reg.Banned(ip, out.username) {
		out.reject = "banned"
		return out
	}
	res, err := s.reg.LookupAccount(ctx, registrar.AuthRequest{
		Username:  out.username,
		SourceIP:  ip,
		UserAgent: vendor,
		Method:    "RRQ",
	})
	if err != nil {
		log.Warnw("gatekeeper account lookup failed", err)
		out.reject, out.lookupE = "account lookup failed", true
		return out
	}
	out.account = res
	fail := func(why string) authOutcome {
		banned := s.reg.AuthFailed(ip, out.username)
		log.Infow("H.323 authentication failed", "reason", why, "username", out.username, "mechanism", mechanismOf(cred), "banned", banned)
		out.reject = why
		return out
	}
	if !res.Allowed {
		return fail("account not allowed")
	}
	if res.AcceptAnyResponse {
		return out
	}
	switch {
	case cred == nil && errors.Is(credErr, h235.ErrMalformed):
		return fail("malformed H.235 token")
	case cred == nil:
		return fail("no H.235 password token")
	case res.Password == "":
		log.Warnw("account has no plain password, which H.235 needs", nil, "username", out.username)
		return fail("no password for H.235")
	}
	now := s.now().Unix()
	if d := now - int64(cred.TimeStamp); d > int64(s.conf.TimestampWindow/time.Second) || -d > int64(s.conf.TimestampWindow/time.Second) {
		return fail("token timestamp outside the window (clock skew " + strconv.FormatInt(d, 10) + "s)")
	}
	if err := cred.Verify(res.Password); err != nil {
		return fail(err.Error())
	}
	// A token belongs to the address that first sent it. The same endpoint legitimately sends a
	// token again: RAS retransmits requests unchanged, and an MD5 token covers only the alias,
	// password and second, so two requests in the same second share it.
	key := cred.ReplayKey()
	if prev, ok := s.replay.Get(key); ok && prev != ip {
		return fail("token replayed from another address")
	}
	s.replay.Add(key, ip)
	s.reg.AuthSucceeded(ip, out.username)
	out.verified = true
	if cred.Mechanism == h235.MechanismAnnex {
		out.sign = &signer{password: res.Password}
	}
	return out
}

func mechanismOf(c *h235.Credential) string {
	if c == nil {
		return "none"
	}
	return string(c.Mechanism)
}

// annexToken is the H.235.1 token of a response to an endpoint that signed its request.
func (s *Server) annexToken(o authOutcome) []h225.CryptoH323Token {
	if o.sign == nil {
		return nil
	}
	var rnd [4]byte
	_, _ = rand.Read(rnd[:])
	r := int64(rnd[0]&0x7f)<<24 | int64(rnd[1])<<16 | int64(rnd[2])<<8 | int64(rnd[3])
	return []h225.CryptoH323Token{h235.AnnexDToken(o.cred.Version, s.conf.GatekeeperID, o.cred.Username, uint32(s.now().Unix()), r)}
}

// ----------------------------------------------------------------------------------------------
// Registration

func rrj(m *h225.RegistrationRequest, gkID string, reason int) *h225.RegistrationReject {
	return &h225.RegistrationReject{RequestSeqNum: m.RequestSeqNum, GatekeeperID: gkID, Reason: reason}
}

func aliasStrings(as []h225.AliasAddress) []string {
	out := make([]string, len(as))
	for i, a := range as {
		out[i] = a.String()
	}
	return out
}

// usernameOf names an endpoint that sent no token: its name alias, else its first alias.
func usernameOf(as []h225.AliasAddress) string {
	for _, a := range as {
		if a.Kind == h225.AliasH323ID {
			return a.Value
		}
	}
	if len(as) > 0 {
		return h235.AliasString(as[0])
	}
	return ""
}

func (s *Server) onRRQ(ctx context.Context, m *h225.RegistrationRequest, raw []byte, src netip.AddrPort) (h225.Message, *signer) {
	vendor := m.EndpointVendor.String()
	log := s.log.WithValues("source", src.String(), "aliases", aliasStrings(m.TerminalAlias), "userAgent", vendor)
	gk := s.conf.GatekeeperID

	callSignal := firstIP(m.CallSignalAddress)
	if !callSignal.IsValid() {
		log.Infow("RRQ without an IP call signalling address, rejected")
		return rrj(m, gk, h225.RRJInvalidCallSignalAddress), nil
	}
	auth := s.authenticate(ctx, log, m.CryptoTokens, raw, src, usernameOf(m.TerminalAlias), vendor)
	if auth.reject != "" {
		if auth.lookupE {
			return rrj(m, gk, h225.RRJResourceUnavailable), nil
		}
		return rrj(m, gk, h225.RRJSecurityDenial), nil
	}

	ext := auth.account.Extension
	if ext == "" && !auth.account.AcceptAnyResponse && ValidExtension(auth.username) {
		ext = auth.username
	}
	if ext == "" {
		ext = extensionFromAliases(m.TerminalAlias)
	}
	if ext == "" {
		log.Infow("RRQ without an alias usable as an extension, rejected")
		return rrj(m, gk, h225.RRJInvalidAlias), nil
	}
	log = log.WithValues("extension", ext)

	now := s.now()
	ras := firstIP(m.RASAddress)
	natted := behindNAT(ras, src)
	h46018 := m.FeatureSet.Has(h225.FeatureH46018)
	ttl := grantTTL(s.conf, m.TimeToLive, natted, h46018)

	// An endpoint re-registering in full keeps its identifier.
	id := ""
	if m.EndpointID != "" {
		if ep, err := s.eps.Get(ctx, m.EndpointID, now); err == nil && ep != nil {
			if ep.Extension == ext {
				id = ep.ID
			} else if a, err := netip.ParseAddrPort(ep.Source); err == nil && a.Addr() == src.Addr() {
				// The device now registers another extension: free the one it had.
				s.unbind(ctx, log, ep)
			}
		}
	}
	dn := auth.account.DisplayName
	if dn == "" {
		dn = displayName(m.TerminalAlias)
	}
	reg := registration{
		AOR:         registrar.AOR(ext, s.reg.Domain()),
		Extension:   ext,
		EndpointID:  id,
		CallSignal:  callSignal,
		Source:      src,
		TTL:         ttl,
		NodeID:      s.reg.NodeID(),
		UserAgent:   vendor,
		DisplayName: dn,
	}
	var replaced []string
	bindings, err := s.reg.UpdateBindings(ctx, ext, now, func(cur []*registrar.Binding) ([]*registrar.Binding, error) {
		reg.EndpointID = id
		if reg.EndpointID == "" {
			// The same device registering again (a retransmitted RRQ whose RCF was lost, or a
			// reboot) keeps its identifier, so an RCF that arrives late is still valid.
			contact := contactOf(ext, callSignal)
			for _, c := range cur {
				if c.Protocol == registrar.ProtocolH323 && c.Contact == contact {
					reg.EndpointID = c.DeviceID
				}
			}
		}
		if reg.EndpointID == "" {
			reg.EndpointID = s.newID()
		}
		var next []*registrar.Binding
		next, replaced = applyRRQ(cur, reg, s.reg.Config().MaxContacts, now)
		return next, nil
	})
	id = reg.EndpointID
	if err != nil {
		log.Warnw("cannot store H.323 registration", err)
		return rrj(m, gk, h225.RRJResourceUnavailable), nil
	}
	ep := &Endpoint{
		ID:           id,
		Extension:    ext,
		Aliases:      aliasStrings(m.TerminalAlias),
		CallSignal:   callSignal.String(),
		RAS:          ras.String(),
		Source:       src.String(),
		H46018:       h46018,
		NATed:        natted,
		Username:     auth.username,
		TTL:          ttl,
		NodeID:       s.reg.NodeID(),
		RegisteredAt: now,
		ExpiresAt:    now.Add(time.Duration(ttl)*time.Second + keepaliveGrace),
	}
	for _, b := range bindings {
		if b.Protocol == registrar.ProtocolH323 && b.DeviceID == id {
			ep.RegisteredAt = b.RegisteredAt
		}
	}
	if auth.cred != nil && auth.verified {
		ep.Mechanism, ep.Version = string(auth.cred.Mechanism), auth.cred.Version
	}
	if err := s.eps.Put(ctx, ep); err != nil {
		log.Warnw("cannot store H.323 endpoint", err)
		return rrj(m, gk, h225.RRJResourceUnavailable), nil
	}
	for _, old := range replaced {
		if old != id {
			_ = s.eps.Delete(ctx, old)
		}
	}

	aliases := make([]h225.AliasAddress, 0, len(m.TerminalAlias)+1)
	hasExt := false
	for _, a := range m.TerminalAlias {
		if h225.ValidAlias(a) {
			aliases = append(aliases, a)
		}
		if a.Kind == h225.AliasDialedDigits && a.Value == ext {
			hasExt = true
		}
	}
	if extAlias := h225.DialedDigits(ext); !hasExt && h225.ValidAlias(extAlias) {
		// The account's number: tell the endpoint its E.164 alias.
		aliases = append(aliases, extAlias)
	}
	log.Infow("H.323 endpoint registered", "endpointID", id, "ttl", ttl, "behindNAT", natted, "h46018", h46018,
		"callSignal", callSignal.String(), "endpointType", m.TerminalType.Kind(), "username", auth.username,
		"mechanism", mechanismOf(auth.cred), "devices", len(bindings), "replaced", len(replaced))
	return &h225.RegistrationConfirm{
		RequestSeqNum:     m.RequestSeqNum,
		CallSignalAddress: validAddrs(m.CallSignalAddress),
		TerminalAlias:     aliases,
		GatekeeperID:      gk,
		EndpointID:        id,
		TimeToLive:        uint32(ttl),
		CryptoTokens:      s.annexToken(auth),
		FeatureSet:        h46018FeatureSet(h46018),
	}, auth.sign
}

// h46018FeatureSet is the featureSet of an RCF that enables H.460.18.
func h46018FeatureSet(on bool) *h225.FeatureSet {
	if !on {
		return nil
	}
	return &h225.FeatureSet{Supported: []h225.GenericData{{ID: h225.GenericIdentifier{Standard: h225.FeatureH46018}}}}
}

func validAddrs(ts []h225.TransportAddress) []h225.TransportAddress {
	out := make([]h225.TransportAddress, 0, len(ts))
	for _, t := range ts {
		if t.IsValid() {
			out = append(out, t)
		}
	}
	return out
}

// onKeepAlive answers a lightweight RRQ, which refreshes a registration by its endpoint identifier.
func (s *Server) onKeepAlive(ctx context.Context, m *h225.RegistrationRequest, raw []byte, src netip.AddrPort) (h225.Message, *signer) {
	log := s.log.WithValues("source", src.String(), "endpointID", m.EndpointID)
	gk := s.conf.GatekeeperID
	now := s.now()
	if m.EndpointID == "" {
		log.Infow("keepalive RRQ without an endpoint identifier")
		return rrj(m, gk, h225.RRJFullRegistrationRequired), nil
	}
	ep, err := s.eps.Get(ctx, m.EndpointID, now)
	if err != nil {
		log.Warnw("cannot read H.323 endpoint", err)
		return rrj(m, gk, h225.RRJResourceUnavailable), nil
	}
	if ep == nil {
		log.Infow("keepalive from an unknown or expired endpoint, full registration required")
		return rrj(m, gk, h225.RRJFullRegistrationRequired), nil
	}
	log = log.WithValues("extension", ep.Extension)
	auth := s.authenticate(ctx, log, m.CryptoTokens, raw, src, ep.Username, m.EndpointVendor.String())
	if auth.reject != "" {
		if auth.lookupE {
			return rrj(m, gk, h225.RRJResourceUnavailable), nil
		}
		return rrj(m, gk, h225.RRJSecurityDenial), nil
	}
	if !auth.verified && ep.Mechanism != "" {
		// It registered with a password: keepalives must carry it too.
		log.Infow("keepalive without the H.235 token of its registration")
		return rrj(m, gk, h225.RRJSecurityDenial), nil
	}
	ras, _ := netip.ParseAddrPort(ep.RAS)
	if r := firstIP(m.RASAddress); r.IsValid() {
		ras = r
	}
	requested := m.TimeToLive
	if requested == 0 {
		requested = uint32(ep.TTL)
	}
	natted := behindNAT(ras, src)
	ttl := grantTTL(s.conf, requested, natted, ep.H46018)
	found := false
	_, err = s.reg.UpdateBindings(ctx, ep.Extension, now, func(cur []*registrar.Binding) ([]*registrar.Binding, error) {
		next, ok := refreshBinding(cur, ep.ID, ttl, src, s.reg.NodeID(), now)
		found = ok
		return next, nil
	})
	if err != nil {
		log.Warnw("cannot refresh H.323 registration", err)
		return rrj(m, gk, h225.RRJResourceUnavailable), nil
	}
	if !found {
		// Replaced by another device, or removed: the endpoint must register again.
		_ = s.eps.Delete(ctx, ep.ID)
		log.Infow("keepalive for a registration that is gone, full registration required")
		return rrj(m, gk, h225.RRJFullRegistrationRequired), nil
	}
	if src.String() != ep.Source {
		log.Infow("H.323 endpoint moved", "from", ep.Source)
	}
	ep.Source, ep.TTL, ep.NodeID, ep.NATed = src.String(), ttl, s.reg.NodeID(), natted
	ep.ExpiresAt = now.Add(time.Duration(ttl)*time.Second + keepaliveGrace)
	if err := s.eps.Put(ctx, ep); err != nil {
		log.Warnw("cannot store H.323 endpoint", err)
		return rrj(m, gk, h225.RRJResourceUnavailable), nil
	}
	log.Debugw("H.323 keepalive", "ttl", ttl)
	csa := validAddrs(m.CallSignalAddress)
	if len(csa) == 0 {
		if a, err := netip.ParseAddrPort(ep.CallSignal); err == nil {
			csa = []h225.TransportAddress{h225.NewTransportAddress(a)}
		}
	}
	return &h225.RegistrationConfirm{
		RequestSeqNum:     m.RequestSeqNum,
		CallSignalAddress: csa,
		GatekeeperID:      gk,
		EndpointID:        ep.ID,
		TimeToLive:        uint32(ttl),
		CryptoTokens:      s.annexToken(auth),
		FeatureSet:        h46018FeatureSet(ep.H46018 && m.FeatureSet.Has(h225.FeatureH46018)),
	}, auth.sign
}

// ----------------------------------------------------------------------------------------------
// Unregistration

func (s *Server) onURQ(ctx context.Context, m *h225.UnregistrationRequest, raw []byte, src netip.AddrPort) (h225.Message, *signer) {
	log := s.log.WithValues("source", src.String(), "endpointID", m.EndpointID, "aliases", aliasStrings(m.EndpointAlias))
	urj := func(reason int) h225.Message {
		return &h225.UnregistrationReject{RequestSeqNum: m.RequestSeqNum, Reason: reason}
	}
	now := s.now()
	var eps []*Endpoint
	if m.EndpointID != "" {
		ep, err := s.eps.Get(ctx, m.EndpointID, now)
		if err != nil {
			log.Warnw("cannot read H.323 endpoint", err)
			return urj(h225.URJUndefinedReason), nil
		}
		if ep != nil {
			eps = append(eps, ep)
		}
	} else if ext := extensionFromAliases(m.EndpointAlias); ext != "" {
		// No identifier: the endpoint's registrations of that extension from its address.
		bs, err := s.reg.LookupAll(ctx, ext)
		if err != nil {
			log.Warnw("cannot look up extension", err)
			return urj(h225.URJUndefinedReason), nil
		}
		for _, b := range bs {
			if rcv, err := netip.ParseAddrPort(b.Received); err == nil && b.Protocol == registrar.ProtocolH323 && rcv.Addr() == src.Addr() {
				if ep, err := s.eps.Get(ctx, b.DeviceID, now); err == nil && ep != nil {
					eps = append(eps, ep)
				}
			}
		}
	}
	if len(eps) == 0 {
		log.Infow("URQ from an endpoint that is not registered")
		return urj(h225.URJNotCurrentlyRegistered), nil
	}
	var auth authOutcome
	if len(m.CryptoTokens) > 0 {
		// Without tokens, the source address decides (below); a missing token is no failure.
		auth = s.authenticate(ctx, log, m.CryptoTokens, raw, src, eps[0].Username, "")
	}
	if auth.lookupE {
		return urj(h225.URJUndefinedReason), nil
	}
	if !auth.verified {
		// Without a verified token, only the registered address may unregister.
		for _, ep := range eps {
			if a, err := netip.ParseAddrPort(ep.Source); err != nil || a.Addr() != src.Addr() {
				log.Infow("URQ from another address than the registration's, rejected", "registeredFrom", ep.Source, "reason", auth.reject)
				return urj(h225.URJSecurityDenial), nil
			}
		}
	}
	for _, ep := range eps {
		if err := s.unbind(ctx, log, ep); err != nil {
			return urj(h225.URJUndefinedReason), nil
		}
	}
	return &h225.UnregistrationConfirm{RequestSeqNum: m.RequestSeqNum, CryptoTokens: s.annexToken(auth)}, auth.sign
}

// unbind removes an endpoint's registration.
func (s *Server) unbind(ctx context.Context, log logger.Logger, ep *Endpoint) error {
	_, err := s.reg.UpdateBindings(ctx, ep.Extension, s.now(), func(cur []*registrar.Binding) ([]*registrar.Binding, error) {
		next, _ := removeBinding(cur, ep.ID)
		return next, nil
	})
	if err != nil {
		log.Warnw("cannot remove H.323 registration", err)
		return err
	}
	_ = s.eps.Delete(ctx, ep.ID)
	log.Infow("H.323 endpoint unregistered", "extension", ep.Extension, "endpointID", ep.ID)
	return nil
}

// ----------------------------------------------------------------------------------------------
// Everything else

func (s *Server) onOther(m *h225.Other, raw []byte, src netip.AddrPort) h225.Message {
	if !m.HasSeqNum {
		s.log.Debugw("RAS message ignored", "message", m.Tag().String(), "source", src.String())
		rasMessages.WithLabelValues(m.Tag().String(), "ignored").Inc()
		return nil
	}
	switch m.Tag() {
	case h225.TagLRQ:
		return &h225.LocationReject{RequestSeqNum: m.SeqNum(), Reason: h225.LRJRequestDenied}
	case h225.TagNonStandard:
		return &h225.UnknownMessageResponse{RequestSeqNum: m.SeqNum(), MessageNotUnderstood: raw}
	}
	rasMessages.WithLabelValues(m.Tag().String(), "ignored").Inc()
	return nil
}
