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
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRedisEndpointStore runs against a real Redis. Set REDIS_ADDR (e.g. localhost:6379) to run it.
func TestRedisEndpointStore(t *testing.T) {
	addr := os.Getenv("REDIS_ADDR")
	if addr == "" {
		t.Skip("set REDIS_ADDR to test against Redis")
	}
	ctx := context.Background()
	rc := redis.NewClient(&redis.Options{Addr: addr})
	t.Cleanup(func() { _ = rc.Close() })
	require.NoError(t, rc.Ping(ctx).Err())
	s := NewRedisEndpointStore(rc)
	id := fmt.Sprintf("test-%d", time.Now().UnixNano())
	t.Cleanup(func() { rc.Del(ctx, endpointKey(id)) })
	now := time.Now()

	ep := &Endpoint{ID: id, Extension: "1001", Aliases: []string{"1001"}, TTL: 120, ExpiresAt: now.Add(2 * time.Minute)}
	require.NoError(t, s.Put(ctx, ep))
	got, err := s.Get(ctx, id, now)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "1001", got.Extension)

	ttl, err := rc.PTTL(ctx, endpointKey(id)).Result()
	require.NoError(t, err)
	assert.InDelta(t, (2*time.Minute + recordMargin).Seconds(), ttl.Seconds(), 5)

	got, err = s.Get(ctx, id, now.Add(3*time.Minute))
	require.NoError(t, err)
	assert.Nil(t, got, "expired records are not returned")

	require.NoError(t, s.Delete(ctx, id))
	got, err = s.Get(ctx, id, now)
	require.NoError(t, err)
	assert.Nil(t, got)
}
