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
	"errors"
	"time"

	"github.com/livekit/sip/pkg/config"
)

// AuthRequest describes an endpoint asking to register, or to place a call.
type AuthRequest struct {
	Username string
	Realm    string
	// DeviceID identifies the device when known: its +sip.instance, or a MAC address found in
	// the User-Agent or Contact.
	DeviceID  string
	SourceIP  string
	UserAgent string
	// Method is REGISTER or INVITE (SIP), or RRQ for an H.323 registration.
	Method string
}

// AuthResult is the account behind a username.
type AuthResult struct {
	// Allowed is false for unknown or disabled accounts.
	Allowed bool
	// AcceptAnyResponse skips the digest check: any credentials are accepted. Only the
	// accept_all authenticator sets it.
	AcceptAnyResponse bool
	// Extension is the user part of the AOR the endpoint registers as. Empty means the username.
	Extension   string
	DisplayName string
	// The digest is checked locally against one of these: HA1 = H(username:realm:password)
	// per algorithm, or the plain password. H.323 password tokens (H.235) can only be checked
	// against the plain password.
	HA1MD5    string
	HA1SHA256 string
	Password  string
}

// Authenticator looks up accounts.
type Authenticator interface {
	Lookup(ctx context.Context, req AuthRequest) (AuthResult, error)
}

// NewAuthenticator returns the authenticator selected by the config.
func NewAuthenticator(conf config.RegistrarAuthConfig) (Authenticator, error) {
	switch conf.Mode {
	case "", config.RegistrarAuthAcceptAll:
		return acceptAll{}, nil
	case config.RegistrarAuthHTTP:
		return &httpAuth{url: conf.URL, timeout: conf.Timeout}, nil
	}
	return nil, errors.New("registrar: unknown auth mode " + conf.Mode)
}

// acceptAll challenges every endpoint (so its client code path is exercised) and accepts any
// credentials. Endpoints register the address they ask for, and call as the address they call
// from. It is a placeholder until an account service is available: anyone can register any
// extension.
type acceptAll struct{}

func (acceptAll) Lookup(context.Context, AuthRequest) (AuthResult, error) {
	return AuthResult{Allowed: true, AcceptAnyResponse: true}, nil
}

// ErrAuthNotImplemented is returned by the HTTP authenticator until it is implemented.
var ErrAuthNotImplemented = errors.New("registrar: http auth is not implemented yet")

// httpAuth will look accounts up from an external service. Planned contract:
//
//	POST <url>
//	{"username": "1001", "realm": "crc.daakia.ai", "device_id": "...", "source_ip": "...",
//	 "user_agent": "...", "method": "REGISTER"}
//
//	200 {"allowed": true, "extension": "1001", "display_name": "Room A",
//	     "ha1_md5": "...", "ha1_sha256": "..."}   (or "password": "...")
//	404 or {"allowed": false}: unknown or disabled account
//
// HA1 values let the service keep passwords out of the SIP nodes. H.323 accounts (method
// "RRQ") need "password": H.235 tokens are keyed with the password itself.
type httpAuth struct {
	url     string
	timeout time.Duration
}

func (a *httpAuth) Lookup(context.Context, AuthRequest) (AuthResult, error) {
	return AuthResult{}, ErrAuthNotImplemented
}
