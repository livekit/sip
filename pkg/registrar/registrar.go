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
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	esip "github.com/emiago/sipgo/sip"
	"github.com/icholy/digest"

	"github.com/livekit/protocol/logger"
	"github.com/livekit/sipgo/sip"

	"github.com/livekit/sip/pkg/config"
)

// Registrar answers REGISTER requests and authenticates calls from registered endpoints.
type Registrar struct {
	conf     config.RegistrarConfig
	nodeID   string
	store    Store
	auth     Authenticator
	dig      *digester
	ipLim    *limiter
	userLim  *limiter
	domainMu sync.RWMutex
	domains  map[string]bool
	log      logger.Logger
	now      func() time.Time
}

// New creates a registrar. secret keys the digest nonces; it must be the same on every node
// (the LiveKit API secret).
func New(conf config.RegistrarConfig, nodeID, secret string, store Store, log logger.Logger) (*Registrar, error) {
	if !conf.Enabled {
		return nil, errors.New("registrar: not enabled")
	}
	auth, err := NewAuthenticator(conf.Auth)
	if err != nil {
		return nil, err
	}
	r := &Registrar{
		conf:    conf,
		nodeID:  nodeID,
		store:   store,
		auth:    auth,
		dig:     newDigester(conf.Domain, secret, conf.NonceTTL, conf.Auth.Algorithms...),
		ipLim:   newLimiter(conf.FailedAuth.Max, conf.FailedAuth.Window, conf.FailedAuth.Ban),
		userLim: newLimiter(conf.FailedAuth.Max, conf.FailedAuth.Window, conf.FailedAuth.Ban),
		domains: make(map[string]bool),
		log:     log.WithComponent("registrar"),
		now:     time.Now,
	}
	r.domains[strings.ToLower(conf.Domain)] = true
	for _, a := range conf.Aliases {
		r.domains[strings.ToLower(a)] = true
	}
	return r, nil
}

// Domain is the registrar's SIP domain.
func (r *Registrar) Domain() string { return r.conf.Domain }

// Config is the registrar's configuration.
func (r *Registrar) Config() config.RegistrarConfig { return r.conf }

// IsOurDomain reports whether host addresses this registrar (its domain or an alias).
func (r *Registrar) IsOurDomain(host string) bool {
	host = strings.ToLower(strings.Trim(host, "[]"))
	r.domainMu.RLock()
	defer r.domainMu.RUnlock()
	return r.domains[host]
}

// ExtensionOf returns the extension a Request-URI addresses, if it is in our domain.
func (r *Registrar) ExtensionOf(uri sip.Uri) (string, bool) {
	if uri.User == "" || !r.IsOurDomain(uri.Host) {
		return "", false
	}
	return uri.User, true
}

// AliasUser returns the user an H.323 alias names in our domain: the alias itself (a number or
// name), or its user part when it is an address user@host whose host is our domain or one of
// its aliases ("52798953@crc.daakia.ai", "h323:52798953@148.113.58.122"). A scheme (h323:,
// sip:, sips:, tel:) is ignored. For an address of another domain it returns the alias
// unchanged and false.
func (r *Registrar) AliasUser(alias string) (user string, ours bool) {
	s := alias
	if i := strings.IndexByte(s, ':'); i > 0 {
		switch strings.ToLower(s[:i]) {
		case "h323", "sip", "sips", "tel":
			s = s[i+1:]
		}
	}
	at := strings.LastIndexByte(s, '@')
	if at < 0 {
		return s, s != ""
	}
	host := s[at+1:]
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	if s[:at] == "" || !r.IsOurDomain(host) {
		return alias, false
	}
	return s[:at], true
}

// AddAlias makes host address this registrar too: the node's own IP, so endpoints configured
// with the server's address rather than its domain register without extra configuration.
func (r *Registrar) AddAlias(host string) {
	host = strings.ToLower(strings.Trim(host, "[]"))
	if host == "" {
		return
	}
	r.domainMu.Lock()
	defer r.domainMu.Unlock()
	r.domains[host] = true
}

