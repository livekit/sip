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

package call

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"sync"
	"time"

	"github.com/livekit/protocol/logger"

	"github.com/livekit/sip/pkg/h323/h225"
	"github.com/livekit/sip/pkg/h323/h245"
	"github.com/livekit/sip/pkg/h323/q931"
)

// The calling side: calls to registered endpoints, and the test client's calls to us.
//
// For endpoints, we send no Fast Start and do not tunnel H.245: our Setup gives the address of
// an H.245 listener, which the endpoint connects to (it works from behind NAT, as for calls it
// places to us). An endpoint that offers its own H.245 address instead is connected to when that
// address is reachable; otherwise a Facility startH245 gives it ours again.

const (
	// keepaliveInterval: an empty TPKT is sent this often on our connections, which keeps the
	// NAT bindings of an endpoint's connections open.
	keepaliveInterval = 19 * time.Second
	// h245DialTimeout bounds a connection to the endpoint's H.245 address.
	h245DialTimeout = 5 * time.Second
)

// DialParams describe a call to place.
type DialParams struct {
	// Addr is the called endpoint's call signalling address, dialed when Conn is nil.
	Addr string
	// Conn is an open signalling connection to the called endpoint: one it opened to us
	// (H.460.18), or one we opened. The call owns it.
	Conn net.Conn
	// Calling are our aliases (the caller's extension); DisplayName goes in the Display IE.
	Calling     []h225.AliasAddress
	DisplayName string
	Called      []h225.AliasAddress
	EndpointID  string
	// CallIdentifier and ConferenceID, as given in the ARQ or the SCI; random when zero.
	CallIdentifier h225.GUID
	ConferenceID   h225.GUID
	CallRef        uint16
	LocalRTP       netip.AddrPort
	LocalRTCP      netip.AddrPort
	// Codecs we offer, in order of preference, with the largest packet we send (ms).
	Codecs []h245.Audio
	// Video, when set, offers H.264 video (negotiated once answered; see Video).
	Video *LocalVideo
	// NoFastStart negotiates media with H.245 instead.
	NoFastStart bool
	// NoTunneling uses a separate H.245 connection: to the address in H245Advertise when set
	// (the endpoint connects to us), else to the address the endpoint gives.
	NoTunneling bool
	// H245Bind is the host our H.245 listener binds to (all when empty); H245Advertise the
	// address we give for it.
	H245Bind      string
	H245Advertise netip.Addr
	// SignalAddress is our call signalling address as the endpoint sees it; the connection's
	// local address when invalid.
	SignalAddress netip.AddrPort
	Vendor        h225.VendorIdentifier
	Log           logger.Logger
}

// Caller is an outgoing call.
type Caller struct {
	p    DialParams
	conn net.Conn
	log  logger.Logger
	h245 *h245Session

	writeMu   sync.Mutex
	h245Write sync.Mutex

	mu            sync.Mutex
	media         *Media
	end           EndReason
	ended         bool
	h245Conn      net.Conn
	h245Ln        net.Listener
	h245Started   bool
	h245Dialing   bool
	startH245Sent bool
	state         byte // Q.931 call state, for Status

	done       chan struct{}
	ready      chan struct{}
	proceeding chan struct{}
	alerting   chan struct{}
	connected  chan struct{}
	dtmf       chan string
}

func randomGUID() h225.GUID {
	var g h225.GUID
	_, _ = rand.Read(g[:])
	return g
}

// NewCallIdentifier returns a random call identifier.
func NewCallIdentifier() h225.GUID { return randomGUID() }

