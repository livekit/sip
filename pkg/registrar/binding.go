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

// Package registrar is the SIP registrar: endpoints register under an address of record (AOR)
// such as 1001@crc.daakia.ai, and calls to that AOR find where to reach them.
//
// Registrations (bindings) are temporary state: each expires unless the endpoint refreshes it.
// They are kept in a Store (Redis in production) shared by every SIP node.
package registrar

import (
	"strings"
	"time"
)

// Protocol of a binding. SIP registrations and H.323 gatekeeper registrations (pkg/gatekeeper)
// share the store: an extension may have devices of both kinds.
const (
	ProtocolSIP  = "sip"
	ProtocolH323 = "h323"
)

// Binding is one registered contact of an AOR (RFC 3261 §10).
type Binding struct {
	AOR      string `json:"aor"`
	Protocol string `json:"protocol"`
	// Contact is the URI the endpoint registered, e.g. sip:1001@192.168.1.9:5060;transport=tcp.
	Contact string `json:"contact"`
	// Received is the address the REGISTER came from (ip:port). Requests to the endpoint are sent
	// there, so they pass its NAT and reuse its TCP/TLS connection.
	Received  string `json:"received"`
	Transport string `json:"transport"` // udp, tcp or tls
	// NodeID is the SIP node that received the registration and holds its connection.
	NodeID string `json:"node_id"`

	ExpiresAt    time.Time `json:"expires_at"`
	RegisteredAt time.Time `json:"registered_at"`
	CallID       string    `json:"call_id"`
	CSeq         uint32    `json:"cseq"`
	// Instance is the +sip.instance parameter (RFC 5626), a stable device identity.
	Instance string `json:"instance,omitempty"`
	RegID    string `json:"reg_id,omitempty"`
	Q        string `json:"q,omitempty"`

	UserAgent   string `json:"user_agent,omitempty"`
	DeviceID    string `json:"device_id,omitempty"`
	DisplayName string `json:"display_name,omitempty"`
}

// Key identifies a binding within its AOR: for H.323 the endpoint identifier the gatekeeper
// assigned; for SIP the device instance when known, else the contact URI.
func (b *Binding) Key() string {
	if b.Protocol == ProtocolH323 {
		return "h323:" + b.DeviceID
	}
	if b.Instance != "" {
		return "instance:" + b.Instance
	}
	return "contact:" + b.Contact
}

// IsSIP reports whether the binding is a SIP registration (bindings stored before the protocol
// was recorded are SIP).
func (b *Binding) IsSIP() bool {
	return b.Protocol == "" || b.Protocol == ProtocolSIP
}

// SIPOnly returns the SIP bindings of a list.
func SIPOnly(bs []*Binding) []*Binding {
	out := make([]*Binding, 0, len(bs))
	for _, b := range bs {
		if b.IsSIP() {
			out = append(out, b)
		}
	}
	return out
}

// Expired reports whether the binding has expired at now.
func (b *Binding) Expired(now time.Time) bool {
	return !now.Before(b.ExpiresAt)
}

// RemainingSeconds is the binding's remaining lifetime, as reported in a REGISTER response.
func (b *Binding) RemainingSeconds(now time.Time) int {
	d := b.ExpiresAt.Sub(now)
	if d <= 0 {
		return 0
	}
	return int((d + time.Second - 1) / time.Second)
}

// AOR builds an address of record. Users are case-sensitive in SIP; hosts are not.
func AOR(user, domain string) string {
	return user + "@" + strings.ToLower(domain)
}
