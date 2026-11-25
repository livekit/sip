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

package sdp

import (
	"errors"
	"fmt"
	"net/netip"
	"slices"

	"github.com/pion/sdp/v3"
)

func GetAudio(s *sdp.SessionDescription) *sdp.MediaDescription {
	i := GetAudioIndex(s)
	if i < 0 {
		return nil
	}
	return s.MediaDescriptions[i]
}

// GetAudioIndex returns the index of the audio m-line to negotiate: the first
// m=audio with a non-zero port, or the first m=audio if every one is disabled.
// It returns -1 if there is no m=audio.
func GetAudioIndex(s *sdp.SessionDescription) int {
	first := -1
	for i, m := range s.MediaDescriptions {
		if m.MediaName.Media != "audio" {
			continue
		}
		if m.MediaName.Port.Value != 0 {
			return i
		}
		if first < 0 {
			first = i
		}
	}
	return first
}

// RejectMedia returns an answer m-line that declines an offered stream
// (RFC 3264 §6): same media type, transport and formats, but port 0 and no attributes.
func RejectMedia(offer *sdp.MediaDescription) *sdp.MediaDescription {
	formats := offer.MediaName.Formats
	if len(formats) == 0 {
		// RFC 3264 §6 requires at least one format, even on a rejected stream.
		formats = []string{"0"}
	}
	return &sdp.MediaDescription{
		MediaName: sdp.MediaName{
			Media:   offer.MediaName.Media,
			Port:    sdp.RangedPort{Value: 0},
			Protos:  slices.Clone(offer.MediaName.Protos),
			Formats: slices.Clone(formats),
		},
	}
}

// AnswerMediaLines builds the answer m-lines for an offer (RFC 3264 §6).
// The answer has the same number of m-lines as the offer, in the same order.
// The m-line at index active is replaced by accepted. Every other m-line is passed to other, if set,
// and rejected with port 0 if other is nil or returns nil.
func AnswerMediaLines(offer []*sdp.MediaDescription, active int, accepted *sdp.MediaDescription, other MediaAnswerer) []*sdp.MediaDescription {
	if active < 0 || active >= len(offer) {
		return []*sdp.MediaDescription{accepted}
	}
	out := make([]*sdp.MediaDescription, len(offer))
	for i, m := range offer {
		if i == active {
			out[i] = accepted
			continue
		}
		if other != nil && m.MediaName.Port.Value != 0 {
			if a := other(i, m); a != nil {
				out[i] = a
				continue
			}
		}
		out[i] = RejectMedia(m)
	}
	return out
}

// GetAudioDest returns the RTP dst address:port for an audio m=
// it first uses media-level c=, then session-level c=.
func GetAudioDest(s *sdp.SessionDescription, audio *sdp.MediaDescription) (netip.AddrPort, error) {
	if audio == nil || s == nil {
		return netip.AddrPort{}, errors.New("no audio in sdp")
	}

	// A c= line without an address parses to a non-nil ConnectionInformation
	// with a nil Address, so it has to be checked separately.
	connAddr := func(ci *sdp.ConnectionInformation) string {
		if ci == nil || ci.NetworkType != "IN" || ci.Address == nil {
			return ""
		}
		return ci.Address.Address
	}

	// pick media-level c=, then session-level c=, then the o= address
	addr := connAddr(audio.ConnectionInformation)
	if addr == "" {
		addr = connAddr(s.ConnectionInformation)
	}
	if addr == "" && s.Origin.NetworkType == "IN" {
		addr = s.Origin.UnicastAddress
	}
	if addr == "" {
		return netip.AddrPort{}, errors.New("no destination address in sdp")
	}
	ip, err := netip.ParseAddr(addr)
	if err != nil {
		return netip.AddrPort{}, fmt.Errorf("invalid destination address %q: %w", addr, err)
	}
	return netip.AddrPortFrom(ip, uint16(audio.MediaName.Port.Value)), nil
}
