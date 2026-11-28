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

// Package call answers H.323 calls: H.225.0 call signalling (Q.931 over TCP 1720) with H.245
// tunnelled in it, and media negotiated by Fast Start or, failing that, by tunnelled H.245
// logical channels. Audio only.
//
// It knows nothing of what the call is connected to: the application reads the Setup, decides,
// allocates its RTP port, then answers, rejects or hangs up. It follows h323plus (h323.cxx,
// h323neg.cxx) for message contents and procedures.
package call

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/livekit/protocol/logger"

	"github.com/livekit/sip/pkg/h323/h225"
	"github.com/livekit/sip/pkg/h323/h245"
	"github.com/livekit/sip/pkg/h323/q931"
)

const (
	// setupTimeout bounds the wait for a connection's Setup.
	setupTimeout = 10 * time.Second
	// negotiationTimeout bounds H.245 procedures (h323plus uses 30 s per procedure).
	negotiationTimeout = 30 * time.Second
	// writeTimeout bounds one signalling write.
	writeTimeout = 5 * time.Second
	// releaseWait is how long we wait for the peer to close after our ReleaseComplete.
	releaseWait = 2 * time.Second
	// sendChannel is the number of the logical channel we transmit on.
	sendChannel = 101
	// telephoneEventPT is the RTP payload type we announce for RFC 2833 telephone events.
	telephoneEventPT = 101
)

// Config describes us to callers.
type Config struct {
	Vendor h225.VendorIdentifier
	// DisplayName goes in the Display IE of our answers.
	DisplayName string
	// H245Bind is the host we listen on for separate H.245 connections (callers that do not
	// tunnel H.245); empty for all addresses. H245Advertise is the address we give callers.
	H245Bind      string
	H245Advertise netip.Addr
}

// Setup is a call request.
type Setup struct {
	CallRef        uint16
	CallIdentifier h225.GUID
	ConferenceID   h225.GUID
	// Calling are the caller's aliases (sourceAddress); CallingNumber its Q.931 number.
	Calling       []h225.AliasAddress
	CallingNumber string
	DisplayName   string
	// Called are the dialed aliases (destinationAddress); CalledNumber the Q.931 number.
	Called       []h225.AliasAddress
	CalledNumber string
	EndpointID   string
	Vendor       string
	// Source is where the TCP connection comes from; DeclaredAddr what the caller says it is
	// (sourceCallSignalAddress), a private address behind NAT.
	Source       netip.AddrPort
	DeclaredAddr netip.AddrPort
	Tunneling    bool
	// FastStart are the caller's decodable fast start proposals.
	FastStart           []*h245.OpenLogicalChannel
	MediaWaitForConnect bool
}

// Destination is the dialed address: the Q.931 called number, else the first alias.
func (s *Setup) Destination() string {
	if s.CalledNumber != "" {
		return s.CalledNumber
	}
	for _, a := range s.Called {
		if a.Value != "" {
			return a.Value
		}
	}
	return ""
}

// Media is the result of negotiation.
type Media struct {
	Codec h245.AudioCodec
	// Frames is the largest packet the caller receives, in ms (0: unknown).
	Frames int
	// Remote is where to send RTP (the caller's declared address; behind NAT, latch onto
	// where its RTP comes from instead).
	Remote netip.AddrPort
	// FastStart reports that Fast Start was used.
	FastStart bool
}

// AnswerParams are our side of the media.
type AnswerParams struct {
	LocalRTP  netip.AddrPort
	LocalRTCP netip.AddrPort
	// Codecs we accept, in order of preference.
	Codecs []h245.AudioCodec
}

// EndReason says why a call ended.
type EndReason struct {
	ByRemote bool
	Reason   string
	// Cause is the Q.850 cause the remote gave, if any.
	Cause byte
}

var (
	// ErrNoMedia is returned when no audio codec could be agreed.
	ErrNoMedia = errors.New("call: no common audio codec")
	// ErrEnded is returned when the call ended during an operation.
	ErrEnded = errors.New("call: ended")
)

