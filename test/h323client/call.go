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
	"crypto/rand"
	"fmt"
	"math"
	"net"
	"net/netip"
	"sync/atomic"
	"time"

	"github.com/pion/rtp"

	"github.com/livekit/media-sdk/g711"

	"github.com/livekit/sip/pkg/h323/call"
	"github.com/livekit/sip/pkg/h323/h225"
	"github.com/livekit/sip/pkg/h323/h245"
)

// placeCall calls callAlias as a registered endpoint: ARQ, Setup with Fast Start, a tone as
// RTP for callDuration, then hang-up and DRQ.
func (c *client) placeCall(endpointID string, aliases []h225.AliasAddress, vendor h225.VendorIdentifier) error {
	var callID, confID h225.GUID
	_, _ = rand.Read(callID[:])
	_, _ = rand.Read(confID[:])
	dest := []h225.AliasAddress{h225.H323ID(callAlias)}
	if a := h225.DialedDigits(callAlias); h225.ValidAlias(a) {
		dest = []h225.AliasAddress{a}
	}
	resp, err := c.request(&h225.AdmissionRequest{
		CallModel:          -1,
		EndpointID:         endpointID,
		DestinationInfo:    dest,
		SrcInfo:            aliases,
		BandWidth:          1280,
		CallReferenceValue: uint16(callID[0])<<8 | uint16(callID[1]),
		ConferenceID:       confID,
		CallIdentifier:     callID,
		GatekeeperID:       c.gkID,
	})
	if err != nil {
		return err
	}
	acf, ok := resp.(*h225.AdmissionConfirm)
	if !ok {
		return fmt.Errorf("admission refused: %s", describe(resp))
	}

	udp, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero})
	if err != nil {
		return err
	}
	defer udp.Close()
	rtpAddr := netip.AddrPortFrom(c.local.Addr(), uint16(udp.LocalAddr().(*net.UDPAddr).Port))
	rtcpAddr := netip.AddrPortFrom(rtpAddr.Addr(), rtpAddr.Port()+1)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	fmt.Printf("-> Setup to %s, our RTP %s\n", acf.DestCallSignalAddr, rtpAddr)
	caller, err := call.Dial(ctx, call.DialParams{
		Addr:           acf.DestCallSignalAddr.String(),
		Calling:        aliases,
		Called:         dest,
		EndpointID:     endpointID,
		CallIdentifier: callID,
		ConferenceID:   confID,
		LocalRTP:       rtpAddr,
		LocalRTCP:      rtcpAddr,
		Codecs:         []h245.Audio{{Codec: h245.G711Ulaw64k, Frames: 20}},
		Vendor:         vendor,
	})
	if err != nil {
		return err
	}
	m, err := caller.Wait(ctx)
	if err != nil {
		disengage(c, endpointID, confID, callID)
		return err
	}
	fmt.Printf("<- Connect: codec %s, send RTP to %s, fast start %v\n", m.Codec, m.Remote, m.FastStart)

	received := exchangeMedia(udp, m, caller.Done(), func() int { return int(caller.Cause()) }, caller.Hangup)
	disengage(c, endpointID, confID, callID)
	if received == 0 {
		return fmt.Errorf("no RTP received")
	}
	return nil
}

func disengage(c *client, endpointID string, confID, callID h225.GUID) {
	if _, err := c.request(&h225.DisengageRequest{EndpointID: endpointID, ConferenceID: confID, Reason: h225.DRQNormalDrop, CallIdentifier: callID}); err != nil {
		fmt.Println("DRQ:", err)
	}
}

// exchangeMedia sends a 1 kHz tone as RTP to m.Remote and counts the RTP received on udp, until
// the call ends (done) or callDuration passes (then hangup). It returns the packets received.
func exchangeMedia(udp *net.UDPConn, m *call.Media, done <-chan struct{}, cause func() int, hangup func()) int64 {
	var received atomic.Int64
	var from atomic.Value
	go func() {
		buf := make([]byte, 1500)
		for {
			n, src, err := udp.ReadFromUDPAddrPort(buf)
			if err != nil {
				return
			}
			var p rtp.Packet
			if p.Unmarshal(buf[:n]) == nil {
				received.Add(1)
				from.Store(src.String())
			}
		}
	}()

	pt, encode := uint8(0), g711.EncodeULawTo
	if m.Codec == h245.G711Alaw64k {
		pt, encode = 8, g711.EncodeALawTo
	}
	if m.Codec == h245.G722_64k {
		fmt.Println("   G.722 agreed: no tone sent (this client encodes G.711 only)")
	}
	var ssrc [4]byte
	_, _ = rand.Read(ssrc[:])
	pcm := make([]int16, 160)
	payload := make([]byte, 160)
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	end := time.After(callDuration)
	report := time.NewTicker(5 * time.Second)
	defer report.Stop()
	var seq uint16
	var ts uint32
	sent := 0
loop:
	for {
		select {
		case <-ticker.C:
			if m.Codec == h245.G722_64k {
				continue
			}
			for i := range pcm {
				pcm[i] = int16(8000 * math.Sin(2*math.Pi*1000*float64(int(ts)+i)/8000))
			}
			encode(payload, pcm)
			p := rtp.Packet{Header: rtp.Header{Version: 2, PayloadType: pt, SequenceNumber: seq, Timestamp: ts, SSRC: uint32(ssrc[0])<<24 | uint32(ssrc[1])<<16 | uint32(ssrc[2])<<8 | uint32(ssrc[3]), Marker: seq == 0}, Payload: payload}
			b, _ := p.Marshal()
			if _, err := udp.WriteToUDPAddrPort(b, m.Remote); err == nil {
				sent++
			}
			seq++
			ts += 160
		case <-report.C:
			src, _ := from.Load().(string)
			fmt.Printf("   RTP sent %d, received %d (from %s)\n", sent, received.Load(), src)
		case <-done:
			fmt.Printf("<- the call was ended by the other side (cause %d)\n", cause())
			break loop
		case <-end:
			fmt.Println("-> ReleaseComplete")
			hangup()
			break loop
		}
	}
	src, _ := from.Load().(string)
	fmt.Printf("   RTP sent %d, received %d (from %s)\n", sent, received.Load(), src)
	return received.Load()
}