// IsRegisteredSource reports whether user has a live binding registered from the request's
// source IP. It identifies calls from registered endpoints that put their own address, not the
// registrar's domain, in From (common when no SIP domain is configured on the phone).
func (r *Registrar) IsRegisteredSource(ctx context.Context, user string, req *sip.Request) bool {
	if user == "" {
		return false
	}
	src, err := netip.ParseAddrPort(req.Source())
	if err != nil {
		return false
	}
	bs, err := r.Lookup(ctx, user)
	if err != nil {
		return false
	}
	for _, b := range bs {
		if rcv, err := netip.ParseAddrPort(b.Received); err == nil && rcv.Addr().Unmap() == src.Addr().Unmap() {
			return true
		}
	}
	return false
}

// Lookup returns the live SIP bindings of an extension: the devices a SIP call can ring.
func (r *Registrar) Lookup(ctx context.Context, user string) ([]*Binding, error) {
	bs, err := r.LookupAll(ctx, user)
	if err != nil {
		return nil, err
	}
	return SIPOnly(bs), nil
}

// LookupAll returns every live binding of an extension, SIP and H.323.
func (r *Registrar) LookupAll(ctx context.Context, user string) ([]*Binding, error) {
	return r.store.Get(ctx, AOR(user, r.conf.Domain), r.now())
}

func sourceIP(req *sip.Request) string {
	host, _, err := net.SplitHostPort(req.Source())
	if err != nil {
		return req.Source()
	}
	return host
}

// reasonPhrases are the standard reason phrases of the responses the registrar sends.
var reasonPhrases = map[sip.StatusCode]string{
	200: "OK",
	400: "Bad Request",
	401: "Unauthorized",
	403: "Forbidden",
	404: "Not Found",
	407: "Proxy Authentication Required",
	423: "Interval Too Brief",
	500: "Server Internal Error",
	503: "Service Unavailable",
}

// respond answers a request. A response always carries a reason phrase: the grammar allows an
// empty one, but endpoints (Polycom) drop a status line without it, and then never see the
// challenge.
func respond(tx sip.ServerTransaction, req *sip.Request, code sip.StatusCode, reason string, hdrs ...sip.Header) {
	if reason == "" {
		reason = reasonPhrases[code]
	}
	if reason == "" {
		reason = "Unknown"
	}
	res := sip.NewResponseFromRequest(req, code, reason, nil)
	for _, h := range hdrs {
		res.AppendHeader(h)
	}
	_ = tx.Respond(res)
}

// authenticated is a successful authentication.
type authenticated struct {
	username string
	result   AuthResult
}