// Call is one H.323 call on its signalling connection.
type Call struct {
	conf  Config
	conn  net.Conn
	log   logger.Logger
	setup *Setup

	writeMu sync.Mutex

	mu        sync.Mutex
	connected bool
	released  bool
	end       EndReason
	pending   []*h245.Message // H.245 received before Connect
	// H.245 state.
	ourMSD     h245.MasterSlaveDetermination
	tcsSeq     uint8
	h245Used   bool
	remoteOLC  *h245.OpenLogicalChannel // their audio channel (no fast start)
	ourOLCAck  *h245.OpenLogicalChannelAck
	negotiated chan struct{}
	answer     *AnswerParams
	ourCodec   h245.AudioCodec

	// h245Conn is the separate H.245 connection, for callers that do not tunnel H.245.
	h245Conn  net.Conn
	h245Write sync.Mutex

	done chan struct{}
	dtmf chan string
}

// Accept reads a call's Setup from a new signalling connection. It returns an error, having
// closed the connection, when no valid Setup arrives.
func Accept(conn net.Conn, conf Config, log logger.Logger) (*Call, error) {
	src, _ := netip.ParseAddrPort(conn.RemoteAddr().String())
	src = netip.AddrPortFrom(src.Addr().Unmap(), src.Port())
	_ = conn.SetReadDeadline(time.Now().Add(setupTimeout))
	pkt, err := q931.ReadTPKT(conn)
	_ = conn.SetReadDeadline(time.Time{})
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("call: reading Setup: %w", err)
	}
	msg, err := q931.Decode(pkt)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	if msg.Type != q931.Setup || msg.UserUser == nil {
		_ = conn.Close()
		return nil, fmt.Errorf("call: expected Setup, got %s", msg.Type)
	}
	ui, err := h225.DecodeUserInformation(msg.UserUser)
	if err != nil || ui.Setup == nil {
		_ = conn.Close()
		return nil, fmt.Errorf("call: bad Setup: %v", err)
	}
	s := ui.Setup
	setup := &Setup{
		CallRef:             msg.CallRef,
		CallIdentifier:      s.CallIdentifier,
		ConferenceID:        s.ConferenceID,
		Calling:             s.SourceAddress,
		CallingNumber:       msg.PartyNumber(q931.IECallingParty),
		DisplayName:         msg.Display(),
		Called:              s.DestinationAddress,
		CalledNumber:        msg.PartyNumber(q931.IECalledParty),
		EndpointID:          s.EndpointID,
		Source:              src,
		DeclaredAddr:        s.SourceCallSignalAddr.AddrPort,
		Tunneling:           ui.H245Tunneling,
		MediaWaitForConnect: s.MediaWaitForConnect,
	}
	if v := s.SourceInfo.Vendor; v != nil {
		setup.Vendor = v.String()
	}
	setup.FastStart, _ = h245.ParseFastStart(s.FastStart)

	var sdn [4]byte
	_, _ = rand.Read(sdn[:])
	c := &Call{
		conf:       conf,
		conn:       conn,
		setup:      setup,
		log:        log.WithValues("h323CallRef", setup.CallRef, "source", src.String()),
		ourMSD:     h245.MasterSlaveDetermination{TerminalType: h245.TerminalTypeOurs, StatusDeterminationNumber: binary.BigEndian.Uint32(sdn[:]) & 0xffffff},
		negotiated: make(chan struct{}),
		done:       make(chan struct{}),
		dtmf:       make(chan string, 32),
	}
	if ui.H245Tunneling {
		c.queueH245(ui.H245Control)
	}
	go c.read()
	return c, nil
}

// Setup is the call request.
func (c *Call) Setup() *Setup { return c.setup }

// Done is closed when the call has ended.
func (c *Call) Done() <-chan struct{} { return c.done }

// EndReason says why the call ended, once Done is closed.
func (c *Call) EndReason() EndReason {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.end
}

