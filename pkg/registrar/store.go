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
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

// Store keeps the bindings of every AOR.
type Store interface {
	// Get returns the bindings of an AOR that have not expired at now.
	Get(ctx context.Context, aor string, now time.Time) ([]*Binding, error)
	// Update atomically replaces an AOR's bindings with what fn returns, given the current
	// unexpired ones. Returning no bindings removes the AOR.
	Update(ctx context.Context, aor string, now time.Time, fn func(cur []*Binding) ([]*Binding, error)) ([]*Binding, error)
}

// keyTTLMargin keeps an AOR key a little longer than its longest binding, so a refresh that
// arrives right at expiry still finds it.
const keyTTLMargin = time.Minute

// maxUpdateAttempts bounds retries of an AOR update that keeps losing to concurrent updates.
const maxUpdateAttempts = 30

// ErrConflict is returned when concurrent updates of one AOR keep colliding.
var ErrConflict = errors.New("registrar: concurrent update conflict")

// redisStore keeps each AOR in a hash, sipreg:aor:<aor>, of binding key -> JSON binding.
// Expiry is checked on read (bindings carry expires_at); the hash's TTL follows its
// longest-lived binding, so abandoned AORs disappear without a sweeper. Per-field TTL
// (HEXPIRE) is not used: it needs Redis 7.4.
type redisStore struct {
	rc redis.UniversalClient
}

// NewRedisStore returns a Store backed by Redis.
func NewRedisStore(rc redis.UniversalClient) Store {
	return &redisStore{rc: rc}
}

func aorKey(aor string) string { return "sipreg:aor:" + aor }

func decodeBindings(m map[string]string, now time.Time) []*Binding {
	out := make([]*Binding, 0, len(m))
	for _, v := range m {
		var b Binding
		if json.Unmarshal([]byte(v), &b) != nil || b.Expired(now) {
			continue
		}
		out = append(out, &b)
	}
	sortBindings(out)
	return out
}

// sortBindings orders bindings by registration time, oldest first, so results are stable.
func sortBindings(bs []*Binding) {
	slices.SortFunc(bs, func(a, b *Binding) int {
		if c := a.RegisteredAt.Compare(b.RegisteredAt); c != 0 {
			return c
		}
		return compareStrings(a.Key(), b.Key())
	})
}

func compareStrings(a, b string) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

func (s *redisStore) Get(ctx context.Context, aor string, now time.Time) ([]*Binding, error) {
	m, err := s.rc.HGetAll(ctx, aorKey(aor)).Result()
	if err != nil {
		return nil, err
	}
	return decodeBindings(m, now), nil
}

func (s *redisStore) Update(ctx context.Context, aor string, now time.Time, fn func(cur []*Binding) ([]*Binding, error)) ([]*Binding, error) {
	key := aorKey(aor)
	var result []*Binding
	txf := func(tx *redis.Tx) error {
		m, err := tx.HGetAll(ctx, key).Result()
		if err != nil {
			return err
		}
		next, err := fn(decodeBindings(m, now))
		if err != nil {
			return err
		}
		fields := make(map[string]any, len(next))
		var longest time.Time
		for _, b := range next {
			v, err := json.Marshal(b)
			if err != nil {
				return err
			}
			fields[b.Key()] = string(v)
			if b.ExpiresAt.After(longest) {
				longest = b.ExpiresAt
			}
		}
		_, err = tx.TxPipelined(ctx, func(p redis.Pipeliner) error {
			p.Del(ctx, key)
			if len(fields) > 0 {
				p.HSet(ctx, key, fields)
				p.PExpireAt(ctx, key, longest.Add(keyTTLMargin))
			}
			return nil
		})
		if err == nil {
			result = next
		}
		return err
	}
	for attempt := range maxUpdateAttempts {
		err := s.rc.Watch(ctx, txf, key)
		if errors.Is(err, redis.TxFailedErr) {
			// Another update of this AOR won the race: retry on fresh state, after a short
			// random pause so the contenders spread out.
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Duration(rand.Int64N(int64(attempt+1) * int64(time.Millisecond)))):
			}
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("registrar: update %s: %w", aor, err)
		}
		sortBindings(result)
		return result, nil
	}
	return nil, ErrConflict
}

// memStore is an in-memory Store for tests and single-process use.
type memStore struct {
	mu   sync.Mutex
	aors map[string][]*Binding
}

// NewMemStore returns an in-memory Store.
func NewMemStore() Store {
	return &memStore{aors: make(map[string][]*Binding)}
}

func cloneBindings(bs []*Binding, now time.Time) []*Binding {
	out := make([]*Binding, 0, len(bs))
	for _, b := range bs {
		if b.Expired(now) {
			continue
		}
		c := *b
		out = append(out, &c)
	}
	sortBindings(out)
	return out
}

func (s *memStore) Get(_ context.Context, aor string, now time.Time) ([]*Binding, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return cloneBindings(s.aors[aor], now), nil
}

func (s *memStore) Update(_ context.Context, aor string, now time.Time, fn func(cur []*Binding) ([]*Binding, error)) ([]*Binding, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	next, err := fn(cloneBindings(s.aors[aor], now))
	if err != nil {
		return nil, err
	}
	if len(next) == 0 {
		delete(s.aors, aor)
		return nil, nil
	}
	s.aors[aor] = cloneBindings(next, now)
	return cloneBindings(next, now), nil
}
