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

package sip

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/frostbyte73/core"

	msdk "github.com/livekit/media-sdk"
	"github.com/livekit/media-sdk/mixer"
	"github.com/livekit/media-sdk/rtp"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
)

// attrAgentJobStatus is an attribute of the SIP participant. The room server sets
// it once a job of the room had to wait for an agent worker.
const attrAgentJobStatus = "lk.agent.job_status"

const (
	agentJobWaiting  = "waiting"  // a job waits for a worker
	agentJobAssigned = "assigned" // no job waits anymore, a worker took one of those that waited
	agentJobFailed   = "failed"   // no job waits anymore, no worker took any of those that waited
)

// holdAudioGrace is how long an agent's track must be there to count as a pickup
// if the agent says nothing. It is also how long hold audio waits after a track of
// the room or a transfer ended before it starts again or ends the call.
const holdAudioGrace = 5 * time.Second

// holdAudioAgentTimeout is how long hold audio plays for an agent that has the job
// but does not publish an audio track.
const holdAudioAgentTimeout = 30 * time.Second

// RoomTrackEvent tells what happens on an audio track of the room.
type RoomTrackEvent int

const (
	RoomTrackStarted RoomTrackEvent = iota
	// RoomTrackVoice is sent for every audible frame, before the caller can hear it.
	RoomTrackVoice
	// RoomTrackRinging is sent instead while the track is of a SIP call that no one
	// answered yet. What it plays is a ringing tone, not a voice.
	RoomTrackRinging
	RoomTrackEnded
)

// holdAudio plays audio to an inbound caller while the room waits for an agent.
//
// Its methods do nothing on a nil holdAudio, which is a call without hold audio.
type holdAudio struct {
	log      func() logger.Logger
	frames   []msdk.PCM16Sample
	newInput func() *mixer.Input
	// recovering tells if the connection to the room is down. All tracks may end
	// then, and start again once it is back.
	recovering func() bool
	grace      time.Duration // holdAudioGrace, except in tests
	// ready breaks when a ringing call must be answered to play hold audio.
	ready core.Fuse

	// mu is held while a frame is written, so that no hold audio is left in the
	// mixer when a call to RoomTrack returns.
	mu       sync.Mutex
	status   string
	waitedAt time.Time // when a job last began to wait. Zero if none did during this call
	agentBy  time.Time // until when an agent that has a job may still join
	due      bool      // the call has rung for long enough
	deadline time.Time // zero if the call must not end without a pickup
	tracks   map[string]*holdTrack
	endedAt  time.Time // when the last track ended or was still expected, or a transfer ended. Zero if never
	lostAt   time.Time // when the connection to the room was last down
	taken    bool      // someone took the call: a person was heard, or an agent picked up
	input    *mixer.Input
	pos      int
	transfer int // transfers that are in progress
}

type holdTrack struct {
	agent   bool
	calling bool // it plays a ringing tone, see RoomTrackRinging
	started time.Time
}

func newHoldAudio(log func() logger.Logger, frames []msdk.PCM16Sample, newInput func() *mixer.Input, recovering func() bool) *holdAudio {
	if len(frames) == 0 {
		return nil
	}
	return &holdAudio{
		log:        log,
		frames:     frames,
		newInput:   newInput,
		recovering: recovering,
		grace:      holdAudioGrace,
		tracks:     make(map[string]*holdTrack),
	}
}

// Ready is done when a ringing call must be answered to play hold audio.
func (h *holdAudio) Ready() <-chan struct{} {
	if h == nil {
		return nil
	}
	return h.ready.Watch()
}

// Start allows hold audio after the given time.
func (h *holdAudio) Start(after time.Duration) {
	if h == nil {
		return
	}
	time.AfterFunc(after, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.due = true
		h.checkReadyLocked()
	})
}

// TrackExpected must be called when the call is answered because the room has a
// track. The track starts a bit later, and may be of an agent.
func (h *holdAudio) TrackExpected() {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.endedAt = time.Now()
}

// EndAt ends the call at the deadline if no one is there by then, or before if no
// agent will come. An agent that has the job by then still gets its time to join.
// Once someone took the call, it does not end anymore.
func (h *holdAudio) EndAt(deadline time.Time) {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.deadline = deadline
}

// SetStatus sets the value of attrAgentJobStatus.
func (h *holdAudio) SetStatus(status string) {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.log().Infow("agent job status changed", "status", status, "prev", h.status)
	h.status = status
	h.agentBy = time.Time{}
	switch status {
	case agentJobWaiting:
		h.waitedAt = time.Now()
	case agentJobAssigned:
		// A call that joins later gets the status too, but that agent may have left long ago.
		if !h.waitedAt.IsZero() {
			h.agentBy = time.Now().Add(holdAudioAgentTimeout)
		}
	}
	h.checkReadyLocked()
}

func (h *holdAudio) checkReadyLocked() {
	if h.due && h.status == agentJobWaiting {
		h.ready.Break()
	}
}