// Dial sends the Setup of a call, on p.Conn or a new connection to p.Addr.
func Dial(ctx context.Context, p DialParams) (*Caller, error) {
	conn := p.Conn
	if conn == nil {
		var d net.Dialer
		var err error
		if conn, err = d.DialContext(ctx, "tcp", p.Addr); err != nil {
			return nil, err
		}
	}
	if p.CallIdentifier == (h225.GUID{}) {
		p.CallIdentifier = randomGUID()
	}
	if p.ConferenceID == (h225.GUID{}) {
		p.ConferenceID = randomGUID()
	}
	if p.CallRef == 0 {
		p.CallRef = (uint16(p.CallIdentifier[0])<<8 | uint16(p.CallIdentifier[1]) | 1) & 0x7fff
	}
	if p.Log == nil {
		p.Log = logger.GetLogger()
	}
	codecs := make([]h245.Audio, 0, len(p.Codecs))
	for _, a := range p.Codecs {
		if a.Frames <= 0 {
			a.Frames = 20
		}
		codecs = append(codecs, a)
	}
	p.Codecs = codecs
	remote, _ := netip.ParseAddrPort(conn.RemoteAddr().String())
	c := &Caller{
		p:          p,
		conn:       conn,
		log:        p.Log.WithValues("h323CallRef", p.CallRef, "remote", remote.String()),
		state:      0x01, // call initiated
		done:       make(chan struct{}),
		ready:      make(chan struct{}),
		proceeding: make(chan struct{}),
		alerting:   make(chan struct{}),
		connected:  make(chan struct{}),
		dtmf:       make(chan string, 32),
	}
	c.h245 = newH245Session(c.log, true)
	c.h245.onEnd = func() { c.release(-1, q931.CauseNormalClearing, true, "remote hangup") }
	c.h245.onDTMF = c.deliverDTMF
	c.h245.setLocal(&localMedia{RTP: p.LocalRTP, RTCP: p.LocalRTCP, Codecs: p.Codecs, Video: p.Video})

	local, _ := netip.ParseAddrPort(conn.LocalAddr().String())
	if p.SignalAddress.IsValid() {
		local = p.SignalAddress
	}
	setup := &h225.Setup{
		SourceAddress:        p.Calling,
		SourceInfo:           h225.EndpointType{Terminal: true, Vendor: &p.Vendor},
		DestinationAddress:   p.Called,
		ConferenceID:         p.ConferenceID,
		SourceCallSignalAddr: h225.NewTransportAddress(local),
		CallIdentifier:       p.CallIdentifier,
		EndpointID:           p.EndpointID,
	}
	if !p.NoFastStart {
		setup.FastStart = h245.Offer(p.Codecs, p.LocalRTP, p.LocalRTCP, 1)
	}
	if p.NoTunneling && p.H245Advertise.IsValid() {
		ln, err := net.Listen("tcp", net.JoinHostPort(p.H245Bind, "0"))
		if err != nil {
			_ = conn.Close()
			return nil, fmt.Errorf("call: H.245 listener: %w", err)
		}
		c.h245Ln = ln
		setup.H245Address = c.ourH245Address()
		go c.acceptH245(ln, remote.Addr().Unmap())
	}
	err := c.send(q931.Setup, &h225.UserInformation{Body: h225.BodySetup, Setup: setup}, func(m *q931.Message) {
		m.Set(q931.IEBearerCapability, []byte{0x88, 0x90, 0xa5})
		m.SetDisplay(p.DisplayName)
		for _, a := range p.Calling {
			if a.Kind == h225.AliasDialedDigits {
				m.SetPartyNumber(q931.IECallingParty, a.Value)
				break
			}
		}
		for _, a := range p.Called {
			if a.Kind == h225.AliasDialedDigits {
				m.SetPartyNumber(q931.IECalledParty, a.Value)
				break
			}
		}
	})
	if err != nil {
		c.closeAll()
		return nil, err
	}
	go c.read()
	go c.keepalive()
	return c, nil
}

func (c *Caller) ourH245Address() h225.TransportAddress {
	return h225.NewTransportAddress(netip.AddrPortFrom(c.p.H245Advertise, uint16(c.h245Ln.Addr().(*net.TCPAddr).Port)))
}

// ----------------------------------------------------------------------------------------------
// Status

// CallIdentifier is the call's identifier.
func (c *Caller) CallIdentifier() h225.GUID { return c.p.CallIdentifier }

// Proceeding is closed when the endpoint is processing the call.
func (c *Caller) Proceeding() <-chan struct{} { return c.proceeding }

// Alerting is closed when the endpoint rings.
func (c *Caller) Alerting() <-chan struct{} { return c.alerting }

