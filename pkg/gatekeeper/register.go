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
	"net/netip"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/livekit/sip/pkg/config"
	"github.com/livekit/sip/pkg/h323/h225"
	"github.com/livekit/sip/pkg/registrar"
)

// keepaliveGrace keeps a binding a little past its time to live, for a keepalive that arrives
// late (endpoints refresh right at expiry, and RAS retransmits after seconds).
const keepaliveGrace = 30 * time.Second

// grantTTL is the time to live given to an endpoint that asked for requested seconds (0: none).
func grantTTL(conf config.GatekeeperConfig, requested uint32, natted, h46018 bool) int {
	ttl := conf.DefaultTTL
	if requested > 0 {
		ttl = int(min(requested, uint32(conf.MaxTTL)))
	}
	ttl = max(ttl, conf.MinTTL)
	if natted {
		ttl = min(ttl, conf.NATMaxTTL)
		if h46018 {
			// Its keepalives hold open the NAT binding we announce calls through.
			ttl = min(ttl, conf.H46018TTL)
		}
	}
	return min(ttl, conf.MaxTTL)
}

// behindNAT reports whether the endpoint's RRQ came from somewhere else than the RAS address
// it declares: then only that source reaches it, while its NAT keeps the mapping.
func behindNAT(declared, source netip.AddrPort) bool {
	if !declared.IsValid() {
		return false
	}
	return declared.Addr().Unmap() != source.Addr().Unmap()
}

var extensionRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+\-]*$`)

// ValidExtension reports whether s can be the user part of an extension's AOR.
func ValidExtension(s string) bool { return len(s) <= 64 && extensionRe.MatchString(s) }

// extensionFromAliases picks the extension an endpoint registers when the account does not
// name one: its E.164 number, else a name usable as an extension (no spaces), else the user
// part of an e-mail or URL alias.
func extensionFromAliases(as []h225.AliasAddress) string {
	for _, a := range as {
		if a.Kind == h225.AliasDialedDigits && ValidExtension(a.Value) {
			return a.Value
		}
	}
	for _, a := range as {
		if a.Kind == h225.AliasH323ID && ValidExtension(a.Value) {
			return a.Value
		}
	}
	for _, a := range as {
		if a.Kind != h225.AliasEmail && a.Kind != h225.AliasURL {
			continue
		}
		v := a.Value
		if i := strings.Index(v, ":"); i >= 0 && !strings.Contains(v[:i], "@") {
			v = v[i+1:] // h323:, sip:...
		}
		if i := strings.Index(v, "@"); i > 0 && ValidExtension(v[:i]) {
			return v[:i]
		}
	}
	return ""
}

// displayName is the endpoint's name alias, for the binding's display name.
func displayName(as []h225.AliasAddress) string {
	for _, a := range as {
		if a.Kind == h225.AliasH323ID {
			return a.Value
		}
	}
	return ""
}

func firstIP(ts []h225.TransportAddress) netip.AddrPort {
	for _, t := range ts {
		if t.IsValid() && !t.Addr().IsUnspecified() {
			return t.AddrPort
		}
	}
	return netip.AddrPort{}
}

// contactOf is the contact URI recorded for an H.323 binding.
func contactOf(ext string, callSignal netip.AddrPort) string {
	return "h323:" + ext + "@" + callSignal.String()
}

// registration is an accepted full RRQ, ready to be stored.
type registration struct {
	AOR         string
	Extension   string
	EndpointID  string
	CallSignal  netip.AddrPort
	Source      netip.AddrPort
	TTL         int
	NodeID      string
	UserAgent   string
	DisplayName string
}

// applyRRQ adds or replaces an endpoint's binding among an extension's bindings. A binding of
// the same endpoint identifier, or from the same call signalling address (the device rebooted
// and registered anew), is replaced. It returns the next bindings and the identifiers of the
// endpoints it replaced.
func applyRRQ(cur []*registrar.Binding, reg registration, maxContacts int, now time.Time) (next []*registrar.Binding, replaced []string) {
	b := &registrar.Binding{
		AOR:          reg.AOR,
		Protocol:     registrar.ProtocolH323,
		Contact:      contactOf(reg.Extension, reg.CallSignal),
		Received:     reg.Source.String(),
		Transport:    "udp",
		NodeID:       reg.NodeID,
		ExpiresAt:    now.Add(time.Duration(reg.TTL)*time.Second + keepaliveGrace),
		RegisteredAt: now,
		UserAgent:    reg.UserAgent,
		DeviceID:     reg.EndpointID,
		DisplayName:  reg.DisplayName,
	}
	next = make([]*registrar.Binding, 0, len(cur)+1)
	for _, c := range cur {
		if c.Protocol == registrar.ProtocolH323 && (c.DeviceID == reg.EndpointID || c.Contact == b.Contact) {
			if c.DeviceID == reg.EndpointID {
				b.RegisteredAt = c.RegisteredAt
			} else {
				replaced = append(replaced, c.DeviceID)
			}
			continue
		}
		next = append(next, c)
	}
	next = append(next, b)
	registrar.SortBindings(next)
	// Too many devices on the extension: the oldest registrations go, as for SIP.
	if maxContacts > 0 && len(next) > maxContacts {
		for _, c := range next[:len(next)-maxContacts] {
			if c.Protocol == registrar.ProtocolH323 && c != b {
				replaced = append(replaced, c.DeviceID)
			}
		}
		next = next[len(next)-maxContacts:]
		if !slices.Contains(next, b) {
			// Never drop the registration being made.
			if c := next[0]; c.Protocol == registrar.ProtocolH323 {
				replaced = append(replaced, c.DeviceID)
			}
			next = append(next[1:], b)
		}
	}
	return next, replaced
}

// refreshBinding extends an endpoint's binding (a keepalive). It reports false when the
// binding is gone.
func refreshBinding(cur []*registrar.Binding, id string, ttl int, source netip.AddrPort, nodeID string, now time.Time) ([]*registrar.Binding, bool) {
	for i, c := range cur {
		if c.Protocol != registrar.ProtocolH323 || c.DeviceID != id {
			continue
		}
		b := *c
		b.ExpiresAt = now.Add(time.Duration(ttl)*time.Second + keepaliveGrace)
		b.Received = source.String()
		b.NodeID = nodeID
		next := slices.Clone(cur)
		next[i] = &b
		return next, true
	}
	return cur, false
}

// removeBinding drops an endpoint's binding. It reports false when there was none.
func removeBinding(cur []*registrar.Binding, id string) ([]*registrar.Binding, bool) {
	next := slices.DeleteFunc(slices.Clone(cur), func(c *registrar.Binding) bool {
		return c.Protocol == registrar.ProtocolH323 && c.DeviceID == id
	})
	return next, len(next) != len(cur)
}
