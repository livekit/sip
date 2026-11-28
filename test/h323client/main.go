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

// Command h323client registers with an H.323 gatekeeper like an endpoint would: discovery
// (GRQ), registration (RRQ), keepalives, then unregistration (URQ), printing every answer.
//
//	go run ./test/h323client -gk 127.0.0.1:1719 -e164 1001 -h323id "Room A"
//	go run ./test/h323client -gk gk.example.com:1719 -e164 1001 -h323id roomA -password secret -auth md5
//
// With -call, it also calls an alias once registered (ARQ, then a Setup with Fast Start), sends a
// 1 kHz tone as G.711 µ-law RTP, reports the RTP it receives, and hangs up after -duration.
//
//	go run ./test/h323client -gk gk.example.com:1719 -e164 1001 -call my-test-room -duration 20s
//
// With -answer, it stays registered and answers calls to it: announced with H.460.18 (it offers
// the feature; the gatekeeper asks it to connect to it with a ServiceControlIndication), or
// placed directly to the call signalling port it listens on. It sends a tone and reports the RTP
// it receives, and hangs up after -duration.
//
//	go run ./test/h323client -gk gk.example.com:1719 -e164 2002 -answer
//	go run ./test/h323client -gk gk.example.com:1719 -e164 1001 -call 2002
package main

import (
	"crypto/rand"
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/netip"
	"os"
	"sync"
	"time"

	"github.com/livekit/sip/pkg/h323/h225"
	"github.com/livekit/sip/pkg/h323/h235"
	"github.com/livekit/sip/pkg/h323/per"
)

type client struct {
	conn     *net.UDPConn
	local    netip.AddrPort
	seq      uint16
	auth     string
	password string
	sender   string // our identity in H.235 tokens
	gkID     string
	verbose  bool

	mu      sync.Mutex
	waiters map[uint16]chan h225.Message // answers, by sequence number, once a reader runs
}

var (
	callAlias    string
	callDuration time.Duration
	answerMode   bool
	noH46018     bool
)

