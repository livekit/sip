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

	"fmt"
	"net"
	"net/netip"
	"sync"
	"time"

	"github.com/livekit/sip/pkg/h323/h225"
	"github.com/livekit/sip/pkg/h323/h245"
	"github.com/livekit/sip/pkg/h323/q931"
)

// The calling side, for tests and the test client: it places a call the way an endpoint would.

// DialParams describe a call to place.
type DialParams struct {
	Addr       string // the called endpoint's call signalling address
	Calling    []h225.AliasAddress
	Called     []h225.AliasAddress
	EndpointID string
	// CallIdentifier and ConferenceID, as given in the ARQ; random when zero.
	CallIdentifier h225.GUID
	ConferenceID   h225.GUID
	CallRef        uint16
	LocalRTP       netip.AddrPort
	LocalRTCP      netip.AddrPort
	Codecs         []h245.Audio
	// NoFastStart negotiates media with H.245 after Connect instead.
	NoFastStart bool
	// NoTunneling asks for a separate H.245 connection (as Poly endpoints do), connecting to
	// the address given in the Connect.
	NoTunneling bool
	Vendor      h225.VendorIdentifier
}

// Caller is an outgoing call.
type Caller struct {
	p    DialParams
	conn net.Conn

	writeMu sync.Mutex
	mu      sync.Mutex
	media   *Media
	cause   byte
	ended   bool
	done    chan struct{}
	ready   chan struct{}
	// no fast start
	theirOLCAck *h245.OpenLogicalChannelAck
	ourCodec    h245.Audio
	sentOLC     bool
	gotTCS      bool
	h245Conn    net.Conn
	gotTCSAck   bool
	gotMSD      bool
}

func randomGUID() h225.GUID {
	var g h225.GUID
	_, _ = rand.Read(g[:])
	return g
}

// Dial connects and sends the Setup.
func Dial(ctx context.Context, p DialParams) (*Caller, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", p.Addr)
	if err != nil {
		return nil, err
	}
	if p.CallIdentifier == (h225.GUID{}) {
		p.CallIdentifier = randomGUID()
	}
	if p.ConferenceID == (h225.GUID{}) {
		p.ConferenceID = randomGUID()
	}
	if p.CallRef == 0 {
		p.CallRef = uint16(p.CallIdentifier[0])<<8 | uint16(p.CallIdentifier[1])&0x7fff | 1
		p.CallRef &= 0x7fff
	}
	c := &Caller{p: p, conn: conn, done: make(chan struct{}), ready: make(chan struct{})}
	local, _ := netip.ParseAddrPort(conn.LocalAddr().String())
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
	err = c.send(q931.Setup, &h225.UserInformation{Body: h225.BodySetup, Setup: setup}, func(m *q931.Message) {
		m.Set(q931.IEBearerCapability, []byte{0x88, 0x90, 0xa5})
		for _, a := range p.Called {
			if a.Kind == h225.AliasDialedDigits {
				m.SetPartyNumber(q931.IECalledParty, a.Value)
				break
			}
		}
	})
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	go c.read()
	return c, nil
}

