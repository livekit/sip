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
	"sync"
	"time"
)

// limiter bans a key (source IP or username) after too many authentication failures in a
// window, against password guessing. State is per node.
type limiter struct {
	max    int
	window time.Duration
	ban    time.Duration
	now    func() time.Time

	mu   sync.Mutex
	keys map[string]*limitEntry
}

type limitEntry struct {
	failures    []time.Time
	bannedUntil time.Time
}

// maxLimiterKeys bounds memory under a flood of distinct sources.
const maxLimiterKeys = 100000

func newLimiter(max int, window, ban time.Duration) *limiter {
	return &limiter{max: max, window: window, ban: ban, now: time.Now, keys: make(map[string]*limitEntry)}
}

// banned reports whether key is banned now.
func (l *limiter) banned(key string) bool {
	if key == "" {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	e := l.keys[key]
	return e != nil && l.now().Before(e.bannedUntil)
}

// fail records a failure and reports whether key is now banned.
func (l *limiter) fail(key string) bool {
	if key == "" {
		return false
	}
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	e := l.keys[key]
	if e == nil {
		if len(l.keys) >= maxLimiterKeys {
			l.purgeLocked(now)
		}
		e = &limitEntry{}
		l.keys[key] = e
	}
	cut := now.Add(-l.window)
	kept := e.failures[:0]
	for _, t := range e.failures {
		if t.After(cut) {
			kept = append(kept, t)
		}
	}
	e.failures = append(kept, now)
	if len(e.failures) >= l.max {
		e.bannedUntil = now.Add(l.ban)
		e.failures = e.failures[:0]
	}
	return now.Before(e.bannedUntil)
}

// succeed forgets a key's failures (not an active ban).
func (l *limiter) succeed(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if e := l.keys[key]; e != nil && !l.now().Before(e.bannedUntil) {
		delete(l.keys, key)
	}
}

func (l *limiter) purgeLocked(now time.Time) {
	for k, e := range l.keys {
		if !now.Before(e.bannedUntil) && (len(e.failures) == 0 || e.failures[len(e.failures)-1].Before(now.Add(-l.window))) {
			delete(l.keys, k)
		}
	}
}