func main() {
	var (
		gk        = flag.String("gk", "127.0.0.1:1719", "gatekeeper RAS address")
		e164      = flag.String("e164", "", "E.164 alias (dialedDigits)")
		h323id    = flag.String("h323id", "", "name alias (h323-ID)")
		password  = flag.String("password", "", "H.235 password")
		auth      = flag.String("auth", "none", "token: none, md5 or h235.1")
		ttl       = flag.Uint("ttl", 60, "time to live to ask for, seconds (0: none)")
		keepalive = flag.Int("keepalives", 2, "keepalives to send before unregistering")
		every     = flag.Duration("every", 0, "pause between keepalives (default: a third of the granted TTL, at most 10s)")
		skipGRQ   = flag.Bool("no-grq", false, "register without discovery")
		stay      = flag.Bool("stay", false, "stay registered: keep sending keepalives until killed, never unregister")
		verbose   = flag.Bool("v", false, "print the messages in hex")
	)
	flag.StringVar(&callAlias, "call", "", "once registered, call this alias (a room)")
	flag.DurationVar(&callDuration, "duration", 20*time.Second, "how long the call lasts")
	flag.BoolVar(&answerMode, "answer", false, "stay registered and answer calls (H.460.18 or direct)")
	flag.BoolVar(&noH46018, "no-h46018", false, "with -answer: do not offer H.460.18 (calls come directly)")
	flag.Parse()
	if *e164 == "" && *h323id == "" {
		fmt.Fprintln(os.Stderr, "need -e164 and/or -h323id")
		os.Exit(2)
	}
	if err := run(*gk, *e164, *h323id, *password, *auth, uint32(*ttl), *keepalive, *every, *skipGRQ, *stay, *verbose); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run(gk, e164, h323id, password, auth string, ttl uint32, keepalives int, every time.Duration, skipGRQ, stay, verbose bool) error {
	raddr, err := net.ResolveUDPAddr("udp", gk)
	if err != nil {
		return err
	}
	conn, err := net.DialUDP("udp", nil, raddr)
	if err != nil {
		return err
	}
	defer conn.Close()
	c := &client{conn: conn, local: conn.LocalAddr().(*net.UDPAddr).AddrPort(), auth: auth, password: password, verbose: verbose}
	var aliases []h225.AliasAddress
	if e164 != "" {
		aliases = append(aliases, h225.DialedDigits(e164))
	}
	if h323id != "" {
		aliases = append(aliases, h225.H323ID(h323id))
	}
	c.sender = h235.AliasString(aliases[len(aliases)-1]) // the name, when there is one
	ras := []h225.TransportAddress{h225.NewTransportAddress(c.local)}
	// Without a call signalling listener, declare the usual port on our address.
	csa := []h225.TransportAddress{h225.NewTransportAddress(netip.AddrPortFrom(c.local.Addr(), 1720))}
	var features *h225.FeatureSet
	var callLn net.Listener
	if answerMode {
		if callLn, err = net.Listen("tcp", net.JoinHostPort(c.local.Addr().String(), "0")); err != nil {
			return err
		}
		defer callLn.Close()
		csa = []h225.TransportAddress{h225.NewTransportAddress(callLn.Addr().(*net.TCPAddr).AddrPort())}
		if !noH46018 {
			features = &h225.FeatureSet{Supported: []h225.GenericData{{ID: h225.GenericIdentifier{Standard: h225.FeatureH46018}}}}
		}
		stay = true
	}
	vendor := h225.VendorIdentifier{Vendor: h225.H221NonStandard{CountryCode: 181}, ProductID: []byte("livekit h323client"), VersionID: []byte("1")}
	fmt.Printf("local RAS address %s\n", c.local)

	if !skipGRQ {
		resp, err := c.request(&h225.GatekeeperRequest{
			ProtocolID:     h225.ProtocolID,
			RASAddress:     ras[0],
			EndpointType:   h225.EndpointType{Terminal: true, Vendor: &vendor},
			EndpointAlias:  aliases,
			AuthCapability: []int{h225.AuthPwdHash, h225.AuthPwdHash},
			AlgorithmOIDs:  []per.OID{h235.OIDMD5, h235.OIDAnnexDU},
		})
		if err != nil {
			return err
		}
		gcf, ok := resp.(*h225.GatekeeperConfirm)
		if !ok {
			return fmt.Errorf("discovery refused: %s", describe(resp))
		}
		c.gkID = gcf.GatekeeperID
	}

	resp, err := c.request(&h225.RegistrationRequest{
		ProtocolID:        h225.ProtocolID,
		DiscoveryComplete: !skipGRQ,
		CallSignalAddress: csa,
		RASAddress:        ras,
		TerminalType:      h225.EndpointType{Terminal: true, Vendor: &vendor},
		TerminalAlias:     aliases,
		GatekeeperID:      c.gkID,
		EndpointVendor:    vendor,
		TimeToLive:        ttl,
		FeatureSet:        features,
	})
	if err != nil {
		return err
	}
	rcf, ok := resp.(*h225.RegistrationConfirm)
	if !ok {
		return fmt.Errorf("registration refused: %s", describe(resp))
	}
	id, granted := rcf.EndpointID, rcf.TimeToLive
	if answerMode {
		fmt.Printf("   H.460.18 %v; waiting for calls (direct calls on %s)\n", rcf.FeatureSet.Has(h225.FeatureH46018), csa[0])
		a := &answerer{c: c, endpointID: id, aliases: aliases, vendor: vendor, name: h323id}
		c.startReader(a.onSCI)
		go a.serve(callLn)
	}
	if callAlias != "" {
		if err := c.placeCall(id, aliases, vendor); err != nil {
			fmt.Println("call failed:", err)
		}
		keepalives = 0
		stay = false
	}
	pause := every
	if pause == 0 {
		pause = time.Duration(max(granted, 3)) * time.Second / 3
		if !stay {
			pause = min(pause, 10*time.Second)
		}
	}
	for i := 0; stay || i < keepalives; i++ {
		time.Sleep(pause)
		resp, err := c.request(&h225.RegistrationRequest{
			ProtocolID:     h225.ProtocolID,
			RASAddress:     ras,
			TerminalType:   h225.EndpointType{Terminal: true},
			GatekeeperID:   c.gkID,
			EndpointVendor: vendor,
			TimeToLive:     ttl,
			KeepAlive:      true,
			EndpointID:     id,
			FeatureSet:     features,
		})
		if err != nil {
			return err
		}
		if _, ok := resp.(*h225.RegistrationConfirm); !ok {
			return fmt.Errorf("keepalive refused: %s", describe(resp))
		}
	}
	resp, err = c.request(&h225.UnregistrationRequest{
		CallSignalAddress: csa,
		EndpointAlias:     aliases,
		EndpointID:        id,
		GatekeeperID:      c.gkID,
		Reason:            -1,
	})
	if err != nil {
		return err
	}
	if _, ok := resp.(*h225.UnregistrationConfirm); !ok {
		return fmt.Errorf("unregistration refused: %s", describe(resp))
	}
	return nil
}

// request sends a request with a fresh sequence number and its password token, retransmitting
// like an endpoint (3 tries, 3 s apart), and returns the answer.
func (c *client) request(m h225.Message) (h225.Message, error) {
	c.mu.Lock()
	c.seq++
	seq := c.seq
	var answer chan h225.Message
	if c.waiters != nil {
		answer = make(chan h225.Message, 1)
		c.waiters[seq] = answer
	}
	c.mu.Unlock()
	now := uint32(time.Now().Unix())
	var tok *h225.CryptoH323Token
	switch c.auth {
	case "none", "":
	case "md5":
		alias := h225.H323ID(c.sender)
		t := h235.NewMD5Token(alias, c.password, now)
		tok = &t
	case "h235.1", "annexd", "hmac":
		var rnd [4]byte
		_, _ = rand.Read(rnd[:])
		t := h235.AnnexDToken(2, c.sender, c.gkID, now, int64(binary.BigEndian.Uint32(rnd[:])&0x7fffffff))
		tok = &t
	default:
		return nil, fmt.Errorf("unknown -auth %q", c.auth)
	}
	switch r := m.(type) {
	case *h225.GatekeeperRequest:
		r.RequestSeqNum = seq
	case *h225.RegistrationRequest:
		r.RequestSeqNum = seq
		if tok != nil {
			r.CryptoTokens = []h225.CryptoH323Token{*tok}
		}
	case *h225.UnregistrationRequest:
		r.RequestSeqNum = seq
		if tok != nil {
			r.CryptoTokens = []h225.CryptoH323Token{*tok}
		}
	case *h225.AdmissionRequest:
		r.RequestSeqNum = seq
		if tok != nil {
			r.CryptoTokens = []h225.CryptoH323Token{*tok}
		}
	case *h225.DisengageRequest:
		r.RequestSeqNum = seq
	}
	raw, err := h225.Encode(m)
	if err != nil {
		return nil, err
	}
	if tok != nil && tok.Kind == h225.CryptoNestedToken && m.Tag() != h225.TagGRQ {
		if err := h235.SignAnnexD(raw, c.password); err != nil {
			return nil, err
		}
	}
	fmt.Printf("-> %s seq=%d %s\n", m.Tag(), seq, summary(m))
	if c.verbose {
		fmt.Printf("   %x\n", raw)
	}
	buf := make([]byte, 65536)
	for try := 0; try < 3; try++ {
		if _, err := c.conn.Write(raw); err != nil {
			return nil, err
		}
		if answer != nil {
			select {
			case resp := <-answer:
				fmt.Printf("<- %s\n", describe(resp))
				return resp, nil
			case <-time.After(3 * time.Second):
				fmt.Println("   no answer, retrying")
				continue
			}
		}
		deadline := time.Now().Add(3 * time.Second)
		for {
			_ = c.conn.SetReadDeadline(deadline)
			n, err := c.conn.Read(buf)
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				break
			}
			if err != nil {
				return nil, err
			}
			resp, err := h225.Decode(buf[:n])
			if err != nil {
				fmt.Printf("<- undecodable answer (%v): %x\n", err, buf[:n])
				continue
			}
			if resp.SeqNum() != seq {
				continue // a late answer to an earlier try
			}
			fmt.Printf("<- %s\n", describe(resp))
			if c.verbose {
				fmt.Printf("   %x\n", buf[:n])
			}
			c.checkSignature(resp, buf[:n])
			return resp, nil
		}
		fmt.Println("   no answer, retrying")
	}
	return nil, errors.New("no answer from the gatekeeper")
}

