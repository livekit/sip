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

package registrar

import (
	"net/netip"
	"slices"
	"time"
)

// ContactSpec is one Contact of a REGISTER.
type ContactSpec struct {
	URI      string // as registered, without the header's parameters
	Host     string // host of the URI, to tell whether the endpoint is behind NAT
	Wildcard bool   // Contact: *

	Expires    int // the contact's expires parameter, if HasExpires
	HasExpires bool
	Instance   string // +sip.instance
	RegID      string // reg-id
	Q          string
}

// RegisterRequest is a parsed, authenticated REGISTER.
type RegisterRequest struct {
	AOR      string
	Contacts []ContactSpec
	// Expires is the Expires header, if HasExpires.
	Expires    int
	HasExpires bool
	CallID     string
	CSeq       uint32

	Source    string // ip:port the request came from
	Transport string
	NodeID    string

	UserAgent   string
	DeviceID    string
	DisplayName string
}

// Policy is the registrar's expiry and contact policy.
type Policy struct {
	DefaultExpires int
	MinExpires     int
	MaxExpires     int
	NATMaxExpires  int
	MaxContacts    int
}

// RegisterResult is the outcome of a REGISTER.
type RegisterResult struct {
	Status int    // SIP status to answer with
	Reason string // reason phrase, when not the default
	// MinExpires is set with 423 Interval Too Brief.
	MinExpires int
	// Bindings are the AOR's bindings after the request, listed in a 200 OK.
	Bindings []*Binding
	// Changed reports whether the stored bindings change.
	Changed bool
}

const (
	statusOK                 = 200
	statusBadRequest         = 400
	statusIntervalTooBrief   = 423
	statusServerInternalErr  = 500
	reasonOutOfOrderRegister = "Out of order REGISTER"
)

// behindNAT reports whether the endpoint registered an address other than the one its request
// came from: then only its source address reaches it, and only while its NAT binding lasts.
func behindNAT(contactHost, source string) bool {
	src, err := netip.ParseAddrPort(source)
	if err != nil {
		return false
	}
	h, err := netip.ParseAddr(contactHost)
	if err != nil {
		return false // a host name: cannot tell
	}
	return h.Unmap() != src.Addr().Unmap()
}

// applyRegister processes a REGISTER against an AOR's current bindings (RFC 3261 §10.3), and
// returns the bindings to store and the response. Nothing is changed unless Status is 200.
func applyRegister(cur []*Binding, req RegisterRequest, p Policy, now time.Time) RegisterResult {
	if len(req.Contacts) == 0 {
		// A query: list the current bindings.
		return RegisterResult{Status: statusOK, Bindings: cur}
	}

	// Contact: * removes every binding. It must be alone, with Expires: 0.
	for _, c := range req.Contacts {
		if !c.Wildcard {
			continue
		}
		if len(req.Contacts) != 1 || !req.HasExpires || req.Expires != 0 {
			return RegisterResult{Status: statusBadRequest, Reason: "Invalid wildcard Contact"}
		}
		sipCur := SIPOnly(cur)
		for _, b := range sipCur {
			if b.CallID == req.CallID && req.CSeq <= b.CSeq {
				return RegisterResult{Status: statusServerInternalErr, Reason: reasonOutOfOrderRegister}
			}
		}
		// Only the SIP registrations go: the extension's H.323 devices are not the REGISTER's.
		next := slices.DeleteFunc(slices.Clone(cur), (*Binding).IsSIP)
		return RegisterResult{Status: statusOK, Bindings: next, Changed: len(sipCur) > 0}
	}

	type change struct {
		b      Binding
		remove bool
	}
	changes := make([]change, 0, len(req.Contacts))
	for _, c := range req.Contacts {
		exp := p.DefaultExpires
		switch {
		case c.HasExpires:
			exp = c.Expires
		case req.HasExpires:
			exp = req.Expires
		}
		if exp != 0 && exp < p.MinExpires {
			return RegisterResult{Status: statusIntervalTooBrief, MinExpires: p.MinExpires}
		}
		limit := p.MaxExpires
		if behindNAT(c.Host, req.Source) {
			limit = p.NATMaxExpires
		}
		exp = min(exp, limit)

		b := Binding{
			AOR:          req.AOR,
			Protocol:     ProtocolSIP,
			Contact:      c.URI,
			Received:     req.Source,
			Transport:    req.Transport,
			NodeID:       req.NodeID,
			ExpiresAt:    now.Add(time.Duration(exp) * time.Second),
			RegisteredAt: now,
			CallID:       req.CallID,
			CSeq:         req.CSeq,
			Instance:     c.Instance,
			RegID:        c.RegID,
			Q:            c.Q,
			UserAgent:    req.UserAgent,
			DeviceID:     req.DeviceID,
			DisplayName:  req.DisplayName,
		}
		if old := findBinding(cur, b.Key()); old != nil {
			if old.CallID == req.CallID && req.CSeq <= old.CSeq {
				return RegisterResult{Status: statusServerInternalErr, Reason: reasonOutOfOrderRegister}
			}
			b.RegisteredAt = old.RegisteredAt
		}
		changes = append(changes, change{b: b, remove: exp == 0})
	}

	next := slices.Clone(cur)
	for _, ch := range changes {
		key := ch.b.Key()
		next = slices.DeleteFunc(next, func(b *Binding) bool { return b.Key() == key })
		if !ch.remove {
			b := ch.b
			next = append(next, &b)
		}
	}
	sortBindings(next)
	// Too many devices on one AOR: the oldest registrations go.
	if p.MaxContacts > 0 && len(next) > p.MaxContacts {
		next = next[len(next)-p.MaxContacts:]
	}
	return RegisterResult{Status: statusOK, Bindings: next, Changed: true}
}

func findBinding(bs []*Binding, key string) *Binding {
	for _, b := range bs {
		if b.Key() == key {
			return b
		}
	}
	return nil
}