// DTMF delivers digits the caller sends with H.245 user input indications.
func (c *Call) DTMF() <-chan string { return c.dtmf }

// ----------------------------------------------------------------------------------------------
// Sending

func (c *Call) destinationInfo() h225.EndpointType {
	v := c.conf.Vendor
	return h225.EndpointType{Terminal: true, Vendor: &v}
}

// send writes a Q.931 message carrying ui.
func (c *Call) send(t q931.MessageType, ui *h225.UserInformation, prepare func(m *q931.Message)) error {
	m := &q931.Message{Type: t, CallRef: c.setup.CallRef, FromDestination: true}
	h245n := 0
	if ui != nil {
		h245n = len(ui.H245Control)
		ui.H245Tunneling = c.setup.Tunneling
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
		c.log.Debugw("H.323 sent", "message", t.String(), "h245", h245n)
	}
	return err
}

// sendH245 sends tunnelled H.245 in a Facility (empty body).
func (c *Call) sendH245(pdus ...[]byte) error {
	if len(pdus) == 0 {
		return nil
	}
	c.mu.Lock()
	conn := c.h245Conn
	c.mu.Unlock()
	if conn != nil {
		// One TPKT packet per PDU on the H.245 connection.
		c.h245Write.Lock()
		defer c.h245Write.Unlock()
		_ = conn.SetWriteDeadline(time.Now().Add(writeTimeout))
		for _, p := range pdus {
			if err := q931.WriteTPKT(conn, p); err != nil {
				return err
			}
		}
		return nil
	}
	return c.send(q931.Facility, &h225.UserInformation{Body: h225.BodyEmpty, H245Control: pdus}, func(m *q931.Message) {
		m.Set(q931.IEFacility, nil)
	})
}

// Proceeding tells the caller the call is being processed.
func (c *Call) Proceeding() error {
	return c.send(q931.CallProceeding, &h225.UserInformation{
		Body: h225.BodyCallProceeding,
		Answer: &h225.Answer{
			DestinationInfo: c.destinationInfo(),
			CallIdentifier:  c.setup.CallIdentifier,
		},
	}, nil)
}

// Alerting tells the caller the call is ringing.
func (c *Call) Alerting() error {
	return c.send(q931.Alerting, &h225.UserInformation{
		Body: h225.BodyAlerting,
		Answer: &h225.Answer{
			DestinationInfo: c.destinationInfo(),
			CallIdentifier:  c.setup.CallIdentifier,
		},
	}, func(m *q931.Message) { m.SetDisplay(c.conf.DisplayName) })
}

// SelectCodec reports which codec Fast Start would use with these preferences, if any.
func (c *Call) SelectCodec(prefer []h245.AudioCodec) (h245.AudioCodec, bool) {
	fs, ok := h245.SelectFastStart(c.setup.FastStart, prefer)
	if !ok {
		return 0, false
	}
	return fs.Codec, true
}

func (c *Call) ourTCS(codecs []h245.AudioCodec) []byte {
	c.mu.Lock()
	c.tcsSeq++
	seq := c.tcsSeq
	c.h245Used = true
	c.mu.Unlock()
	tcs := &h245.TerminalCapabilitySet{SeqNum: seq, TelephoneEventPT: telephoneEventPT}
	for _, codec := range codecs {
		tcs.Audio = append(tcs.Audio, h245.Audio{Codec: codec, Frames: 30})
	}
	return h245.EncodeTCS(tcs)
}

