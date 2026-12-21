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

package sip

import (
	"strconv"
	"time"

	"github.com/livekit/protocol/livekit"

	"github.com/livekit/sip/pkg/config"
)

// Participant attributes with the RTP receive statistics of the SIP leg, as measured before the jitter buffer
// (config.Config.RTPStatsAttributesInterval). Counts are totals since the call started, over all RTP sources (SSRCs);
// sequence numbers and jitter are tracked per source.
const (
	AttrSIPRTPPrefix      = livekit.AttrSIPPrefix + "rtp."
	AttrSIPRTPPackets     = AttrSIPRTPPrefix + "packets"     // packets received
	AttrSIPRTPLost        = AttrSIPRTPPrefix + "lost"        // expected from the sequence numbers but never received
	AttrSIPRTPLate        = AttrSIPRTPPrefix + "late"        // arrived behind the highest sequence number of their source
	AttrSIPRTPJitterMs    = AttrSIPRTPPrefix + "jitterMs"    // RFC 3550 interarrival jitter, milliseconds
	AttrSIPRTPJitterMaxMs = AttrSIPRTPPrefix + "jitterMaxMs" // highest jitter so far, milliseconds
	AttrSIPRTPDurationMs  = AttrSIPRTPPrefix + "durationMs"  // first to latest packet, milliseconds
)

const minRTPStatsAttributesInterval = time.Second

// rtpStatsAttributesInterval is how often a call publishes its RTP statistics; 0: never.
func rtpStatsAttributesInterval(conf *config.Config) time.Duration {
	if conf == nil || conf.RTPStatsAttributesInterval <= 0 {
		return 0
	}
	return max(conf.RTPStatsAttributesInterval, minRTPStatsAttributesInterval)
}

// RTPAttributes are the sip.rtp.* participant attributes of the snapshot; nil before the first packet.
func (s *PortStatsSnapshot) RTPAttributes() map[string]string {
	if s.MuxPackets == 0 {
		return nil
	}
	ms := func(v float64) string { return strconv.FormatFloat(v, 'f', 1, 64) }
	return map[string]string{
		AttrSIPRTPPackets:     strconv.FormatUint(s.MuxPackets, 10),
		AttrSIPRTPLost:        strconv.FormatUint(s.MuxLost, 10),
		AttrSIPRTPLate:        strconv.FormatUint(s.MuxReordered, 10),
		AttrSIPRTPJitterMs:    ms(s.MuxJitterMs),
		AttrSIPRTPJitterMaxMs: ms(s.MuxJitterMaxMs),
		AttrSIPRTPDurationMs:  strconv.FormatInt(s.MuxDurMs, 10),
	}
}

// rtpStatsAttributes are the attributes to publish for the call's port statistics; nil when publishing is off or
// no packet arrived yet.
func rtpStatsAttributes(conf *config.Config, s *PortStats) map[string]string {
	if rtpStatsAttributesInterval(conf) == 0 || s == nil {
		return nil
	}
	snap := s.Load()
	return snap.RTPAttributes()
}

// rtpStatsTicker ticks at the publishing interval; a nil channel (never ready) when publishing is off. stop is
// always safe to call.
func rtpStatsTicker(conf *config.Config) (c <-chan time.Time, stop func()) {
	iv := rtpStatsAttributesInterval(conf)
	if iv == 0 {
		return nil, func() {}
	}
	t := time.NewTicker(iv)
	return t.C, t.Stop
}
