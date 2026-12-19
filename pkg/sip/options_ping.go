// Copyright 2026 LiveKit, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package sip

import (
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/livekit/protocol/logger"
	"github.com/livekit/sipgo/sip"

	"github.com/livekit/sip/pkg/stats"
)

const (
	optionsPingInterval  = 30 * time.Second
	optionsPingTimeout   = 10 * time.Second
	optionsPingIdle      = time.Hour // stop pinging a peer this long after its last call
	optionsPingDownAfter = 3         // failed pings in a row before a peer counts as down
)

var errOptionsPingTimeout = errors.New("no final response to OPTIONS")

// optionsPinger sends OPTIONS to the peers of recent outbound calls, for
// projects that enable it. Some carriers expect a health check from both
// sides of a trunk. The pinger only logs and counts the result: it does not
// change calls.
type optionsPinger struct {
	log  logger.Logger
	mon  *stats.Monitor
	send func(req *sip.Request) (sip.ClientTransaction, error)
	stop <-chan struct{}

	interval time.Duration
	timeout  time.Duration
	idle     time.Duration

	mu      sync.Mutex
	peers   map[string]*pingPeer
	started bool
}

// pingPeer is one destination of outbound calls. The pings use the same
// request URI, From, Contact and Route headers as the INVITE, so they take
// the same path and arrive from the same addresses.
type pingPeer struct {
	uri     sip.Uri
	from    sip.FromHeader
	contact sip.ContactHeader
	routes  []string

	lastUse time.Time
	busy    bool  // a ping is in flight
	fails   int   // failed pings in a row
	up      *bool // nil until the peer is first counted as up or down
}

func newOptionsPinger(log logger.Logger, mon *stats.Monitor, send func(req *sip.Request) (sip.ClientTransaction, error), stop <-chan struct{}) *optionsPinger {
	return &optionsPinger{
		log:      log,
		mon:      mon,
		send:     send,
		stop:     stop,
		interval: optionsPingInterval,
		timeout:  optionsPingTimeout,
		idle:     optionsPingIdle,
		peers:    make(map[string]*pingPeer),
	}
}

// Track starts or continues the pings to the peer of an outbound call.
func (p *optionsPinger) Track(uri *sip.Uri, from *sip.FromHeader, contact *sip.ContactHeader, routes []string) {
	if p == nil || uri == nil || from == nil || contact == nil {
		return
	}
	key := uri.String() + "|" + strings.Join(routes, ",")
	p.mu.Lock()
	peer, ok := p.peers[key]
	if !ok {
		peer = &pingPeer{
			uri: *uri.Clone(),
			from: sip.FromHeader{
				DisplayName: from.DisplayName,
				Address:     *from.Address.Clone(),
				Params:      sip.NewParams(),
			},
			contact: *contact.Clone(),
			routes:  slices.Clone(routes),
		}
		p.peers[key] = peer
		p.log.Infow("starting OPTIONS pings", "peer", peerName(&peer.uri))
	}
	peer.lastUse = time.Now()
	start := !p.started
	p.started = true
	p.mu.Unlock()
	if start {
		go p.loop()
	}
	if !ok {
		p.ping(peer)
	}
}

func (p *optionsPinger) loop() {
	t := time.NewTicker(p.interval)
	defer t.Stop()
	for {
		select {
		case <-p.stop:
			return
		case <-t.C:
		}
		now := time.Now()
		var due []*pingPeer
		p.mu.Lock()
		for key, peer := range p.peers {
			if peer.busy {
				continue
			}
			if now.Sub(peer.lastUse) > p.idle {
				delete(p.peers, key)
				p.log.Infow("stopping OPTIONS pings, no recent calls", "peer", peerName(&peer.uri))
				continue
			}
			due = append(due, peer)
		}
		p.mu.Unlock()
		for _, peer := range due {
			p.ping(peer)
		}
	}
}

// ping sends one OPTIONS to the peer in the background, unless one is in flight.
func (p *optionsPinger) ping(peer *pingPeer) {
	p.mu.Lock()
	if peer.busy {
		p.mu.Unlock()
		return
	}
	peer.busy = true
	req := newOptionsRequest(peer)
	p.mu.Unlock()
	go func() {
		code, err := p.exchange(req)
		p.result(peer, code, err)
	}()
}

func newOptionsRequest(peer *pingPeer) *sip.Request {
	req := sip.NewRequest(sip.OPTIONS, *peer.uri.Clone())
	from := sip.FromHeader{
		DisplayName: peer.from.DisplayName,
		Address:     *peer.from.Address.Clone(),
		Params:      sip.NewParams(),
	}
	from.Params.Add("tag", sip.GenerateTagN(16))
	req.AppendHeader(&from)
	req.AppendHeader(&sip.ToHeader{Address: *peer.uri.Clone(), Params: sip.NewParams()})
	req.AppendHeader(peer.contact.Clone())
	// The same order as the INVITE (attemptInvite).
	for _, route := range peer.routes {
		req.PrependHeader(sip.NewHeader("Route", route))
	}
	return req
}

// exchange sends the request and returns the status of the final response.
func (p *optionsPinger) exchange(req *sip.Request) (int, error) {
	tx, err := p.send(req)
	if err != nil {
		return 0, err
	}
	defer tx.Terminate()
	timer := time.NewTimer(p.timeout)
	defer timer.Stop()
	for {
		select {
		case <-p.stop:
			return 0, errors.New("service is stopping")
		case <-timer.C:
			return 0, errOptionsPingTimeout
		case <-tx.Done():
			if err := tx.Err(); err != nil {
				return 0, err
			}
			return 0, errOptionsPingTimeout
		case res := <-tx.Responses():
			if res == nil {
				return 0, errOptionsPingTimeout
			}
			if res.StatusCode >= 200 {
				return int(res.StatusCode), nil
			}
		}
	}
}

// pingOK reports if a ping result shows a working peer. Any final response
// counts, also 4xx (many carriers answer OPTIONS with 404 or 405), except
// 408 and 5xx and above, which an overloaded peer or a proxy on the path
// sends for a peer that does not answer.
func pingOK(code int, err error) bool {
	return err == nil && code >= 200 && code < 500 && code != int(sip.StatusRequestTimeout)
}

func (p *optionsPinger) result(peer *pingPeer, code int, err error) {
	ok := pingOK(code, err)
	p.mu.Lock()
	peer.busy = false
	if ok {
		peer.fails = 0
	} else {
		peer.fails++
	}
	changed := false
	switch {
	case ok && (peer.up == nil || !*peer.up):
		peer.up, changed = &ok, true
	case !ok && peer.fails >= optionsPingDownAfter && (peer.up == nil || *peer.up):
		peer.up, changed = &ok, true
	}
	fails := peer.fails
	name := peerName(&peer.uri)
	p.mu.Unlock()

	p.mon.OptionsPing(ok)
	if !changed {
		return
	}
	if ok {
		p.log.Infow("SIP peer answers OPTIONS", "peer", name, "status", code)
	} else {
		p.log.Warnw("SIP peer does not answer OPTIONS", err, "peer", name, "status", code, "fails", fails)
	}
}

func peerName(uri *sip.Uri) string {
	if uri.Port != 0 {
		return uri.Host + ":" + strconv.Itoa(uri.Port)
	}
	return uri.Host
}