func (c *Caller) send(t q931.MessageType, ui *h225.UserInformation, prepare func(*q931.Message)) error {
	m := &q931.Message{Type: t, CallRef: c.p.CallRef}
	ui.H245Tunneling = !c.p.NoTunneling
	enc, err := ui.Encode()
	if err != nil {
		return err
	}
	m.UserUser = enc
	if prepare != nil {
		prepare(m)
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_ = c.conn.SetWriteDeadline(time.Now().Add(writeTimeout))
	return q931.WriteTPKT(c.conn, m.Encode())
}

func (c *Caller) sendH245(pdus ...[]byte) {
	if len(pdus) == 0 {
		return
	}
	c.mu.Lock()
	conn := c.h245Conn
	c.mu.Unlock()
	if conn != nil {
		c.writeMu.Lock()
		defer c.writeMu.Unlock()
		for _, p := range pdus {
			_ = q931.WriteTPKT(conn, p)
		}
		return
	}
	_ = c.send(q931.Facility, &h225.UserInformation{Body: h225.BodyEmpty, H245Control: pdus}, nil)
}

// connectH245 opens the separate H.245 connection to the called side.
func (c *Caller) connectH245(addr netip.AddrPort) {
	conn, err := net.DialTimeout("tcp", addr.String(), 5*time.Second)
	if err != nil {
		return
	}
	c.mu.Lock()
	c.h245Conn = conn
	c.mu.Unlock()
	go func() {
		for {
			pkt, err := q931.ReadH245(conn)
			if err != nil {
				return
			}
			c.onH245([][]byte{pkt})
		}
	}()
}

// Wait waits until media is agreed (the call is connected), or the call is refused.
func (c *Caller) Wait(ctx context.Context) (*Media, error) {
	select {
	case <-c.ready:
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.media, nil
	case <-c.done:
		c.mu.Lock()
		defer c.mu.Unlock()
		return nil, fmt.Errorf("call ended (cause %d)", c.cause)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Done is closed when the call ends.
func (c *Caller) Done() <-chan struct{} { return c.done }

// Cause is the Q.850 cause the called side gave when it ended the call.
func (c *Caller) Cause() byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cause
}

// SendDigit sends a DTMF digit with an H.245 user input indication.
func (c *Caller) SendDigit(d string) { c.sendH245(h245.EncodeUserInput(d)) }

// Hangup ends the call.
func (c *Caller) Hangup() {
	_ = c.send(q931.ReleaseComplete, &h225.UserInformation{
		Body:            h225.BodyReleaseComplete,
		ReleaseComplete: &h225.ReleaseComplete{Reason: -1, CallIdentifier: c.p.CallIdentifier},
		H245Control:     [][]byte{h245.EncodeEndSession()},
	}, func(m *q931.Message) { m.SetCause(q931.CauseNormalClearing) })
	_ = c.conn.Close()
	c.mu.Lock()
	if c.h245Conn != nil {
		_ = c.h245Conn.Close()
	}
	c.mu.Unlock()
	c.end(0)
}

func (c *Caller) end(cause byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ended {
		return
	}
	c.ended, c.cause = true, cause
	close(c.done)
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

func (c *Caller) read() {
	for {
		pkt, err := q931.ReadTPKT(c.conn)
		if err != nil {
			_ = c.conn.Close()
			c.end(0)
			return
		}
		msg, err := q931.Decode(pkt)
		if err != nil {
			continue
		}
		var ui *h225.UserInformation
		if msg.UserUser != nil {
			ui, _ = h225.DecodeUserInformation(msg.UserUser)
		}
		if ui != nil && len(ui.H245Control) > 0 {
			c.onH245(ui.H245Control)
		}
		switch msg.Type {
		case q931.Connect:
			if ui != nil && ui.Answer != nil && len(ui.Answer.FastStart) > 0 {
				codec, remote, ok := h245.Accepted(ui.Answer.FastStart)
				if ok {
					c.setReady(&Media{Codec: codec, Remote: remote, FastStart: true})
					continue
				}
			}
			if ui != nil && ui.Answer != nil && ui.Answer.H245Address.IsValid() {
				c.connectH245(ui.Answer.H245Address.AddrPort)
			}
			c.maybeOpen()
		case q931.ReleaseComplete:
			cause, _ := msg.Cause()
			_ = c.conn.Close()
			c.end(cause)
			return
		case q931.StatusEnquiry:
		}
	}
}

// maybeOpen opens our audio channel once capabilities are exchanged (no fast start).
func (c *Caller) maybeOpen() {
	c.mu.Lock()
	if c.sentOLC || !c.gotTCS || c.media != nil || len(c.p.Codecs) == 0 || !c.p.NoFastStart {
		c.mu.Unlock()
		return
	}
	c.sentOLC = true
	c.ourCodec = c.p.Codecs[0]
	a := c.ourCodec
	c.mu.Unlock()
	c.sendH245(h245.EncodeOLC(&h245.OpenLogicalChannel{
		Channel:       1,
		Forward:       h245.DataType{Audio: &a},
		ForwardParams: &h245.ChannelParams{SessionID: h245.AudioSession, MediaControlChannel: c.p.LocalRTCP},
	}))
}

func (c *Caller) onH245(elems [][]byte) {
	var out [][]byte
	for _, e := range elems {
		ms, _ := h245.Decode(e)
		for _, m := range ms {
			switch {
			case m.Kind == h245.Request && m.Type == h245.ReqTCS && m.TCS != nil:
				c.mu.Lock()
				c.gotTCS = true
				c.mu.Unlock()
				out = append(out, h245.EncodeTCSAck(m.TCS.SeqNum),
					h245.EncodeTCS(&h245.TerminalCapabilitySet{SeqNum: 1, Audio: c.p.Codecs}))
			case m.Kind == h245.Request && m.Type == h245.ReqMSD:
				c.mu.Lock()
				c.gotMSD = true
				c.mu.Unlock()
				// We are a terminal (50); the gatekeeper side announces less, so we are master.
				out = append(out, h245.EncodeMSDAck(false))
			case m.Kind == h245.Response && m.Type == h245.RespTCSAck:
				c.mu.Lock()
				c.gotTCSAck = true
				c.mu.Unlock()
			case m.Kind == h245.Request && m.Type == h245.ReqOLC && m.OLC != nil:
				out = append(out, h245.EncodeOLCAck(&h245.OpenLogicalChannelAck{
					Channel: m.OLC.Channel, SessionID: h245.AudioSession, MediaChannel: c.p.LocalRTP, MediaControlChannel: c.p.LocalRTCP,
				}))
			case m.Kind == h245.Response && m.Type == h245.RespOLCAck && m.OLCAck != nil:
				c.mu.Lock()
				codec := c.ourCodec.Codec
				c.mu.Unlock()
				c.setReady(&Media{Codec: codec, Remote: m.OLCAck.MediaChannel})
			case m.Kind == h245.Request && m.Type == h245.ReqRoundTripDelay:
				out = append(out, h245.EncodeRoundTripDelayResponse(m.SeqNum))
			case m.Kind == h245.Command && m.EndSession:
			}
		}
	}
	if len(out) > 0 {
		c.sendH245(out...)
	}
	c.maybeOpen()
}
