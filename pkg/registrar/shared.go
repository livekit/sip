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
	"context"
	"time"
)

// What other registration front ends (the H.323 gatekeeper) share with the SIP registrar:
// extensions, the binding store, accounts and brute-force bans.

// NodeID is this node's ID, recorded on the bindings it creates.
func (r *Registrar) NodeID() string { return r.nodeID }

// Now is the registrar's clock.
func (r *Registrar) Now() time.Time { return r.now() }

// UpdateBindings atomically replaces an extension's bindings with what fn returns, given the
// current live ones (see Store.Update).
func (r *Registrar) UpdateBindings(ctx context.Context, ext string, now time.Time, fn func(cur []*Binding) ([]*Binding, error)) ([]*Binding, error) {
	return r.store.Update(ctx, AOR(ext, r.conf.Domain), now, fn)
}

// LookupAccount looks an account up with the configured Authenticator, within its timeout.
func (r *Registrar) LookupAccount(ctx context.Context, req AuthRequest) (AuthResult, error) {
	if req.Realm == "" {
		req.Realm = r.conf.Domain
	}
	ctx, cancel := context.WithTimeout(ctx, r.conf.Auth.Timeout)
	defer cancel()
	return r.auth.Lookup(ctx, req)
}

// Banned reports whether a source IP or username is banned after repeated failures.
func (r *Registrar) Banned(ip, username string) bool {
	return r.ipLim.banned(ip) || r.userLim.banned(username)
}

// AuthFailed records an authentication failure and reports whether it led to a ban.
func (r *Registrar) AuthFailed(ip, username string) bool {
	ipBanned, userBanned := r.ipLim.fail(ip), r.userLim.fail(username)
	return ipBanned || userBanned
}

// AuthSucceeded forgets the failures of a source IP and username.
func (r *Registrar) AuthSucceeded(ip, username string) {
	r.ipLim.succeed(ip)
	r.userLim.succeed(username)
}

// SortBindings orders bindings as the store returns them: oldest registration first.
func SortBindings(bs []*Binding) { sortBindings(bs) }

// SetAuthenticator replaces the configured account lookup (tests).
func (r *Registrar) SetAuthenticator(a Authenticator) { r.auth = a }