// RoomTrack must be called for each event of a room track. The caller must pass a
// frame on only after this returns, so that it is not mixed with hold audio.
func (h *holdAudio) RoomTrack(id string, kind livekit.ParticipantInfo_Kind, event RoomTrackEvent) {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	switch event {
	case RoomTrackStarted:
		h.tracks[id] = &holdTrack{agent: kind == livekit.ParticipantInfo_AGENT, started: time.Now()}
	case RoomTrackEnded:
		delete(h.tracks, id)
		h.endedAt = time.Now()
	case RoomTrackRinging:
		h.stopLocked("someone is called")
		if t := h.tracks[id]; t != nil {
			t.calling = true
		}
	case RoomTrackVoice:
		h.stopLocked("someone speaks")
		h.takeLocked(h.tracks[id])
	}
}

// takeLocked is called when the owner of the track took the call. There is no hold
// audio while anyone is there from then on, and it does not end the call anymore.
func (h *holdAudio) takeLocked(t *holdTrack) {
	h.taken = true
	h.deadline = time.Time{}
	if t != nil && t.agent && t.started.After(h.waitedAt) {
		// This was the agent that had the job. One that was there before the job
		// waited hands the call over to it, and should not start another track then.
		h.agentBy = time.Time{}
	}
}

// Transfer must be called when a transfer starts, and the result when it ends.
// If it succeeded, the call is closed within referByeTimeout, before hold audio would end it.
func (h *holdAudio) Transfer() (ended func()) {
	if h == nil {
		return func() {}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.transfer++
	return func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.transfer--
		h.endedAt = time.Now() // if it failed, there is time for another one before the call ends
	}
}

// Run plays hold audio on an answered call when needed, until ctx ends. It returns
// true if the call must end because no one picks up.
func (h *holdAudio) Run(ctx context.Context) (endCall bool) {
	if h == nil {
		return false
	}
	// Like the mixer, make up for frames that were missed because this process got no
	// CPU time. A time.Ticker drops them, and the mixer runs out of frames in the end.
	next := time.Now()
	for !h.tick() {
		next = next.Add(rtp.DefFrameDur)
		if now := time.Now(); now.Sub(next) > mixer.DefaultInputBufferFrames*rtp.DefFrameDur {
			next = now
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(time.Until(next)):
		}
	}
	return true
}

// tick writes the next frame if hold audio must play, and tells if the call must end.
func (h *holdAudio) tick() (endCall bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := time.Now()

	hasAgent, calling := false, false
	for _, t := range h.tracks {
		calling = calling || t.calling
		if t.agent {
			hasAgent = true
			if now.Sub(t.started) >= h.grace {
				h.takeLocked(t) // it says nothing, but it had time to
			}
		}
	}

	if h.recovering() {
		h.lostAt = now
		if !h.endedAt.IsZero() {
			h.endedAt = now
		}
	}
	settled := now.Sub(h.endedAt) >= h.grace
	agentMayJoin := now.Before(h.agentBy)
	late := h.status == agentJobFailed || h.status == agentJobAssigned || !now.Before(h.deadline)
	if !h.deadline.IsZero() && late && !agentMayJoin && h.transfer == 0 &&
		len(h.tracks) == 0 && settled && now.Sub(h.lostAt) >= h.grace {
		h.stopLocked("no one picked up")
		return true
	}

	switch {
	case !h.due:
		return false
	case calling || h.taken && len(h.tracks) != 0:
		h.stopLocked("someone is there") // whoever took the call may be listening now
		return false
	case h.status != agentJobWaiting && !agentMayJoin:
		h.stopLocked("no agent is expected")
		return false
	case h.input == nil && (hasAgent || !settled):
		// an agent that is there may wait for the caller to speak
		return false
	}
	if h.input == nil {
		if h.input = h.newInput(); h.input == nil {
			return false // room closed
		}
		h.log().Infow("playing hold audio")
	}
	frame := h.frames[h.pos]
	h.pos = (h.pos + 1) % len(h.frames)
	_ = h.input.WriteSample(frame)
	return false
}

// stopLocked removes hold audio from the mixer, including what is buffered.
func (h *holdAudio) stopLocked(reason string) {
	if h.input == nil {
		return
	}
	h.log().Infow("stopping hold audio", "reason", reason)
	_ = h.input.Close()
	h.input = nil
}

// voiceNotifier passes every frame on, and calls onVoice before each audible one.
type voiceNotifier struct {
	next    msdk.PCM16Writer
	onVoice func()
}

func (n *voiceNotifier) String() string {
	return fmt.Sprintf("VoiceNotifier -> %s", n.next.String())
}

func (n *voiceNotifier) SampleRate() int {
	return n.next.SampleRate()
}

func (n *voiceNotifier) Close() error {
	return n.next.Close()
}

func (n *voiceNotifier) WriteSample(sample msdk.PCM16Sample) error {
	if rmsToDBFS(sample) > voiceThresholdDBFS {
		n.onVoice()
	}
	return n.next.WriteSample(sample)
}
