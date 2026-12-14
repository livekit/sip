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
	"fmt"
	"slices"
	"strings"
	"sync"

	esip "github.com/emiago/sipgo/sip"
	"github.com/frostbyte73/core"

	"github.com/livekit/protocol/logger"
	"github.com/livekit/sipgo/sip"
)

// ErrDialogEnded is returned for a request on a dialog that has ended.
var ErrDialogEnded = errors.New("dialog ended")

// DialogSessionOptions configures a DialogSession. All fields are optional.
type DialogSessionOptions struct {
	Log logger.Logger
	// Transport sends this side's requests over this transport, whatever the
	// URI of the next hop says. By default that URI selects it.
	Transport Transport
}

// DialogSession is this side of an established SIP dialog, built from a
// Dialog snapshot. It owns the dialog's sequence numbers and sends requests
// within the dialog (RFC 3261 section 12.2.1).
//
// The session does not listen for requests. The owner of the SIP handlers
// finds it with Matches and passes the requests to the Handle methods.
type DialogSession struct {
	log  logger.Logger
	cli  *Client
	opts DialogSessionOptions

	local  sip.Uri
	remote sip.Uri

	mu        sync.Mutex
	d         Dialog
	target    sip.Uri
	routes    []sip.Uri
	remoteBye *ReasonHeader
	ended     core.Fuse
}

// NewDialogSession creates the session for the dialog in the snapshot. The
// client sends the session's requests. A request fails if the client is not
// started.
func NewDialogSession(cli *Client, d *Dialog, opts DialogSessionOptions) (*DialogSession, error) {
	if cli == nil {
		return nil, errors.New("no SIP client")
	}
	if d == nil {
		return nil, errors.New("no dialog")
	}
	if d.State != DialogConfirmed {
		return nil, fmt.Errorf("dialog is %q, not confirmed", d.State)
	}
	if d.CallID == "" || d.LocalTag == "" || d.RemoteTag == "" {
		return nil, errors.New("dialog has no Call-ID or tags")
	}
	s := &DialogSession{
		log:  opts.Log,
		cli:  cli,
		opts: opts,
		d:    *cloneDialog(d),
	}
	// A transport name has no case; the Transport constants are in lower case.
	s.opts.Transport = Transport(strings.ToLower(string(opts.Transport)))
	if s.log == nil {
		s.log = cli.log
	}
	s.log = s.log.WithValues("sipCallID", d.CallID, "callID", d.LocalTag)
	var err error
	if s.local, err = parseDialogURI(d.LocalURI); err != nil {
		return nil, fmt.Errorf("local URI: %w", err)
	}
	if s.remote, err = parseDialogURI(d.RemoteURI); err != nil {
		return nil, fmt.Errorf("remote URI: %w", err)
	}
	if s.target, err = parseDialogHop(d.RemoteTarget); err != nil {
		return nil, fmt.Errorf("remote target: %w", err)
	}
	for _, r := range d.RouteSet {
		u, err := parseDialogHop(r)
		if err != nil {
			return nil, fmt.Errorf("route %q: %w", r, err)
		}
		s.routes = append(s.routes, u)
	}
	return s, nil
}

// parseDialogURI parses the URI of a party (From or To). A SIP URI needs a
// host. Another scheme only names the party, for example a tel: URI.
func parseDialogURI(raw string) (sip.Uri, error) {
	var u sip.Uri
	if raw == "" {
		return u, errors.New("empty URI")
	}
	if err := esip.ParseUri(raw, &u); err != nil {
		return u, err
	}
	if (u.Scheme == "sip" || u.Scheme == "sips") && u.Host == "" {
		return u, errors.New("URI has no host")
	}
	return u, nil
}

// parseDialogHop parses a URI that requests are sent to: the remote target
// or a route. It needs a host, whatever the scheme.
func parseDialogHop(raw string) (sip.Uri, error) {
	u, err := parseDialogURI(raw)
	if err == nil && u.Host == "" {
		err = errors.New("URI has no host")
	}
	return u, err
}

func cloneDialog(d *Dialog) *Dialog {
	c := *d
	c.RouteSet = slices.Clone(d.RouteSet)
	c.LocalSDP = slices.Clone(d.LocalSDP)
	c.RemoteSDP = slices.Clone(d.RemoteSDP)
	return &c
}

// Dialog returns a snapshot of the dialog as it is now.
func (s *DialogSession) Dialog() *Dialog {
	s.mu.Lock()
	defer s.mu.Unlock()
	return cloneDialog(&s.d)
}

// Ended is closed when the dialog ended: a BYE of either side.
func (s *DialogSession) Ended() <-chan struct{} {
	return s.ended.Watch()
}

// RemoteBye returns the reason of the remote side's BYE. It reports false
// when the remote side sent none.
func (s *DialogSession) RemoteBye() (ReasonHeader, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.remoteBye == nil {
		return ReasonHeader{}, false
	}
	return *s.remoteBye, true
}