// authenticate checks a request's digest credentials, answering it when they are missing or
// wrong. proxy selects 407/Proxy-Authorization (calls) over 401/Authorization (REGISTER).
func (r *Registrar) authenticate(ctx context.Context, log logger.Logger, req *sip.Request, tx sip.ServerTransaction, proxy bool) (authenticated, bool) {
	challengeCode, challengeHdr, credHdr := sip.StatusUnauthorized, "WWW-Authenticate", "Authorization"
	if proxy {
		challengeCode, challengeHdr, credHdr = sip.StatusProxyAuthRequired, "Proxy-Authenticate", "Proxy-Authorization"
	}
	ip := sourceIP(req)
	if r.ipLim.banned(ip) {
		respond(tx, req, sip.StatusForbidden, "")
		return authenticated{}, false
	}
	challenge := func(stale bool) {
		hdrs := make([]sip.Header, 0, len(r.dig.algs))
		for _, c := range r.dig.challenges(stale) {
			hdrs = append(hdrs, sip.NewHeader(challengeHdr, c))
		}
		respond(tx, req, challengeCode, "", hdrs...)
	}
	var cred *digest.Credentials
	for _, h := range req.GetHeaders(credHdr) {
		c, err := digest.ParseCredentials(h.Value())
		if err == nil && strings.EqualFold(c.Realm, r.conf.Domain) {
			cred = c
			break
		}
	}
	if cred == nil {
		challenge(false)
		return authenticated{}, false
	}
	valid, fresh := r.dig.checkNonce(cred.Nonce)
	if !valid {
		challenge(false)
		return authenticated{}, false
	}
	if !fresh {
		challenge(true)
		return authenticated{}, false
	}
	log = log.WithValues("username", cred.Username)
	if r.userLim.banned(cred.Username) {
		respond(tx, req, sip.StatusForbidden, "")
		return authenticated{}, false
	}
	areq := AuthRequest{
		Username:  cred.Username,
		Realm:     r.conf.Domain,
		DeviceID:  deviceID(req),
		SourceIP:  ip,
		UserAgent: headerValue(req, "User-Agent"),
		Method:    string(req.Method),
	}
	lctx, cancel := context.WithTimeout(ctx, r.conf.Auth.Timeout)
	res, err := r.auth.Lookup(lctx, areq)
	cancel()
	if err != nil {
		log.Warnw("registrar account lookup failed", err)
		respond(tx, req, sip.StatusServiceUnavailable, "")
		return authenticated{}, false
	}
	fail := func(why string) {
		ipBanned, userBanned := r.ipLim.fail(ip), r.userLim.fail(cred.Username)
		log.Infow("SIP authentication failed", "reason", why, "sourceIP", ip, "banned", ipBanned || userBanned)
		if ipBanned || userBanned {
			respond(tx, req, sip.StatusForbidden, "")
			return
		}
		challenge(false)
	}
	if !res.Allowed {
		fail("account not allowed")
		return authenticated{}, false
	}
	if !res.AcceptAnyResponse {
		ha1, err := pickHA1(res, cred, r.conf.Domain)
		if err != nil {
			fail(err.Error())
			return authenticated{}, false
		}
		want, err := expectedResponse(cred, string(req.Method), ha1)
		if err != nil || !responseMatches(cred.Response, want) {
			fail("wrong credentials")
			return authenticated{}, false
		}
	}
	if !r.dig.useNonceCount(cred.Nonce, cred.Nc) {
		challenge(true) // a replayed nonce count: ask again with a fresh nonce
		return authenticated{}, false
	}
	r.ipLim.succeed(ip)
	r.userLim.succeed(cred.Username)
	return authenticated{username: cred.Username, result: res}, true
}

// pickHA1 returns the HA1 matching the client's algorithm.
func pickHA1(res AuthResult, cred *digest.Credentials, realm string) (string, error) {
	switch strings.ToUpper(cred.Algorithm) {
	case "", "MD5":
		if res.HA1MD5 != "" {
			return res.HA1MD5, nil
		}
		if res.Password != "" {
			return HA1("MD5", cred.Username, realm, res.Password)
		}
	case "SHA-256":
		if res.HA1SHA256 != "" {
			return res.HA1SHA256, nil
		}
		if res.Password != "" {
			return HA1("SHA-256", cred.Username, realm, res.Password)
		}
	default:
		return "", fmt.Errorf("unsupported algorithm %q", cred.Algorithm)
	}
	return "", fmt.Errorf("no credentials for algorithm %q", cred.Algorithm)
}

func headerValue(req *sip.Request, name string) string {
	if h := req.GetHeader(name); h != nil {
		return h.Value()
	}
	return ""
}

// deviceID is the device's +sip.instance, when its Contact carries one.
func deviceID(req *sip.Request) string {
	for _, c := range parseContacts(req) {
		if c.Instance != "" {
			return c.Instance
		}
	}
	return ""
}

// splitHeaderList splits a comma-separated header value, ignoring commas in quotes and <>.
func splitHeaderList(v string) []string {
	var out []string
	inQuotes, inAngle, start := false, false, 0
	for i, ch := range v {
		switch {
		case ch == '"':
			inQuotes = !inQuotes
		case ch == '<' && !inQuotes:
			inAngle = true
		case ch == '>' && !inQuotes:
			inAngle = false
		case ch == ',' && !inQuotes && !inAngle:
			out = append(out, strings.TrimSpace(v[start:i]))
			start = i + 1
		}
	}
	if s := strings.TrimSpace(v[start:]); s != "" {
		out = append(out, s)
	}
	return out
}

