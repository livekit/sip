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

package main

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"time"

	"github.com/livekit/protocol/logger"

	"github.com/livekit/sip/pkg/h323/call"
	"github.com/livekit/sip/pkg/h323/h225"
	"github.com/livekit/sip/pkg/h323/h245"
	"github.com/livekit/sip/pkg/h323/q931"
)

// startReader reads the RAS socket from now on: answers go to their requests, and
// ServiceControlIndications (calls announced with H.460.18) to onSCI.
func (c *client) startReader(onSCI func(*h225.ServiceControlIndication)) {
	c.mu.Lock()
	c.waiters = make(map[uint16]chan h225.Message)
	c.mu.Unlock()
	_ = c.conn.SetReadDeadline(time.Time{})
	go func() {
		buf := make([]byte, 65536)
		for {
			n, err := c.conn.Read(buf)
			if err != nil {
				return
			}
			m, err := h225.Decode(buf[:n])
			if err != nil {
				fmt.Printf("<- undecodable RAS message (%v): %x\n", err, buf[:n])
				continue
			}
			if sci, ok := m.(*h225.ServiceControlIndication); ok {
				go onSCI(sci)
				continue
			}
			c.mu.Lock()
			ch := c.waiters[m.SeqNum()]
			delete(c.waiters, m.SeqNum())
			c.mu.Unlock()
			if ch != nil {
				ch <- m
			}
		}
	}()
}

// answerer answers the calls placed to us.
type answerer struct {
	c          *client
	endpointID string
	aliases    []h225.AliasAddress
	vendor     h225.VendorIdentifier
	name       string
}

// onSCI answers an H.460.18 incoming call indication: SCR, then a connection to the gatekeeper's
// call signalling address, announced with a Facility naming the call.
func (a *answerer) onSCI(sci *h225.ServiceControlIndication) {
	ici, ok := sci.IncomingCall()
	fmt.Printf("<- SCI seq=%d incoming call %v\n", sci.RequestSeqNum, ok)
	scr, err := h225.Encode(&h225.ServiceControlResponse{RequestSeqNum: sci.RequestSeqNum, Result: 0})
	if err == nil {
		_, _ = a.c.conn.Write(scr)
		fmt.Printf("-> SCR seq=%d\n", sci.RequestSeqNum)
	}
	if !ok {
		return
	}
	conn, err := net.DialTimeout("tcp", ici.CallSignallingAddress.String(), 5*time.Second)
	if err != nil {
		fmt.Println("   cannot connect for the call:", err)
		return
	}
	ui := &h225.UserInformation{Body: h225.BodyFacility, Facility: &h225.Facility{Reason: h225.FacilityUndefinedReason, CallIdentifier: ici.CallID}}
	enc, err := ui.Encode()
	if err != nil {
		_ = conn.Close()
		return
	}
	if err := q931.WriteTPKT(conn, (&q931.Message{Type: q931.Facility, UserUser: enc}).Encode()); err != nil {
		_ = conn.Close()
		return
	}
	fmt.Printf("-> Facility on a new connection to %s\n", ici.CallSignallingAddress)
	a.answer(conn)
}

// serve answers calls placed directly to our call signalling port.
func (a *answerer) serve(ln net.Listener) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		fmt.Printf("<- direct call signalling connection from %s\n", conn.RemoteAddr())
		go a.answer(conn)
	}
}

// answer reads the Setup, asks the gatekeeper to answer (ARQ), rings, answers, then exchanges
// media until the call ends.
func (a *answerer) answer(conn net.Conn) {
	local := a.c.local.Addr()
	c, err := call.Accept(conn, call.Config{
		Vendor:        a.vendor,
		DisplayName:   a.name,
		H245Advertise: local,
	}, logger.GetLogger())
	if err != nil {
		fmt.Println("   no valid Setup:", err)
		return
	}
	s := c.Setup()
	fmt.Printf("<- Setup from %v (%q) to %v, fast start %d, tunnelling %v\n", s.Calling, s.DisplayName, s.Called, len(s.FastStart), s.Tunneling)
	resp, err := a.c.request(&h225.AdmissionRequest{
		CallModel:          -1,
		EndpointID:         a.endpointID,
		DestinationInfo:    a.aliases,
		SrcInfo:            s.Calling,
		BandWidth:          1280,
		CallReferenceValue: s.CallRef,
		ConferenceID:       s.ConferenceID,
		CallIdentifier:     s.CallIdentifier,
		AnswerCall:         true,
		GatekeeperID:       a.c.gkID,
	})
	if _, ok := resp.(*h225.AdmissionConfirm); err != nil || !ok {
		fmt.Println("   answer not admitted")
		c.Reject(h225.RCNoPermission, q931.CauseCallRejected)
		return
	}
	if err := c.Alerting(); err != nil {
		return
	}
	fmt.Println("-> Alerting")
	time.Sleep(time.Second)

	udp, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero})
	if err != nil {
		c.Reject(-1, q931.CauseTemporaryFailure)
		return
	}
	defer udp.Close()
	rtpAddr := netip.AddrPortFrom(local, uint16(udp.LocalAddr().(*net.UDPAddr).Port))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	fmt.Printf("-> Connect, our RTP %s\n", rtpAddr)
	m, err := c.Answer(ctx, call.AnswerParams{
		LocalRTP:  rtpAddr,
		LocalRTCP: netip.AddrPortFrom(local, rtpAddr.Port()+1),
		Codecs:    []h245.AudioCodec{h245.G711Ulaw64k, h245.G711Alaw64k}, // what we can encode
	})
	if err != nil {
		fmt.Println("   media negotiation failed:", err)
		c.Hangup()
		disengage(a.c, a.endpointID, s.ConferenceID, s.CallIdentifier)
		return
	}
	fmt.Printf("   media: codec %s, send RTP to %s, fast start %v\n", m.Codec, m.Remote, m.FastStart)
	received := exchangeMedia(udp, m, c.Done(), func() int { return int(c.EndReason().Cause) }, c.Hangup)
	disengage(a.c, a.endpointID, s.ConferenceID, s.CallIdentifier)
	if received == 0 {
		fmt.Println("   no RTP received")
	}
}