// Matches reports whether the request of the remote side belongs to this
// dialog: the same Call-ID, this side's tag in To and the remote tag in From.
func (s *DialogSession) Matches(req *sip.Request) bool {
	callID, from, to := req.CallID(), req.From(), req.To()
	if callID == nil || from == nil || to == nil || from.Params == nil || to.Params == nil {
		return false
	}
	toTag, _ := to.Params.Get("tag")
	fromTag, _ := from.Params.Get("tag")
	return callID.Value() == s.d.CallID && toTag == s.d.LocalTag && fromTag == s.d.RemoteTag
}

// newRequestLocked builds a request within the dialog and takes the next
// sequence number for it (RFC 3261 section 12.2.1.1).
func (s *DialogSession) newRequestLocked(method sip.RequestMethod) *sip.Request {
	cseq := s.d.NextLocalCSeq
	s.d.NextLocalCSeq++
	return s.buildRequestLocked(method, cseq)
}

func (s *DialogSession) buildRequestLocked(method sip.RequestMethod, cseq uint32) *sip.Request {
	target, routes := s.target, s.routes
	strict := len(routes) > 0 && !routes[0].UriParams.Has("lr")
	if strict {
		// The first route is a strict router: it becomes the Request-URI,
		// and the remote target goes to the end of the route set.
		target = routes[0]
		routes = append(slices.Clone(routes[1:]), s.target)
	}
	req := sip.NewRequest(method, *target.Clone())
	// The next hop is the first route, or the Request-URI when there is no
	// route or the first one is a strict router.
	hop := target
	if !strict && len(routes) > 0 {
		hop = routes[0]
	}
	tr, fixed := s.opts.Transport, s.opts.Transport != ""
	if !fixed {
		tr = transportFromURI(&hop)
		// A sips URI needs TLS. The transport layer selects UDP for one that
		// has no transport parameter.
		if hop.IsEncrypted() && (tr == "" || tr == TransportTCP) {
			tr, fixed = TransportTLS, true
		}
	}
	switch {
	case strict:
		// The transport layer takes the next hop from the first Route header,
		// which is not the strict router.
		if tr == "" {
			tr = TransportUDP
		}
		dest := ConvertURI(&hop)
		// The transport also selects the default port.
		dest.Transport = tr
		req.SetDestination(dest.GetDest())
		req.SetTransport(strings.ToUpper(string(tr)))
	case fixed:
		req.SetTransport(strings.ToUpper(string(tr)))
	}
	for _, r := range routes {
		req.AppendHeader(&sip.RouteHeader{Address: *r.Clone()})
	}
	from := &sip.FromHeader{Address: *s.local.Clone(), Params: sip.NewParams()}
	from.Params.Add("tag", s.d.LocalTag)
	to := &sip.ToHeader{Address: *s.remote.Clone(), Params: sip.NewParams()}
	to.Params.Add("tag", s.d.RemoteTag)
	callID := sip.CallIDHeader(s.d.CallID)
	maxForwards := sip.MaxForwardsHeader(70)
	req.AppendHeader(from)
	req.AppendHeader(to)
	req.AppendHeader(&callID)
	req.AppendHeader(&sip.CSeqHeader{SeqNo: cseq, MethodName: method})
	req.AppendHeader(&maxForwards)
	req.AppendHeader(sip.NewHeader("User-Agent", UserAgent))
	return req
}

// transaction starts the client transaction of a request of this side.
func (s *DialogSession) transaction(req *sip.Request) (sip.ClientTransaction, error) {
	if s.cli.sipCli == nil {
		return nil, errors.New("SIP client is not started")
	}
	return s.cli.sipCli.TransactionRequest(req)
}

// Bye ends the dialog with a BYE and waits for its final response. The
// session is ended when Bye returns, whatever the response.
func (s *DialogSession) Bye(ctx context.Context, headers map[string]string) error {
	s.mu.Lock()
	if s.ended.IsBroken() {
		s.mu.Unlock()
		return ErrDialogEnded
	}
	req := s.newRequestLocked(sip.BYE)
	s.ended.Break()
	s.mu.Unlock()
	for k, v := range headers {
		req.AppendHeader(sip.NewHeader(k, v))
	}
	res, err := sendBye(ctx, s.log, s.transaction, req)
	if err != nil {
		return fmt.Errorf("BYE: %w", err)
	}
	// A 481 means that the remote side ended the dialog first.
	if !byeSucceeded(res, nil) && res.StatusCode != sip.StatusCallTransactionDoesNotExists {
		return fmt.Errorf("BYE rejected: %w", sipStatusFromResponse(res))
	}
	return nil
}

// HandleBye answers the BYE of the remote side and ends the session.
func (s *DialogSession) HandleBye(req *sip.Request, tx sip.ServerTransaction) {
	_ = tx.Respond(newResponse(req, sip.StatusOK, "", nil))
	var reason ReasonHeader
	if h := req.GetHeader("Reason"); h != nil {
		// A Reason that does not parse is no reason to keep the dialog.
		reason, _ = ParseReasonHeader(h.Value())
	}
	s.mu.Lock()
	if s.remoteBye == nil && !s.ended.IsBroken() {
		s.remoteBye = &reason
	}
	s.ended.Break()
	s.mu.Unlock()
	s.log.Infow("BYE from remote", "reason", reason.String())
}