// parseContacts reads every Contact of a request, including comma-separated lists.
func parseContacts(req *sip.Request) []ContactSpec {
	var out []ContactSpec
	hdrs := req.GetHeaders("Contact")
	if len(hdrs) == 0 {
		hdrs = req.GetHeaders("m")
	}
	for _, h := range hdrs {
		for _, part := range splitHeaderList(h.Value()) {
			if part == "*" {
				out = append(out, ContactSpec{Wildcard: true})
				continue
			}
			var (
				uri    esip.Uri
				params = esip.NewParams()
			)
			if _, err := esip.ParseAddressValue(part, &uri, &params); err != nil {
				continue
			}
			c := ContactSpec{URI: uri.String(), Host: uri.Host}
			if v, ok := params.Get("expires"); ok {
				if n, err := strconv.Atoi(v); err == nil && n >= 0 {
					c.Expires, c.HasExpires = n, true
				}
			}
			if v, ok := params.Get("+sip.instance"); ok {
				c.Instance = strings.Trim(v, `"<>`)
			}
			c.RegID, _ = params.Get("reg-id")
			c.Q, _ = params.Get("q")
			out = append(out, c)
		}
	}
	return out
}

func (r *Registrar) policy() Policy {
	return Policy{
		DefaultExpires: r.conf.DefaultExpires,
		MinExpires:     r.conf.MinExpires,
		MaxExpires:     r.conf.MaxExpires,
		NATMaxExpires:  r.conf.NATMaxExpires,
		MaxContacts:    r.conf.MaxContacts,
	}
}

// errRejected carries a non-200 REGISTER outcome out of a store update.
type errRejected struct{ res RegisterResult }

func (e errRejected) Error() string { return fmt.Sprintf("register rejected: %d", e.res.Status) }

