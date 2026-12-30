// Copyright 2023 LiveKit, Inc.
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
	"fmt"
	"os"

	msdk "github.com/livekit/media-sdk"
	"github.com/livekit/media-sdk/res"
)

type mediaRes struct {
	enterPin []msdk.PCM16Sample
	roomJoin []msdk.PCM16Sample
	wrongPin []msdk.PCM16Sample
	// hold is nil if hold audio is not configured
	hold []msdk.PCM16Sample
}

// TODO(alexfish): Move this into manager.go
func (cm *callManager) initMediaRes() {
	cm.res.enterPin = res.ReadOggAudioFile(res.EnterPinOgg, res.SampleRate, channels)
	cm.res.roomJoin = res.ReadOggAudioFile(res.RoomJoinOgg, res.SampleRate, channels)
	cm.res.wrongPin = res.ReadOggAudioFile(res.WrongPinOgg, res.SampleRate, channels)
}

// initHoldAudio loads the configured hold audio, if any.
func (cm *callManager) initHoldAudio() error {
	path := cm.conf.HoldAudio.File
	if path == "" {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("cannot read hold audio: %w", err)
	}
	frames, err := readHoldAudio(data)
	if err != nil {
		return fmt.Errorf("cannot use hold audio %q: %w", path, err)
	}
	cm.res.hold = frames
	return nil
}

func readHoldAudio(data []byte) (frames []msdk.PCM16Sample, err error) {
	// ReadOggAudioFile is meant for embedded files, and panics on a file it does not support.
	defer func() {
		if r := recover(); r != nil {
			frames, err = nil, fmt.Errorf("must be Ogg Vorbis, %d Hz mono: %v", res.SampleRate, r)
		}
	}()
	frames = res.ReadOggAudioFile(data, res.SampleRate, channels)
	if len(frames) == 0 {
		return nil, fmt.Errorf("no audio in the file")
	}
	// Fill up the last frame, so that every loop has the same timing.
	last := len(frames) - 1
	full := make(msdk.PCM16Sample, res.SampleRate/msdk.DefFramesPerSec)
	copy(full, frames[last])
	frames[last] = full
	return frames, nil
}
