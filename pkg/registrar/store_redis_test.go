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
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRedisStore runs against a real Redis. Set REDIS_ADDR (e.g. localhost:6379) to run it.
func TestRedisStore(t *testing.T) {
	addr := os.Getenv("REDIS_ADDR")
	if addr == "" {
		t.Skip("set REDIS_ADDR to test against Redis")
	}
	ctx := context.Background()
	rc := redis.NewClient(&redis.Options{Addr: addr})
	t.Cleanup(func() { _ = rc.Close() })
	require.NoError(t, rc.Ping(ctx).Err())
	s := NewRedisStore(rc)
	aor := fmt.Sprintf("test-%d@crc.daakia.ai", time.Now().UnixNano())
	t.Cleanup(func() { rc.Del(ctx, aorKey(aor)) })
	now := time.Now()

	// Concurrent registrations of different devices: none is lost.
	var wg sync.WaitGroup
	for i := range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := s.Update(ctx, aor, now, func(cur []*Binding) ([]*Binding, error) {
				return append(cur, &Binding{AOR: aor, Contact: fmt.Sprintf("sip:dev%d@10.0.0.%d", i, i), ExpiresAt: now.Add(time.Duration(i+1) * time.Minute)}), nil
			})
			assert.NoError(t, err)
		}()
	}
	wg.Wait()
	bs, err := s.Get(ctx, aor, now)
	require.NoError(t, err)
	assert.Len(t, bs, 10)

	ttl, err := rc.PTTL(ctx, aorKey(aor)).Result()
	require.NoError(t, err)
	assert.InDelta(t, (10*time.Minute + keyTTLMargin).Seconds(), ttl.Seconds(), 5, "the key lives as long as its longest binding")

	bs, err = s.Get(ctx, aor, now.Add(5*time.Minute+time.Second))
	require.NoError(t, err)
	assert.Len(t, bs, 5, "expired bindings are filtered on read")

	_, err = s.Update(ctx, aor, now, func([]*Binding) ([]*Binding, error) { return nil, nil })
	require.NoError(t, err)
	n, err := rc.Exists(ctx, aorKey(aor)).Result()
	require.NoError(t, err)
	assert.Zero(t, n, "removing every binding removes the key")
}
