// Copyright 2026 LiveKit, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package config

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func TestHoldAudioAfter(t *testing.T) {
	for conf, want := range map[string]time.Duration{
		"hold_audio: {file: hold.ogg}":            DefaultHoldAudioAfter,
		"hold_audio: {file: hold.ogg, after: 2s}": 2 * time.Second,
	} {
		c := &Config{}
		require.NoError(t, yaml.Unmarshal([]byte(conf), c))
		require.NoError(t, c.Init())
		require.Equal(t, want, c.HoldAudio.After)
	}
}
