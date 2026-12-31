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

package config

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/livekit/mediatransportutil/pkg/rtcconfig"
	"github.com/livekit/protocol/logger/zaputil"
)

func TestUnknownConfigFields(t *testing.T) {
	const redisConf = "redis:\n  address: localhost:6379\n"

	for _, tt := range []struct {
		name   string
		config string
		want   []string
	}{
		{
			name:   "known fields",
			config: "rtp_port: 23000-23199\nlogging:\n  level: debug\npsrpc:\n  max_attempts: 3\n  compression:\n    quality: 1\ncodecs:\n  PCMU: true\n",
		},
		{
			name:   "unknown field",
			config: "rtp_port_range_start: 23000\nrtp_port_range_end: 23199\n",
			want: []string{
				"line 3: field rtp_port_range_start not found in type config.Config",
				"line 4: field rtp_port_range_end not found in type config.Config",
			},
		},
		{
			name:   "unknown nested field",
			config: "tls:\n  prot: 5061\n",
			want:   []string{"line 4: field prot not found in type config.TLSConfig"},
		},
		{
			name:   "value is not logged",
			config: "api_secert: my-secret\n",
			want:   []string{"line 3: field api_secert not found in type config.Config"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			conf, err := NewConfig(redisConf + tt.config)
			require.NoError(t, err)

			var logs *observer.ObservedLogs
			conf.LoggerTee = zaputil.NewTee(func(enab zapcore.LevelEnabler) zapcore.Core {
				var core zapcore.Core
				core, logs = observer.New(enab)
				return core
			})
			require.NoError(t, conf.Init())

			warnings := logs.FilterMessage("ignoring unknown fields in config").All()
			if len(tt.want) == 0 {
				require.Empty(t, warnings)
				return
			}
			require.Len(t, warnings, 1)
			require.Equal(t, zapcore.WarnLevel, warnings[0].Level)
			require.ElementsMatch(t, tt.want, warnings[0].ContextMap()["fields"])
		})
	}
}

func TestUnknownConfigFieldsKeepKnownValues(t *testing.T) {
	conf, err := NewConfig("unknown: 1\nredis:\n  address: localhost:6379\nrtp_port: 23000-23199\n")
	require.NoError(t, err)
	require.Equal(t, rtcconfig.PortRange{Start: 23000, End: 23199}, conf.RTPPort)
}