// Connected is closed when the endpoint answered (Connect); media may still be negotiated.
func (c *Caller) Connected() <-chan struct{} { return c.connected }

// Done is closed when the call ends.
func (c *Caller) Done() <-chan struct{} { return c.done }

// DTMF delivers digits the endpoint sends (H.245 user input, Q.931 keypad).
func (c *Caller) DTMF() <-chan string { return c.dtmf }

// EndReason says why the call ended, once Done is closed.
func (c *Caller) EndReason() EndReason {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.end
}

// Cause is the Q.850 cause the called side gave when it ended the call (0 if none).
func (c *Caller) Cause() byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.end.Cause
}

// Wait waits until the endpoint answered and media is agreed. It fails when the call ends or
// cannot agree on media.
func (c *Caller) Wait(ctx context.Context) (*Media, error) {
	select {
	case <-c.connected:
	case <-c.done:
		return nil, c.endedErr()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	timer := time.NewTimer(negotiationTimeout)
	defer timer.Stop()
	select {
	case <-c.ready:
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.media, nil
	case <-c.h245.done():
		m, err := c.h245.media()
		if err != nil {
			return nil, err
		}
		c.setReady(m)
		return m, nil
	case <-c.done:
		return nil, c.endedErr()
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-timer.C:
		return nil, errors.New("call: media negotiation timed out")
	}
}

func (c *Caller) endedErr() error {
	r := c.EndReason()
	return fmt.Errorf("%w: %s (cause %d)", ErrEnded, r.Reason, r.Cause)
}

// ----------------------------------------------------------------------------------------------
// Sending

func (c *Caller) send(t q931.MessageType, ui *h225.UserInformation, prepare func(*q931.Message)) error {
	m := &q931.Message{Type: t, CallRef: c.p.CallRef}
	if ui != nil {
		ui.H245Tunneling = !c.p.NoTunneling
		enc, err := ui.Encode()
		if err != nil {
			return err
		}
		m.UserUser = enc
	}
	if prepare != nil {
		prepare(m)
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_ = c.conn.SetWriteDeadline(time.Now().Add(writeTimeout))
	err := q931.WriteTPKT(c.conn, m.Encode())
	if err == nil {
		c.log.Debugw("H.323 sent", "message", t.String())
	}
	return err
}

func (c *Caller) sendH245(pdus ...[]byte) {
	if len(pdus) == 0 {
		return
	}
	c.mu.Lock()
	conn := c.h245Conn
	c.mu.Unlock()
	switch {
	case conn != nil:
		c.h245Write.Lock()
		defer c.h245Write.Unlock()
		_ = conn.SetWriteDeadline(time.Now().Add(writeTimeout))
		for _, p := range pdus {
			if err := q931.WriteTPKT(conn, p); err != nil {
				c.log.Debugw("cannot send H.245", "error", err.Error())
				return
			}
		}
	case !c.p.NoTunneling:
		if err := c.send(q931.Facility, &h225.UserInformation{Body: h225.BodyEmpty, H245Control: pdus}, func(m *q931.Message) {
			m.Set(q931.IEFacility, nil)
		}); err != nil {
			c.log.Debugw("cannot send H.245", "error", err.Error())
		}
	default:
		c.log.Debugw("H.245 not sent: no H.245 connection yet", "messages", len(pdus))
	}
}

// Video waits, at most grace, for video to be negotiated, and returns it (nil when the call has
// none). Call it once answered.
func (c *Caller) Video(ctx context.Context, grace time.Duration) *VideoMedia {
	return c.h245.waitVideo(ctx, grace)
}

// RequestVideoFastUpdate asks the endpoint for a full picture (a keyframe).
func (c *Caller) RequestVideoFastUpdate() {
	if pdu := c.h245.fastUpdate(); pdu != nil {
		c.sendH245(pdu)
	}
}

// OnVideoFastUpdate sets what to call when the endpoint asks us for a full picture.
func (c *Caller) OnVideoFastUpdate(fn func()) { c.h245.onFastUpdate.Store(&fn) }

// SendDigit sends a DTMF digit with an H.245 user input indication.
func (c *Caller) SendDigit(d string) { c.sendH245(h245.EncodeUserInput(d)) }

// Hangup ends the call.
func (c *Caller) Hangup() { c.Release(q931.CauseNormalClearing) }

// Release ends the call with a Q.850 cause: before the endpoint answered, this cancels it.
func (c *Caller) Release(cause byte) {
	c.release(-1, cause, false, "hangup")
}

func (c *Caller) release(reason int, cause byte, byRemote bool, why string) {
	c.mu.Lock()
	if c.ended {
		c.mu.Unlock()
		return
	}
	c.ended = true
	c.end = EndReason{ByRemote: byRemote, Reason: why, Cause: cause}
	h245Conn := c.h245Conn
	c.mu.Unlock()

	if !byRemote {
		ui := &h225.UserInformation{
			Body:            h225.BodyReleaseComplete,
			ReleaseComplete: &h225.ReleaseComplete{Reason: reason, CallIdentifier: c.p.CallIdentifier},
		}
		switch {
		case h245Conn != nil:
			c.sendH245(h245.EncodeEndSession())
		case !c.p.NoTunneling && c.h245.isUsed():
			ui.H245Control = [][]byte{h245.EncodeEndSession()}
		}
		if err := c.send(q931.ReleaseComplete, ui, func(m *q931.Message) {
			if cause != 0 {
				m.SetCause(cause)
			}
		}); err != nil {
			c.log.Debugw("cannot send ReleaseComplete", "error", err.Error())
		}
	}
	c.closeAll()
	close(c.done)
}

func (c *Caller) closeAll() {
	_ = c.conn.Close()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.h245Conn != nil {
		_ = c.h245Conn.Close()
	}
	if c.h245Ln != nil {
		_ = c.h245Ln.Close()
	}
}

func (c *Caller) setReady(m *Media) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.media != nil {
		return
	}
	c.media = m
	close(c.ready)
}

func closeOnce(mu *sync.Mutex, ch chan struct{}) {
	mu.Lock()
	defer mu.Unlock()
	select {
	case <-ch:
	default:
		close(ch)
	}
}

func (c *Caller) deliverDTMF(digits string) {
	for _, d := range digits {
		select {
		case c.dtmf <- string(d):
		default:
		}
	}
}

// keepalive sends empty TPKT packets on our connections until the call ends.
func (c *Caller) keepalive() {
	t := time.NewTicker(keepaliveInterval)
	defer t.Stop()
	for {
		select {
		case <-c.done:
			return
		case <-t.C:
		}
		c.writeMu.Lock()
		_ = c.conn.SetWriteDeadline(time.Now().Add(writeTimeout))
		_ = q931.WriteTPKT(c.conn, nil)
		c.writeMu.Unlock()
		c.mu.Lock()
		h := c.h245Conn
		c.mu.Unlock()
		if h != nil {
			c.h245Write.Lock()
			_ = h.SetWriteDeadline(time.Now().Add(writeTimeout))
			_ = q931.WriteTPKT(h, nil)
			c.h245Write.Unlock()
		}
	}
}

// ----------------------------------------------------------------------------------------------
// H.245

// startH245 sends our capabilities and master/slave determination, once.
func (c *Caller) startH245() {
	c.mu.Lock()
	if c.h245Started {
		c.mu.Unlock()
		return
	}
	c.h245Started = true
	c.mu.Unlock()
	codecs := make([]h245.AudioCodec, 0, len(c.p.Codecs))
	for _, a := range c.p.Codecs {
		codecs = append(codecs, a.Codec)
	}
	c.sendH245(c.h245.start(codecs)...)
}

func (c *Caller) onH245(elems [][]byte) {
	var msgs []*h245.Message
	for _, e := range elems {
		ms, err := h245.Decode(e)
		if err != nil {
			c.log.Debugw("H.245 message not fully decoded", "error", err.Error(), "messages", len(ms))
		}
		msgs = append(msgs, ms...)
	}
	c.startH245()
	c.sendH245(c.h245.handle(msgs)...)
}

// acceptH245 takes the endpoint's H.245 connection to our listener, from its address only.
func (c *Caller) acceptH245(ln net.Listener, from netip.Addr) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			return // closed: connected, or the call ended
		}
		src, _ := netip.ParseAddrPort(conn.RemoteAddr().String())
		if src.Addr().Unmap() != from {
			c.log.Infow("H.245 connection from another address, refused", "from", src.String())
			_ = conn.Close()
			continue
		}
		c.attachH245(conn, "accepted")
		return
	}
}

