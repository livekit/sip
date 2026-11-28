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
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

// Endpoint is a registered H.323 endpoint, found by the endpointIdentifier the gatekeeper gave
// it: lightweight RRQs (keepalives) and URQs carry only that. The extension it registered is
// a binding in the registrar's store; this record leads from the identifier to it.
type Endpoint struct {
	ID         string   `json:"id"`
	Extension  string   `json:"extension"`
	Aliases    []string `json:"aliases"`
	CallSignal string   `json:"call_signal"` // first call signalling address it declared
	RAS        string   `json:"ras"`         // RAS address it declared
	Source     string   `json:"source"`      // where its last RRQ came from: its RAS address as we see it
	// H46018 reports that the endpoint uses H.460.18: calls to it are announced with a
	// ServiceControlIndication to Source, and it opens the call signalling connection to us.
	H46018 bool `json:"h46018,omitempty"`
	// NATed reports that the endpoint is behind NAT (its RRQ comes from another address than
	// the RAS address it declares).
	NATed    bool   `json:"nated,omitempty"`
	Username string `json:"username,omitempty"`
	// Mechanism and Version of the H.235 token it authenticated with ("" when none).
	Mechanism    string    `json:"mechanism,omitempty"`
	Version      uint32    `json:"version,omitempty"`
	TTL          int       `json:"ttl"`
	NodeID       string    `json:"node_id"`
	RegisteredAt time.Time `json:"registered_at"`
	ExpiresAt    time.Time `json:"expires_at"`
}

// EndpointStore keeps endpoint records, shared by every node.
type EndpointStore interface {
	// Get returns the endpoint, or nil when it is unknown or expired.
	Get(ctx context.Context, id string, now time.Time) (*Endpoint, error)
	// Put stores the endpoint until its ExpiresAt.
	Put(ctx context.Context, ep *Endpoint) error
	Delete(ctx context.Context, id string) error
}

// recordMargin keeps a record a little past its binding, like the registrar's AOR keys.
const recordMargin = time.Minute

func endpointKey(id string) string { return "h323gk:ep:" + id }

type redisEndpoints struct {
	rc redis.UniversalClient
}

// NewRedisEndpointStore keeps endpoint records in Redis, at h323gk:ep:<id>.
func NewRedisEndpointStore(rc redis.UniversalClient) EndpointStore { return &redisEndpoints{rc: rc} }

func (s *redisEndpoints) Get(ctx context.Context, id string, now time.Time) (*Endpoint, error) {
	v, err := s.rc.Get(ctx, endpointKey(id)).Result()
	if errors.Is(err, redis.Nil) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var ep Endpoint
	if err := json.Unmarshal([]byte(v), &ep); err != nil {
		return nil, err
	}
	if !now.Before(ep.ExpiresAt) {
		return nil, nil
	}
	return &ep, nil
}

func (s *redisEndpoints) Put(ctx context.Context, ep *Endpoint) error {
	v, err := json.Marshal(ep)
	if err != nil {
		return err
	}
	ttl := time.Until(ep.ExpiresAt) + recordMargin
	return s.rc.Set(ctx, endpointKey(ep.ID), v, max(ttl, time.Second)).Err()
}

func (s *redisEndpoints) Delete(ctx context.Context, id string) error {
	return s.rc.Del(ctx, endpointKey(id)).Err()
}

type memEndpoints struct {
	mu  sync.Mutex
	eps map[string]Endpoint
}

// NewMemEndpointStore keeps endpoint records in memory (tests, single node).
func NewMemEndpointStore() EndpointStore { return &memEndpoints{eps: make(map[string]Endpoint)} }

func (s *memEndpoints) Get(_ context.Context, id string, now time.Time) (*Endpoint, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ep, ok := s.eps[id]
	if !ok || !now.Before(ep.ExpiresAt) {
		return nil, nil
	}
	return &ep, nil
}

func (s *memEndpoints) Put(_ context.Context, ep *Endpoint) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.eps[ep.ID] = *ep
	return nil
}

func (s *memEndpoints) Delete(_ context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.eps, id)
	return nil
}
