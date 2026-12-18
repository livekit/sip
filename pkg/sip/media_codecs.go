// Copyright 2024 LiveKit, Inc.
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

// Register supported audio codecs
import (
	"errors"
	"slices"
	"strings"
	"time"

	_ "github.com/livekit/media-sdk/all"
	"github.com/livekit/media-sdk/amrwb"
	"github.com/livekit/media-sdk/dtmf"
	"github.com/livekit/media-sdk/g711"
	"github.com/livekit/media-sdk/g722"
	"github.com/livekit/media-sdk/sdp"

	msdk "github.com/livekit/media-sdk"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
)

var defaultCodecs = msdk.NewCodecSet()

func init() {
	defaultCodecs.SetEnabledMap(map[string]bool{
		dtmf.SDPNameOnly:     true,
		g711.ALawSDPNameOnly: true,
		g711.ULawSDPNameOnly: true,
		g722.SDPNameOnly:     true,
		opusSDPNameOnly:      true,
		amrwb.SDPNameOnly:    false, // optional
	})
}

func DefaultCodecs() *msdk.CodecSet {
	return defaultCodecs
}

// cgoCodecNames lists codecs whose media-sdk implementations are only
// registered in CGo builds; on a CGO_ENABLED=0 build they stay absent from
// the registry even when enabled in config.
//
// The check is defensive: the binary links CGo unconditionally today (the
// room side imports libopus), but per-trunk configs can enable amrwb, and a
// future non-CGo build would silently drop audio for any codec that ends up
// enabled without a backing implementation.
var cgoCodecNames = []string{opusSDPNameOnly, amrwb.SDPNameOnly}

// CheckCodecAvailability logs warnings for codecs that are enabled in the
// default set but whose backing media-sdk CodecType is not registered —
// most commonly because a CGo codec (opus, amrwb) was skipped in a
// CGO_ENABLED=0 build.
//
// We check specific known CGo-dependent codec names rather than iterating
// ListEnabled(), because ListEnabled() only returns registered codecs —
// an enabled-but-missing codec would never appear in its output.
func CheckCodecAvailability(log logger.Logger) {
	for _, name := range unregisteredEnabledCodecs(defaultCodecs, cgoCodecNames) {
		log.Warnw("codec enabled but not registered (missing CGo dependency?)",
			nil, "codec", name,
		)
	}
}

// unregisteredEnabledCodecs returns the subset of names that are enabled on
// the set but have no backing media-sdk codec.
func unregisteredEnabledCodecs(set *msdk.CodecSet, names []string) []string {
	var missing []string
	for _, name := range names {
		if set.IsEnabledByName(name) && sdp.CodecByNameWith(set, name) == nil {
			missing = append(missing, name)
		}
	}
	return missing
}

// Metric label used for advertised codecs that are not part of the internal
// codec set, since their name is dropped during SDP parsing and to keep the
// label bounded
const codecOther = "other"

// opusSDPNameOnly is the bare Opus SDP name (RFC 7587 §6.1: the clock rate is
// always 48000 Hz and stereo is expressed via channels=2). Referenced as a
// literal because the media-sdk opus package is CGo-only; the codec itself is
// registered by media-sdk's all package on CGo builds and stays missing on
// CGO_ENABLED=0 builds, where CheckCodecAvailability warns about it.
const opusSDPNameOnly = "opus"

func peerCodecNames(d sdp.MediaDesc) []string {
	names := make([]string, 0, len(d.Audio)+len(d.Data)+len(d.Unknown))
	add := func(list []sdp.CodecInfo) {
		for _, c := range list {
			name := c.Info.SDPFullName()
			if c.Info.Name == "" {
				name = "other"
			}
			if !slices.Contains(names, name) {
				names = append(names, name)
			}
		}
	}
	add(d.Audio)
	add(d.Data)
	add(d.Unknown)
	return names
}

func newMediaConfig(m *livekit.SIPMediaConfig, defaultTimeout time.Duration, featureFlags map[string]string) (*sipMediaConfig, error) {
	enc, err := sdpEncryption(m.Encryption)
	if err != nil {
		return nil, err
	}
	s, err := codecSet(m, featureFlagEnabled(featureFlags, enableAmrWbFeatureFlag))
	if err != nil {
		return nil, err
	}

	mediaTimeout := defaultTimeout
	if m.MediaTimeout != nil && m.MediaTimeout.AsDuration() > 0 {
		mediaTimeout = m.MediaTimeout.AsDuration()
	}
	return &sipMediaConfig{
		Encryption:          enc,
		Codecs:              s,
		MediaTimeout:        mediaTimeout,
		DropAudioDuringDTMF: m.DropAudioDuringDtmf,
	}, nil
}

type sipMediaConfig struct {
	Encryption          sdp.Encryption
	Codecs              *msdk.CodecSet
	MediaTimeout        time.Duration
	DropAudioDuringDTMF bool
}

func codecSet(m *livekit.SIPMediaConfig, allowAmrWb bool) (*msdk.CodecSet, error) {
	var s *msdk.CodecSet
	if m.OnlyListedCodecs {
		if len(m.Codecs) == 0 {
			return nil, errors.New("no codecs specified")
		}
		s = msdk.NewCodecSet() // empty set
	} else {
		s = defaultCodecs.NewSet() // inherit from default
	}
	for _, codec := range m.Codecs {
		name := codec.Name
		if name == "" {
			return nil, errors.New("no codec name specified")
		}
		rate := codec.Rate
		if strings.EqualFold(amrwb.SDPNameOnly, strings.Split(name, "/")[0]) && !allowAmrWb {
			continue
		}
		s.SetEnabled(name, true)
		_ = rate // TODO: we only support fixed rate codecs so far; add whitelist for codec configs later
	}
	audio := false
	for _, codec := range s.ListEnabled() {
		if codec != nil && codec.Info().Kind == msdk.Audio {
			audio = true
			break
		}
	}
	if !audio {
		return nil, errors.New("no available audio codecs")
	}
	s.SetEnabled(dtmf.SDPNameOnly, true)
	return s, nil
}