// onH245Address handles the endpoint's H.245 address: connect to it when we can reach it, else
// ask the endpoint to connect to ours.
func (c *Caller) onH245Address(addr netip.AddrPort) {
	c.mu.Lock()
	if c.h245Conn != nil || c.h245Dialing || c.ended || !c.p.NoTunneling {
		c.mu.Unlock()
		return
	}
	remote, _ := netip.ParseAddrPort(c.conn.RemoteAddr().String())
	if routable(addr.Addr(), remote.Addr()) {
		c.h245Dialing = true
		c.mu.Unlock()
		go c.connectH245(addr)
		return
	}
	c.mu.Unlock()
	c.log.Debugw("endpoint's H.245 address is not reachable", "h245Address", addr.String())
	c.sendStartH245()
}

// routable reports whether we can connect to addr, given by an endpoint at remote: its own
// address, or a public one (not the private address of an endpoint behind NAT).
func routable(addr, remote netip.Addr) bool {
	addr, remote = addr.Unmap(), remote.Unmap()
	if !addr.IsValid() || addr.IsUnspecified() {
		return false
	}
	if addr == remote {
		return true
	}
	return addr.IsGlobalUnicast() && !addr.IsPrivate()
}

// sendStartH245 gives the endpoint our H.245 address again (Facility startH245), once.
func (c *Caller) sendStartH245() {
	c.mu.Lock()
	if c.h245Ln == nil || c.startH245Sent || c.h245Conn != nil {
		c.mu.Unlock()
		return
	}
	c.startH245Sent = true
	addr := c.ourH245Address()
	c.mu.Unlock()
	err := c.send(q931.Facility, &h225.UserInformation{Body: h225.BodyFacility, Facility: &h225.Facility{
		Reason:         h225.FacilityStartH245,
		CallIdentifier: c.p.CallIdentifier,
		H245Address:    addr,
	}}, nil)
	if err != nil {
		c.log.Debugw("cannot send Facility", "error", err.Error())
	}
}