// checkSignature verifies an H.235.1-signed answer.
func (c *client) checkSignature(m h225.Message, raw []byte) {
	var toks []h225.CryptoH323Token
	switch r := m.(type) {
	case *h225.RegistrationConfirm:
		toks = r.CryptoTokens
	case *h225.UnregistrationConfirm:
		toks = r.CryptoTokens
	}
	if len(toks) == 0 {
		return
	}
	cred, err := h235.Find(toks, raw)
	if err != nil {
		fmt.Printf("   answer token: %v\n", err)
		return
	}
	if err := cred.Verify(c.password); err != nil {
		fmt.Printf("   answer signature from %q does NOT verify: %v\n", cred.Username, err)
		return
	}
	fmt.Printf("   answer signed by %q, signature verified\n", cred.Username)
}

func summary(m h225.Message) string {
	switch r := m.(type) {
	case *h225.RegistrationRequest:
		if r.KeepAlive {
			return "keepalive endpointID=" + r.EndpointID
		}
		return fmt.Sprintf("aliases=%v ttl=%d", r.TerminalAlias, r.TimeToLive)
	case *h225.UnregistrationRequest:
		return "endpointID=" + r.EndpointID
	case *h225.AdmissionRequest:
		return fmt.Sprintf("dialing %v", r.DestinationInfo)
	}
	return ""
}

