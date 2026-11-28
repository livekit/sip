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
	"errors"
	"fmt"
	"net"
	"net/netip"
	"sync"
	"time"

	"github.com/livekit/sip/pkg/h323/h225"
)

// Calls to endpoints. An endpoint that can be reached is dialed at the call signalling address it
// registered. One behind NAT cannot: with H.460.18 we send it a ServiceControlIndication through
// the NAT binding its RAS keepalives hold open, and it opens a TCP connection to our call port,
// announcing the call with a Facility. That connection then carries the call (GnuGk, h323plus).

const (
	// placedTTL bounds how long the answering ARQ of a call we placed is expected.
	placedTTL = 2 * time.Minute
	// sciAttempts: the SCI is sent every sciInterval until its SCR arrives, this many times.
	sciAttempts = 3
	// dialTimeout bounds a direct connection to an endpoint.
	dialTimeout = 5 * time.Second
)

// Variables for tests.
var (
	sciInterval = 3 * time.Second
	// reachConnectTimeout bounds the wait for the endpoint's connection once it confirmed.
	reachConnectTimeout = 10 * time.Second
)

var (
	// ErrNotRegistered is returned by Reach for an endpoint that is not registered.
	ErrNotRegistered = errors.New("gatekeeper: endpoint not registered")
	// ErrUnreachable is returned by Reach when the endpoint could not be reached.
	ErrUnreachable = errors.New("gatekeeper: endpoint unreachable")
)

type pendingReach struct {
	from netip.Addr // the endpoint's public address
	conn chan net.Conn
}

// reachTable holds the calls announced to endpoints, waiting for their connection, and the
// SCIs waiting for their SCR.
type reachTable struct {
	mu    sync.Mutex
	calls map[h225.GUID]*pendingReach
	scis  map[uint16]chan struct{}
	seq   uint16
}

func newReachTable() reachTable {
	return reachTable{calls: make(map[h225.GUID]*pendingReach), scis: make(map[uint16]chan struct{})}
}

func (t *reachTable) nextSeq() (uint16, chan struct{}) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.seq++
	if t.seq == 0 {
		t.seq = 1
	}
	ch := make(chan struct{})
	t.scis[t.seq] = ch
	return t.seq, ch
}

func (t *reachTable) doneSCI(seq uint16) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.scis, seq)
}

// EndpointOf returns a registered endpoint, or nil.
func (s *Server) EndpointOf(ctx context.Context, id string) (*Endpoint, error) {
	return s.eps.Get(ctx, id, s.now())
}

// ExpectAnswer admits the answering ARQ of a call we place to an endpoint.
func (s *Server) ExpectAnswer(callID h225.GUID, endpointID string) {
	s.placed.Add(callID, endpointID)
}

// Reach opens the call signalling connection of a call we place to a registered endpoint:
// through H.460.18 when the endpoint uses it, else directly to its call signalling address.
// The call's answering ARQ is admitted.
func (s *Server) Reach(ctx context.Context, endpointID string, callID h225.GUID) (net.Conn, error) {
	ep, err := s.EndpointOf(ctx, endpointID)
	if err != nil {
		return nil, err
	}
	if ep == nil {
		return nil, ErrNotRegistered
	}
	log := s.log.WithValues("endpointID", ep.ID, "extension", ep.Extension)
	s.ExpectAnswer(callID, ep.ID)
	if ep.H46018 {
		src, err := netip.ParseAddrPort(ep.Source)
		if err != nil {
			return nil, fmt.Errorf("%w: no RAS address", ErrUnreachable)
		}
		conn, err := s.reachH46018(ctx, src, callID)
		if err != nil {
			log.Infow("H.323 endpoint not reached with H.460.18", "error", err.Error(), "ras", src.String())
			return nil, err
		}
		log.Debugw("H.323 endpoint connected for a call (H.460.18)", "remote", conn.RemoteAddr().String())
		return conn, nil
	}
	addr, err := netip.ParseAddrPort(ep.CallSignal)
	if err != nil {
		return nil, fmt.Errorf("%w: no call signalling address", ErrUnreachable)
	}
	d := net.Dialer{Timeout: dialTimeout}
	conn, err := d.DialContext(ctx, "tcp", addr.String())
	if err != nil {
		log.Infow("H.323 endpoint not reached", "error", err.Error(), "callSignal", addr.String(), "behindNAT", ep.NATed)
		return nil, fmt.Errorf("%w: %w", ErrUnreachable, err)
	}
	return conn, nil
}