func (c *Caller) connectH245(addr netip.AddrPort) {
	conn, err := net.DialTimeout("tcp", addr.String(), h245DialTimeout)
	c.mu.Lock()
	c.h245Dialing = false
	c.mu.Unlock()
	if err != nil {
		c.log.Infow("cannot connect to the endpoint's H.245 address", "h245Address", addr.String(), "error", err.Error())
		c.sendStartH245()
		return
	}
	c.attachH245(conn, "connected")
}

// attachH245 makes conn the call's H.245 connection, unless it has one.
func (c *Caller) attachH245(conn net.Conn, how string) {
	c.mu.Lock()
	if c.h245Conn != nil || c.ended {
		c.mu.Unlock()
		_ = conn.Close()
		return
	}
	c.h245Conn = conn
	if c.h245Ln != nil {
		_ = c.h245Ln.Close()
	}
	c.mu.Unlock()
	c.log.Debugw("H.245 connection", "how", how, "remote", conn.RemoteAddr().String())
	c.startH245()
	go c.readH245(conn)
}

func (c *Caller) readH245(conn net.Conn) {
	for {
		pkt, err := q931.ReadH245(conn)
		if err != nil {
			c.mu.Lock()
			ended := c.ended
			c.mu.Unlock()
			if !ended {
				c.log.Infow("H.245 connection closed by the endpoint")
				c.release(-1, q931.CauseNormalClearing, true, "H.245 connection closed")
			}
			return
		}
		c.onH245([][]byte{pkt})
	}
}

// ----------------------------------------------------------------------------------------------
// Receiving