var rrjReasons = map[int]string{
	h225.RRJDiscoveryRequired: "discoveryRequired", h225.RRJInvalidCallSignalAddress: "invalidCallSignalAddress",
	h225.RRJInvalidRASAddress: "invalidRASAddress", h225.RRJDuplicateAlias: "duplicateAlias",
	h225.RRJUndefinedReason: "undefinedReason", h225.RRJResourceUnavailable: "resourceUnavailable",
	h225.RRJInvalidAlias: "invalidAlias", h225.RRJSecurityDenial: "securityDenial",
	h225.RRJFullRegistrationRequired: "fullRegistrationRequired",
}

func describe(m h225.Message) string {
	switch r := m.(type) {
	case *h225.GatekeeperConfirm:
		s := fmt.Sprintf("GCF gatekeeperID=%q ras=%s", r.GatekeeperID, r.RASAddress)
		if r.AuthMode >= 0 {
			s += fmt.Sprintf(" authMode=%d algorithm=%s", r.AuthMode, r.AlgorithmOID)
		}
		return s
	case *h225.GatekeeperReject:
		return fmt.Sprintf("GRJ reason=%d", r.Reason)
	case *h225.RegistrationConfirm:
		return fmt.Sprintf("RCF endpointID=%s ttl=%d aliases=%v h46018=%v", r.EndpointID, r.TimeToLive, r.TerminalAlias, r.FeatureSet.Has(h225.FeatureH46018))
	case *h225.RegistrationReject:
		name := rrjReasons[r.Reason]
		if name == "" {
			name = fmt.Sprint(r.Reason)
		}
		return "RRJ reason=" + name
	case *h225.UnregistrationConfirm:
		return "UCF"
	case *h225.AdmissionConfirm:
		return fmt.Sprintf("ACF callSignal=%s bandwidth=%d", r.DestCallSignalAddr, r.BandWidth)
	case *h225.AdmissionReject:
		return fmt.Sprintf("ARJ reason=%d", r.Reason)
	case *h225.DisengageConfirm:
		return "DCF"
	case *h225.UnregistrationReject:
		return fmt.Sprintf("URJ reason=%d", r.Reason)
	}
	return m.Tag().String()
}
