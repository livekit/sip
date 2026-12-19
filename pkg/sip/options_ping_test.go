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
	"sync"
	"testing"
	"time"

	"github.com/frostbyte73/core"
	"github.com/stretchr/testify/require"

	"github.com/livekit/protocol/logger"
	"github.com/livekit/sipgo/sip"
)

// fakePingTx answers a ping with a fixed status, or never answers if status is 0.
type fakePingTx struct {
	res  chan *sip.Response
	done chan struct{}
	once sync.Once
}

func (t *fakePingTx) Terminate()                      { t.once.Do(func() { close(t.done) }) }
func (t *fakePingTx) Done() <-chan struct{}           { return t.done }
func (t *fakePingTx) Err() error                      { return nil }
func (t *fakePingTx) Responses() <-chan *sip.Response { return t.res }
func (t *fakePingTx) Cancel() error                   { return nil }

// fakePingPeer records the pings and answers each with the next status in a list.
type fakePingPeer struct {
	mu     sync.Mutex
	reqs   []*sip.Request
	status []int // 0 = no answer, -1 = transport error; the last one repeats
}

func (f *fakePingPeer) send(req *sip.Request) (sip.ClientTransaction, error) {
	f.mu.Lock()
	f.reqs = append(f.reqs, req)
	code := f.status[0]
	if len(f.status) > 1 {
		f.status = f.status[1:]
	}
	f.mu.Unlock()
	if code < 0 {
		return nil, errors.New("connection refused")
	}
	tx := &fakePingTx{res: make(chan *sip.Response, 1), done: make(chan struct{})}
	if code > 0 {
		tx.res <- sip.NewResponseFromRequest(req, sip.StatusCode(code), "", nil)
	}
	return tx, nil
}

func (f *fakePingPeer) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.reqs)
}

func newTestPinger(t *testing.T, f *fakePingPeer) *optionsPinger {
	var stop core.Fuse
	t.Cleanup(func() { stop.Break() })
	p := newOptionsPinger(logger.NewTestLogger(t), nil, f.send, stop.Watch())
	p.interval = 20 * time.Millisecond
	p.timeout = 20 * time.Millisecond
	return p
}

func trackTestPeer(p *optionsPinger) {
	uri := sip.Uri{Scheme: "sip", User: "+15550100001", Host: "carrier.example.com", Port: 5061, UriParams: sip.NewParams()}
	uri.UriParams.Add("transport", "tls")
	from := &sip.FromHeader{Address: sip.Uri{Scheme: "sip", User: "+15550100002", Host: "project.sip.example.com"}, Params: sip.NewParams()}
	from.Params.Add("tag", "call-tag")
	contact := &sip.ContactHeader{Address: sip.Uri{Scheme: "sip", Host: "203.0.113.10", Port: 5061}}
	p.Track(&uri, from, contact, []string{"<sip:proxy-a;lr>", "<sip:proxy-b;lr>"})
}

func (p *optionsPinger) testState(t *testing.T) (up *bool, fails int, n int) {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, peer := range p.peers {
		return peer.up, peer.fails, len(p.peers)
	}
	return nil, 0, 0
}

// The ping takes the path of the INVITE: same request URI, From user and
// host, Contact and Route headers, but its own From tag.
func TestOptionsPingRequest(t *testing.T) {
	f := &fakePingPeer{status: []int{200}}
	p := newTestPinger(t, f)
	trackTestPeer(p)
	require.Eventually(t, func() bool { return f.count() > 0 }, time.Second, 5*time.Millisecond)

	f.mu.Lock()
	req := f.reqs[0]
	f.mu.Unlock()
	require.Equal(t, sip.OPTIONS, req.Method)
	require.Equal(t, "sip:+15550100001@carrier.example.com:5061;transport=tls", req.Recipient.String())
	require.Equal(t, "+15550100002", req.From().Address.User)
	require.Equal(t, "project.sip.example.com", req.From().Address.Host)
	tag, ok := req.From().Params.Get("tag")
	require.True(t, ok, "From must have a tag")
	require.NotEqual(t, "call-tag", tag, "the ping must not reuse the tag of the call")
	require.Equal(t, "carrier.example.com", req.To().Address.Host)
	_, ok = req.To().Params.Get("tag")
	require.False(t, ok, "To must have no tag")
	require.Equal(t, "203.0.113.10", req.Contact().Address.Host)
	var routes []string
	for _, h := range req.GetHeaders("Route") {
		routes = append(routes, h.Value())
	}
	require.Equal(t, []string{"<sip:proxy-b;lr>", "<sip:proxy-a;lr>"}, routes, "Route order must match the INVITE")
}

// A peer is up after any final response below 500 except 408, and down after
// optionsPingDownAfter failed pings in a row.
func TestOptionsPingState(t *testing.T) {
	f := &fakePingPeer{status: []int{404, 0, -1, 503, 200}}
	p := newTestPinger(t, f)
	trackTestPeer(p)

	require.Eventually(t, func() bool {
		up, _, _ := p.testState(t)
		return up != nil && *up
	}, time.Second, 5*time.Millisecond, "404 counts as up")

	require.Eventually(t, func() bool {
		up, fails, _ := p.testState(t)
		return up != nil && !*up && fails >= optionsPingDownAfter
	}, time.Second, 5*time.Millisecond, "three failed pings count as down")

	require.Eventually(t, func() bool {
		up, fails, _ := p.testState(t)
		return up != nil && *up && fails == 0
	}, time.Second, 5*time.Millisecond, "a 200 counts as up again")
}

// A second call to the same peer does not add a peer, and a peer with no
// recent calls stops getting pings.
func TestOptionsPingIdle(t *testing.T) {
	f := &fakePingPeer{status: []int{200}}
	p := newTestPinger(t, f)
	p.idle = 100 * time.Millisecond
	trackTestPeer(p)
	trackTestPeer(p)
	_, _, n := p.testState(t)
	require.Equal(t, 1, n)

	require.Eventually(t, func() bool {
		_, _, n := p.testState(t)
		return n == 0
	}, 2*time.Second, 10*time.Millisecond, "idle peer must be removed")
	sent := f.count()
	time.Sleep(5 * p.interval)
	require.Equal(t, sent, f.count(), "no pings after the peer is removed")
}

func TestOptionsPingOK(t *testing.T) {
	cases := []struct {
		code int
		err  error
		ok   bool
	}{
		{200, nil, true},
		{404, nil, true},
		{405, nil, true},
		{408, nil, false},
		{500, nil, false},
		{503, nil, false},
		{0, errOptionsPingTimeout, false},
	}
	for _, c := range cases {
		require.Equal(t, c.ok, pingOK(c.code, c.err), "code %d err %v", c.code, c.err)
	}
}