// releaseCauses maps ReleaseCompleteReason to Q.850 causes (H.225.0 table 5), for releases
// without a Cause IE.
var releaseCauses = map[int]byte{
	h225.RCNoBandwidth:            34,
	h225.RCGatekeeperResources:    47,
	h225.RCUnreachableDestination: 3,
	h225.RCDestinationRejection:   16,
	h225.RCInvalidRevision:        88,
	h225.RCNoPermission:           111,
	h225.RCUnreachableGatekeeper:  38,
	h225.RCGatewayResources:       42,
	h225.RCBadFormatAddress:       28,
	h225.RCAdaptiveBusy:           41,
	h225.RCInConf:                 17,
	h225.RCUndefinedReason:        31,
	h225.RCSecurityDenied:         31,
	h225.RCCalledPartyNotReg:      20,
	h225.RCCallerNotRegistered:    31,
}

func (c *Caller) read() {
	for {
		pkt, err := q931.ReadTPKT(c.conn)
		if err != nil {
			c.release(-1, 0, true, "connection lost")
			return
		}
		msg, err := q931.Decode(pkt)
		if err != nil {
			c.log.Debugw("undecodable Q.931 message", "error", err.Error())
			continue
		}
		var ui *h225.UserInformation
		if msg.UserUser != nil {
			if ui, err = h225.DecodeUserInformation(msg.UserUser); err != nil {
				c.log.Debugw("undecodable H.225 message", "message", msg.Type.String(), "error", err.Error())
			}
		}
		c.log.Debugw("H.323 received", "message", msg.Type.String())
		var answer *h225.Answer
		if ui != nil {
			answer = ui.Answer
		}
		switch msg.Type {
		case q931.CallProceeding:
			c.setState(0x03)
			closeOnce(&c.mu, c.proceeding)
		case q931.Alerting:
			c.setState(0x04)
			closeOnce(&c.mu, c.proceeding)
			closeOnce(&c.mu, c.alerting)
		case q931.Connect:
			c.setState(0x0A)
			if answer != nil && len(answer.FastStart) > 0 && !c.p.NoFastStart {
				if codec, remote, ok := h245.Accepted(answer.FastStart); ok {
					c.h245.setLocal(&localMedia{Video: c.p.Video}) // audio is in the fast start channels
					c.setReady(&Media{Codec: codec, Remote: remote, FastStart: true})
				}
			}
			closeOnce(&c.mu, c.proceeding)
			closeOnce(&c.mu, c.connected)
		case q931.ReleaseComplete:
			cause, ok := msg.Cause()
			if !ok && ui != nil && ui.ReleaseComplete != nil {
				cause = releaseCauses[ui.ReleaseComplete.Reason]
			}
			c.release(-1, cause, true, "remote hangup")
			return
		case q931.StatusEnquiry:
			c.sendStatus()
		case q931.Information:
			if d, ok := msg.Get(q931.IEKeypad); ok {
				c.deliverDTMF(string(d))
			}
		}
		if answer != nil && answer.H245Address.IsValid() {
			c.onH245Address(answer.H245Address.AddrPort)
		}
		if ui != nil && ui.Facility != nil && ui.Facility.H245Address.IsValid() {
			c.onH245Address(ui.Facility.H245Address.AddrPort)
		}
		switch {
		case ui != nil && len(ui.H245Control) > 0:
			c.onH245(ui.H245Control)
		case msg.Type == q931.Connect && !c.p.NoTunneling && !c.isReady():
			c.startH245() // tunnelled H.245 starts with the answer at the latest
		}
	}
}

func (c *Caller) isReady() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.media != nil
}

func (c *Caller) setState(s byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.state = s
}

func (c *Caller) sendStatus() {
	c.mu.Lock()
	state := c.state
	c.mu.Unlock()
	err := c.send(q931.Status, &h225.UserInformation{Body: h225.BodyStatus, Status: &h225.Status{CallIdentifier: c.p.CallIdentifier}}, func(m *q931.Message) {
		m.SetCause(q931.CauseResponseToStatusEnq)
		m.Set(q931.IECallState, []byte{state})
	})
	if err != nil {
		c.log.Debugw("cannot send Status", "error", err.Error())
	}
}