// reachH46018 announces the call to the endpoint at ras and waits for its connection.
func (s *Server) reachH46018(ctx context.Context, ras netip.AddrPort, callID h225.GUID) (net.Conn, error) {
	s.mu.Lock()
	out := s.conn
	s.mu.Unlock()
	if out == nil {
		return nil, errors.New("gatekeeper: not started")
	}
	p := &pendingReach{from: ras.Addr().Unmap(), conn: make(chan net.Conn, 1)}
	s.reach.mu.Lock()
	s.reach.calls[callID] = p
	s.reach.mu.Unlock()
	defer func() {
		s.reach.mu.Lock()
		if s.reach.calls[callID] == p {
			delete(s.reach.calls, callID)
		}
		s.reach.mu.Unlock()
	}()

	seq, confirmed := s.reach.nextSeq()
	defer s.reach.doneSCI(seq)
	sci, err := h225.Encode(&h225.ServiceControlIndication{
		RequestSeqNum: seq,
		GenericData: []h225.GenericData{h225.H46018IncomingCall(h225.IncomingCallIndication{
			CallSignallingAddress: h225.NewTransportAddress(s.CallSignalAddress()),
			CallID:                callID,
		})},
	})
	if err != nil {
		return nil, err
	}
	send := func() {
		if _, err := out.WriteToUDPAddrPort(sci, ras); err != nil && !s.closed.Load() {
			s.log.Warnw("RAS send failed", err, "destination", ras.String())
		}
		rasMessages.WithLabelValues("SCI", "sent").Inc()
	}
	send()
	retry := time.NewTicker(sciInterval)
	defer retry.Stop()
	attempts := 1
	// Until the SCR, the overall wait is the retransmissions; then the connection's timeout.
	deadline := time.NewTimer(sciInterval * sciAttempts)
	defer deadline.Stop()
	gotSCR := false
	for {
		select {
		case conn := <-p.conn:
			return conn, nil
		case <-confirmed:
			confirmed = nil
			gotSCR = true
			retry.Stop()
			deadline.Reset(reachConnectTimeout)
		case <-retry.C:
			if attempts < sciAttempts {
				attempts++
				send()
			}
		case <-deadline.C:
			if gotSCR {
				return nil, fmt.Errorf("%w: no connection after the SCR", ErrUnreachable)
			}
			return nil, fmt.Errorf("%w: no SCR", ErrUnreachable)
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-s.ctx.Done():
			return nil, errors.New("gatekeeper: stopped")
		}
	}
}

func (s *Server) onSCR(m *h225.ServiceControlResponse, src netip.AddrPort) {
	s.reach.mu.Lock()
	ch, ok := s.reach.scis[m.RequestSeqNum]
	if ok {
		delete(s.reach.scis, m.RequestSeqNum)
	}
	s.reach.mu.Unlock()
	if !ok {
		rasMessages.WithLabelValues("SCR", "ignored").Inc()
		return
	}
	rasMessages.WithLabelValues("SCR", "accepted").Inc()
	s.log.Debugw("SCR received", "source", src.String(), "result", m.Result)
	close(ch)
}

// OnFacility takes the connection of an endpoint answering our SCI: its first message is a
// Facility naming the call. It reports whether a pending call took the connection.
func (s *Server) OnFacility(callID h225.GUID, conn net.Conn) bool {
	from, _ := netip.ParseAddrPort(conn.RemoteAddr().String())
	s.reach.mu.Lock()
	p, ok := s.reach.calls[callID]
	if ok && p.from == from.Addr().Unmap() {
		delete(s.reach.calls, callID)
	}
	s.reach.mu.Unlock()
	if !ok {
		return false
	}
	if p.from != from.Addr().Unmap() {
		s.log.Infow("H.460.18 connection from another address than the endpoint's, refused", "from", from.String(), "expected", p.from.String())
		return false
	}
	select {
	case p.conn <- conn:
		return true
	default:
		return false
	}
}