// Answer connects the call. With Fast Start, the media is known at once. Otherwise our
// capabilities go with the Connect, and Answer waits for the caller to open its audio channel
// and accept ours.
func (c *Call) Answer(ctx context.Context, p AnswerParams) (*Media, error) {
	if len(p.Codecs) == 0 {
		p.Codecs = h245.Preferred
	}
	if fs, ok := h245.SelectFastStart(c.setup.FastStart, p.Codecs); ok {
		err := c.send(q931.Connect, &h225.UserInformation{
			Body: h225.BodyConnect,
			Answer: &h225.Answer{
				DestinationInfo: c.destinationInfo(),
				ConferenceID:    c.setup.ConferenceID,
				CallIdentifier:  c.setup.CallIdentifier,
				FastStart:       fs.Answer(p.LocalRTP, p.LocalRTCP, sendChannel),
			},
			H245Control: [][]byte{c.ourTCS(p.Codecs)},
		}, func(m *q931.Message) { m.SetDisplay(c.conf.DisplayName) })
		if err != nil {
			return nil, err
		}
		c.setConnected()
		return &Media{Codec: fs.Codec, Frames: fs.Frames, Remote: fs.RemoteRTP, FastStart: true}, nil
	}
	c.mu.Lock()
	c.answer = &p
	c.mu.Unlock()
	msd := h245.EncodeMSD(c.ourMSD)
	answer := &h225.Answer{
		DestinationInfo:    c.destinationInfo(),
		ConferenceID:       c.setup.ConferenceID,
		CallIdentifier:     c.setup.CallIdentifier,
		FastConnectRefused: len(c.setup.FastStart) > 0,
	}
	ui := &h225.UserInformation{Body: h225.BodyConnect, Answer: answer}
	var h245ln net.Listener
	if c.setup.Tunneling {
		ui.H245Control = [][]byte{c.ourTCS(p.Codecs), msd}
	} else {
		// The caller wants a separate H.245 connection: it connects to the address we give in
		// the Connect, so it works from behind NAT.
		ln, err := c.listenH245()
		if err != nil {
			return nil, err
		}
		h245ln = ln
		defer h245ln.Close()
		answer.H245Address = h225.NewTransportAddress(netip.AddrPortFrom(c.conf.H245Advertise, uint16(ln.Addr().(*net.TCPAddr).Port)))
	}
	err := c.send(q931.Connect, ui, func(m *q931.Message) { m.SetDisplay(c.conf.DisplayName) })
	if err != nil {
		return nil, err
	}
	c.setConnected()
	if h245ln != nil {
		go c.acceptH245(h245ln, c.ourTCS(p.Codecs), msd)
	}

	ctx, cancel := context.WithTimeout(ctx, negotiationTimeout)
	defer cancel()
	select {
	case <-c.negotiated:
	case <-c.done:
		return nil, ErrEnded
	case <-ctx.Done():
		return nil, fmt.Errorf("call: media negotiation: %w", ctx.Err())
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ourOLCAck == nil || c.remoteOLC == nil {
		return nil, ErrNoMedia
	}
	return &Media{Codec: c.ourCodec, Frames: c.remoteOLC.Forward.Audio.Frames, Remote: c.ourOLCAck.MediaChannel}, nil
}

// listenH245 listens for the caller's H.245 connection.
func (c *Call) listenH245() (net.Listener, error) {
	if !c.conf.H245Advertise.IsValid() {
		return nil, errors.New("call: separate H.245 connections need an advertised address")
	}
	return net.Listen("tcp", net.JoinHostPort(c.conf.H245Bind, "0"))
}

// acceptH245 takes the caller's H.245 connection, from its signalling address only, then runs
// H.245 on it: our capabilities and master/slave determination first.
func (c *Call) acceptH245(ln net.Listener, first ...[]byte) {
	if tl, ok := ln.(*net.TCPListener); ok {
		_ = tl.SetDeadline(time.Now().Add(negotiationTimeout))
	}
	for {
		conn, err := ln.Accept()
		if err != nil {
			c.log.Infow("no H.245 connection from the caller", "error", err.Error())
			return
		}
		src, _ := netip.ParseAddrPort(conn.RemoteAddr().String())
		if src.Addr().Unmap() != c.setup.Source.Addr() {
			c.log.Infow("H.245 connection from another address, refused", "from", src.String())
			_ = conn.Close()
			continue
		}
		c.log.Debugw("H.245 connection", "from", src.String())
		c.mu.Lock()
		if c.released {
			c.mu.Unlock()
			_ = conn.Close()
			return
		}
		c.h245Conn = conn
		c.h245Used = true
		c.mu.Unlock()
		if err := c.sendH245(first...); err != nil {
			c.log.Infow("cannot send H.245", "error", err.Error())
		}
		go c.readH245(conn)
		return
	}
}

// readH245 runs H.245 received on the separate connection.
func (c *Call) readH245(conn net.Conn) {
	for {
		pkt, err := q931.ReadH245(conn)
		if err != nil {
			c.mu.Lock()
			released := c.released
			c.mu.Unlock()
			if !released {
				c.log.Infow("H.245 connection closed by the caller")
				go c.release(-1, q931.CauseNormalClearing, true, "remote hangup")
			}
			return
		}
		c.queueH245([][]byte{pkt})
	}
}

func (c *Call) setConnected() {
	c.mu.Lock()
	c.connected = true
	pending := c.pending
	c.pending = nil
	c.mu.Unlock()
	if len(pending) > 0 {
		if err := c.sendH245(c.handleH245(pending)...); err != nil {
			c.log.Debugw("cannot send H.245", "error", err.Error())
		}
	}
}

// Reject refuses the call before it is connected. reason is a ReleaseCompleteReason (or -1),
// cause a Q.850 cause (or 0).
func (c *Call) Reject(reason int, cause byte) {
	c.release(reason, cause, false, "rejected")
}

// Hangup ends the call from our side.
func (c *Call) Hangup() {
	c.release(-1, q931.CauseNormalClearing, false, "hangup")
}

func (c *Call) release(reason int, cause byte, byRemote bool, why string) {
	c.mu.Lock()
	if c.released {
		c.mu.Unlock()
		return
	}
	c.released = true
	if c.end.Reason == "" {
		c.end = EndReason{ByRemote: byRemote, Reason: why}
	}
	h245Used := c.h245Used
	c.mu.Unlock()

	ui := &h225.UserInformation{
		Body:            h225.BodyReleaseComplete,
		ReleaseComplete: &h225.ReleaseComplete{Reason: reason, CallIdentifier: c.setup.CallIdentifier},
	}
	c.mu.Lock()
	h245Conn := c.h245Conn
	c.mu.Unlock()
	switch {
	case h245Conn != nil:
		if !byRemote {
			_ = c.sendH245(h245.EncodeEndSession())
		}
		defer h245Conn.Close()
	case h245Used && c.setup.Tunneling:
		ui.H245Control = [][]byte{h245.EncodeEndSession()}
	}
	if err := c.send(q931.ReleaseComplete, ui, func(m *q931.Message) {
		if cause != 0 {
			m.SetCause(cause)
		}
	}); err != nil {
		c.log.Debugw("cannot send ReleaseComplete", "error", err.Error())
	}
	// Let the peer read it and close; then close ourselves.
	if !byRemote {
		_ = c.conn.SetReadDeadline(time.Now().Add(releaseWait))
		select {
		case <-c.done:
		case <-time.After(releaseWait + 100*time.Millisecond):
		}
	}
	_ = c.conn.Close()
	c.finish(EndReason{ByRemote: byRemote, Reason: why})
}

func (c *Call) finish(r EndReason) {
	c.mu.Lock()
	defer c.mu.Unlock()
	select {
	case <-c.done:
		return
	default:
	}
	if c.end.Reason == "" {
		c.end = r
	}
	close(c.done)
}

// ----------------------------------------------------------------------------------------------
// Receiving

func (c *Call) read() {
	for {
		pkt, err := q931.ReadTPKT(c.conn)
		if err != nil {
			c.mu.Lock()
			released := c.released
			c.mu.Unlock()
			if !released {
				c.log.Infow("H.323 signalling connection lost", "error", err.Error())
				_ = c.conn.Close()
			}
			c.finish(EndReason{ByRemote: true, Reason: "connection lost"})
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
		if ui != nil && len(ui.H245Control) > 0 {
			c.queueH245(ui.H245Control)
		}
		switch msg.Type {
		case q931.ReleaseComplete:
			cause, _ := msg.Cause()
			c.mu.Lock()
			if c.end.Reason == "" {
				c.end = EndReason{ByRemote: true, Reason: "remote hangup", Cause: cause}
			}
			c.released = true
			c.mu.Unlock()
			_ = c.conn.Close()
			c.finish(EndReason{ByRemote: true, Reason: "remote hangup", Cause: cause})
			return
		case q931.StatusEnquiry:
			c.sendStatus()
		case q931.Information:
			if d, ok := msg.Get(q931.IEKeypad); ok {
				c.deliverDTMF(string(d))
			}
		}
	}
}

func (c *Call) sendStatus() {
	c.mu.Lock()
	state := byte(0x09) // connect request
	if c.connected {
		state = 0x0A // active
	}
	c.mu.Unlock()
	err := c.send(q931.Status, &h225.UserInformation{Body: h225.BodyStatus, Status: &h225.Status{CallIdentifier: c.setup.CallIdentifier}}, func(m *q931.Message) {
		m.SetCause(q931.CauseResponseToStatusEnq)
		m.Set(q931.IECallState, []byte{state})
	})
	if err != nil {
		c.log.Debugw("cannot send Status", "error", err.Error())
	}
}

func (c *Call) deliverDTMF(digits string) {
	for _, d := range digits {
		select {
		case c.dtmf <- string(d):
		default:
		}
	}
}

// queueH245 handles tunnelled H.245, or keeps it until the call is connected: replies can only
// be sent from then on.
func (c *Call) queueH245(elems [][]byte) {
	var msgs []*h245.Message
	for _, e := range elems {
		ms, err := h245.Decode(e)
		if err != nil {
			c.log.Debugw("H.245 message not fully decoded", "error", err.Error(), "messages", len(ms))
		}
		msgs = append(msgs, ms...)
	}
	c.mu.Lock()
	if !c.connected {
		c.pending = append(c.pending, msgs...)
		c.mu.Unlock()
		return
	}
	c.mu.Unlock()
	if err := c.sendH245(c.handleH245(msgs)...); err != nil {
		c.log.Debugw("cannot send H.245", "error", err.Error())
	}
}

// handleH245 runs the H.245 procedures and returns the replies.
func (c *Call) handleH245(msgs []*h245.Message) [][]byte {
	var out [][]byte
	for _, m := range msgs {
		c.log.Debugw("H.245 received", "message", m.String())
		switch {
		case m.Kind == h245.Request && m.Type == h245.ReqTCS && m.TCS != nil:
			out = append(out, h245.EncodeTCSAck(m.TCS.SeqNum))
		case m.Kind == h245.Request && m.Type == h245.ReqMSD && m.MSD != nil:
			master, ok := h245.Determine(c.ourMSD, *m.MSD)
			if !ok {
				master = false // identical numbers: yield
			}
			out = append(out, h245.EncodeMSDAck(!master))
		case m.Kind == h245.Request && m.Type == h245.ReqOLC && m.OLC != nil:
			out = append(out, c.onOLC(m.OLC)...)
		case m.Kind == h245.Request && m.Type == h245.ReqOLC:
			out = append(out, h245.EncodeOLCReject(1, h245.OLCRejectDataTypeNotSupported))
		case m.Kind == h245.Request && m.Type == h245.ReqCLC:
			out = append(out, h245.EncodeCLCAck(m.Channel))
		case m.Kind == h245.Request && m.Type == h245.ReqRoundTripDelay:
			out = append(out, h245.EncodeRoundTripDelayResponse(m.SeqNum))
		case m.Kind == h245.Response && m.Type == h245.RespOLCAck && m.OLCAck != nil:
			c.onOLCAck(m.OLCAck)
		case m.Kind == h245.Response && m.Type == h245.RespOLCReject:
			c.log.Infow("caller refused our audio channel")
			c.negotiationDone()
		case m.Kind == h245.Command && m.EndSession:
			go c.release(-1, q931.CauseNormalClearing, true, "remote hangup")
		case m.Kind == h245.Indication && m.Type == h245.IndUserInput:
			c.deliverDTMF(m.UserInput)
		case m.Kind == h245.Request:
			if fnu, ok := h245.EncodeFunctionNotUnderstood(m); ok {
				out = append(out, fnu)
			}
		}
	}
	return out
}

func (c *Call) negotiationDone() {
	c.mu.Lock()
	defer c.mu.Unlock()
	select {
	case <-c.negotiated:
	default:
		close(c.negotiated)
	}
}

// onOLC answers the caller's channel (no Fast Start): we accept its audio if we support the
// codec, then open ours with the same codec, since the media port has one codec both ways.
func (c *Call) onOLC(o *h245.OpenLogicalChannel) [][]byte {
	c.mu.Lock()
	p := c.answer
	c.mu.Unlock()
	if p == nil || o.Forward.Audio == nil || o.ForwardParams == nil || !slices.Contains(p.Codecs, o.Forward.Audio.Codec) {
		return [][]byte{h245.EncodeOLCReject(o.Channel, h245.OLCRejectDataTypeNotSupported)}
	}
	c.mu.Lock()
	if c.remoteOLC != nil {
		c.mu.Unlock()
		return [][]byte{h245.EncodeOLCReject(o.Channel, h245.OLCRejectUnspecified)}
	}
	c.remoteOLC = o
	c.ourCodec = o.Forward.Audio.Codec
	c.mu.Unlock()
	ack := h245.EncodeOLCAck(&h245.OpenLogicalChannelAck{
		Channel:             o.Channel,
		SessionID:           o.ForwardParams.SessionID,
		MediaChannel:        p.LocalRTP,
		MediaControlChannel: p.LocalRTCP,
	})
	audio := *o.Forward.Audio
	ours := h245.EncodeOLC(&h245.OpenLogicalChannel{
		Channel: sendChannel,
		Forward: h245.DataType{Audio: &audio},
		ForwardParams: &h245.ChannelParams{
			SessionID:           h245.AudioSession,
			MediaControlChannel: p.LocalRTCP,
			SilenceSuppression:  true,
		},
	})
	return [][]byte{ack, ours}
}

func (c *Call) onOLCAck(a *h245.OpenLogicalChannelAck) {
	if a.Channel != sendChannel {
		return
	}
	c.mu.Lock()
	c.ourOLCAck = a
	c.mu.Unlock()
	c.negotiationDone()
}

// ----------------------------------------------------------------------------------------------
// Listener

// Listener accepts H.323 calls.
type Listener struct {
	ln   net.Listener
	conf Config
	log  logger.Logger
}

// Listen listens for H.225.0 call signalling on addr (TCP).
func Listen(addr string, conf Config, log logger.Logger) (*Listener, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	return &Listener{ln: ln, conf: conf, log: log}, nil
}

// Addr is the listening address.
func (l *Listener) Addr() netip.AddrPort {
	a, _ := netip.ParseAddrPort(l.ln.Addr().String())
	return a
}

// Serve accepts connections until the listener is closed, handing each call with a valid Setup
// to handle in its own goroutine.
func (l *Listener) Serve(handle func(*Call)) error {
	for {
		conn, err := l.ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return nil
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				continue
			}
			return err
		}
		if tc, ok := conn.(*net.TCPConn); ok {
			_ = tc.SetKeepAlive(true)
			_ = tc.SetKeepAlivePeriod(30 * time.Second)
		}
		go func() {
			c, err := Accept(conn, l.conf, l.log)
			if err != nil {
				if !strings.Contains(err.Error(), "EOF") {
					l.log.Debugw("H.323 connection without a valid Setup", "remote", conn.RemoteAddr().String(), "error", err.Error())
				}
				return
			}
			handle(c)
		}()
	}
}

// Close stops listening. Calls in progress are not affected.
func (l *Listener) Close() error { return l.ln.Close() }