// HandleRegister answers a REGISTER (RFC 3261 §10.3).
func (r *Registrar) HandleRegister(ctx context.Context, req *sip.Request, tx sip.ServerTransaction) {
	to := req.To()
	if to == nil || req.CallID() == nil || req.CSeq() == nil {
		respond(tx, req, sip.StatusBadRequest, "")
		return
	}
	user, host := to.Address.User, to.Address.Host
	log := r.log.WithValues("aor", user+"@"+host, "source", req.Source(), "transport", req.Transport())
	if user == "" || !r.IsOurDomain(host) {
		log.Infow("REGISTER for a domain we do not serve")
		respond(tx, req, sip.StatusNotFound, "")
		return
	}
	auth, ok := r.authenticate(ctx, log, req, tx, false)
	if !ok {
		return
	}
	ext := auth.result.Extension
	switch {
	case ext != "":
	case auth.result.AcceptAnyResponse:
		// Without an account service, the endpoint registers the address it asks for; its
		// login (e.g. 7777 for sign-in address daakia) may differ, as on most PBXs.
		ext = user
	default:
		ext = auth.username
	}
	if user != ext {
		// An account may only register its own address.
		log.Infow("REGISTER for another user's address", "username", auth.username, "extension", ext)
		respond(tx, req, sip.StatusForbidden, "")
		return
	}

	rreq := RegisterRequest{
		AOR:         AOR(ext, r.conf.Domain),
		Contacts:    parseContacts(req),
		CallID:      req.CallID().Value(),
		CSeq:        req.CSeq().SeqNo,
		Source:      req.Source(),
		Transport:   strings.ToLower(req.Transport()),
		NodeID:      r.nodeID,
		UserAgent:   headerValue(req, "User-Agent"),
		DisplayName: auth.result.DisplayName,
	}
	if rreq.DisplayName == "" {
		if f := req.From(); f != nil {
			rreq.DisplayName = f.DisplayName
		}
	}
	for _, c := range rreq.Contacts {
		if c.Instance != "" {
			rreq.DeviceID = c.Instance
			break
		}
	}
	if v := headerValue(req, "Expires"); v != "" {
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n >= 0 {
			rreq.Expires, rreq.HasExpires = n, true
		}
	}

	now := r.now()
	var res RegisterResult
	bindings, err := r.store.Update(ctx, rreq.AOR, now, func(cur []*Binding) ([]*Binding, error) {
		res = applyRegister(cur, rreq, r.policy(), now)
		if res.Status != statusOK {
			return nil, errRejected{res}
		}
		return res.Bindings, nil
	})
	var rej errRejected
	switch {
	case errors.As(err, &rej):
		hdrs := []sip.Header{}
		if rej.res.MinExpires > 0 {
			hdrs = append(hdrs, sip.NewHeader("Min-Expires", strconv.Itoa(rej.res.MinExpires)))
		}
		log.Infow("REGISTER rejected", "status", rej.res.Status, "reason", rej.res.Reason)
		respond(tx, req, sip.StatusCode(rej.res.Status), rej.res.Reason, hdrs...)
		return
	case err != nil:
		log.Warnw("cannot store registration", err)
		respond(tx, req, sip.StatusServiceUnavailable, "")
		return
	}

	bindings = SIPOnly(bindings) // H.323 devices of the extension are not listed in SIP
	hdrs := make([]sip.Header, 0, len(bindings)+1)
	for _, b := range bindings {
		v := "<" + b.Contact + ">;expires=" + strconv.Itoa(b.RemainingSeconds(now))
		if b.Instance != "" {
			v += `;+sip.instance="<` + b.Instance + `>"`
		}
		if b.RegID != "" {
			v += ";reg-id=" + b.RegID
		}
		hdrs = append(hdrs, sip.NewHeader("Contact", v))
	}
	hdrs = append(hdrs, sip.NewHeader("Date", now.UTC().Format(time.RFC1123)))
	respond(tx, req, sip.StatusOK, "", hdrs...)

	switch {
	case len(rreq.Contacts) == 0:
		log.Debugw("registration query", "bindings", len(bindings))
	case len(bindings) == 0:
		log.Infow("unregistered", "username", auth.username)
	default:
		log.Infow("registered", "username", auth.username, "bindings", len(bindings),
			"userAgent", rreq.UserAgent, "deviceID", rreq.DeviceID)
	}
}

// Caller is an authenticated registered endpoint placing a call.
type Caller struct {
	Extension   string
	DisplayName string
}

// AuthenticateCall authenticates an INVITE from a registered endpoint (407 challenge).
// When it returns false, the request has been answered.
func (r *Registrar) AuthenticateCall(ctx context.Context, req *sip.Request, tx sip.ServerTransaction) (Caller, bool) {
	log := r.log.WithValues("source", req.Source(), "method", req.Method)
	auth, ok := r.authenticate(ctx, log, req, tx, true)
	if !ok {
		return Caller{}, false
	}
	c := Caller{Extension: auth.result.Extension, DisplayName: auth.result.DisplayName}
	if c.Extension == "" && auth.result.AcceptAnyResponse {
		// Without an account service, the caller is the address it calls from, matching
		// the address it registered (see HandleRegister).
		if f := req.From(); f != nil {
			c.Extension = f.Address.User
		}
	}
	if c.Extension == "" {
		c.Extension = auth.username
	}
	if c.DisplayName == "" {
		if f := req.From(); f != nil {
			c.DisplayName = f.DisplayName
		}
	}
	return c, true
}

// DestinationOf returns where to send requests to a binding: its observed source address,
// with the transport it registered over.
func DestinationOf(b *Binding) (addr string, transport string, ok bool) {
	if _, err := netip.ParseAddrPort(b.Received); err != nil {
		return "", "", false
	}
	return b.Received, b.Transport, true
}
