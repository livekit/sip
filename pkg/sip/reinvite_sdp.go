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
	"bytes"

	psdp "github.com/pion/sdp/v3"

	"github.com/livekit/media-sdk/sdp"
)

// reinviteAnswer builds our SDP answer to a re-INVITE offer (RFC 3264 §8).
//
// prev is the SDP we sent last; next is the answer generated for the new offer.
// The result has next's m-lines, so it matches the new offer line for line: a video stream added
// mid-call is answered, and streams we do not support are rejected with port 0. The audio m-line
// is taken from prev, because the audio pipeline keeps the codec negotiated at call setup.
// The o= line keeps prev's session ID; its version goes up only if the SDP changed, so a session
// refresh gets back exactly what we sent before.
//
// If either SDP cannot be used, prev is returned unchanged.
func reinviteAnswer(prev, next []byte) []byte {
	if len(prev) == 0 || len(next) == 0 {
		return prev
	}
	var prevSDP, nextSDP psdp.SessionDescription
	if prevSDP.Unmarshal(prev) != nil || nextSDP.Unmarshal(next) != nil {
		return prev
	}
	prevAudio := sdp.GetAudioIndex(&prevSDP)
	nextAudio := sdp.GetAudioIndex(&nextSDP)
	if prevAudio < 0 || nextAudio < 0 {
		return prev
	}

	out := prevSDP
	out.MediaDescriptions = make([]*psdp.MediaDescription, len(nextSDP.MediaDescriptions))
	for i, m := range nextSDP.MediaDescriptions {
		if i == nextAudio {
			out.MediaDescriptions[i] = prevSDP.MediaDescriptions[prevAudio]
		} else {
			out.MediaDescriptions[i] = m
		}
	}
	data, err := out.Marshal()
	if err != nil {
		return prev
	}
	if bytes.Equal(data, prev) {
		return prev
	}
	out.Origin.SessionVersion++
	if data, err = out.Marshal(); err != nil {
		return prev
	}
	return data
}
