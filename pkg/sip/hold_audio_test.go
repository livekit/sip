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
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media"
	"github.com/stretchr/testify/require"

	msdk "github.com/livekit/media-sdk"
	"github.com/livekit/media-sdk/mixer"
	"github.com/livekit/media-sdk/res"
	"github.com/livekit/media-sdk/rtp"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
	lksdk "github.com/livekit/server-sdk-go/v2"
	"github.com/livekit/sip/pkg/config"
	"github.com/livekit/sip/pkg/stats"
	"github.com/livekit/sipgo/sip"
)

const (
	testHoldAfter = 300 * time.Millisecond
	testVoice     = 10000
)

func constFrame(v int16) msdk.PCM16Sample {
	frame := make(msdk.PCM16Sample, RoomSampleRate/msdk.DefFramesPerSec)
	for i := range frame {
		frame[i] = v
	}
	return frame
}

func testHoldFrames() []msdk.PCM16Sample {
	return []msdk.PCM16Sample{constFrame(1000), constFrame(2000), constFrame(3000)}
}

// frameRecorder records the first sample of every frame sent to the caller.
type frameRecorder struct {
	mu     sync.Mutex
	frames []int16
}

func (r *frameRecorder) String() string  { return "frameRecorder" }
func (r *frameRecorder) SampleRate() int { return RoomSampleRate }
func (r *frameRecorder) Close() error    { return nil }
func (r *frameRecorder) WriteSample(s msdk.PCM16Sample) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.frames = append(r.frames, s[0])
	return nil
}

func (r *frameRecorder) all() []int16 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.frames)
}

func isHoldFrame(v int16) bool { return v == 1000 || v == 2000 || v == 3000 }

// requirePlays waits for new frames of hold audio, or checks that there are none.
func (r *frameRecorder) requirePlays(t *testing.T, want bool) {
	t.Helper()
	if want {
		from := len(r.all())
		require.Eventually(t, func() bool {
			frames := r.all()[from:]
			return slices.Contains(frames, 1000) && slices.Contains(frames, 2000) && slices.Contains(frames, 3000)
		}, holdAudioGrace+2*time.Second, 5*time.Millisecond, "hold audio should play")
		return
	}
	time.Sleep(3 * rtp.DefFrameDur) // what is on its way now
	from := len(r.all())
	time.Sleep(200 * time.Millisecond)
	require.False(t, slices.ContainsFunc(r.all()[from:], isHoldFrame), "hold audio should not play")
}

// holdTest is hold audio that plays to a recorder, in a room without a connection.
type holdTest struct {
	*holdAudio
	mix *mixer.Mixer
	rec *frameRecorder
	end chan bool // result of Run
	// down is set while the connection to the room is down
	down atomic.Bool
}

func newHoldTest(t *testing.T) *holdTest {
	ht := &holdTest{rec: &frameRecorder{}, end: make(chan bool, 1)}
	var err error
	ht.mix, err = mixer.NewMixer(ht.rec, rtp.DefFrameDur, 1)
	require.NoError(t, err)
	t.Cleanup(ht.mix.Stop)
	ht.holdAudio = newHoldAudio(logger.GetLogger, testHoldFrames(), ht.mix.NewInput, ht.down.Load)
	return ht
}

func (ht *holdTest) run(t *testing.T) {
	ht.Start(0)
	synctest.Wait()
	go func() { ht.end <- ht.Run(t.Context()) }()
}

func (ht *holdTest) requireEnd(t *testing.T) {
	t.Helper()
	select {
	case got := <-ht.end:
		require.True(t, got)
	case <-time.After(holdAudioAgentTimeout + 2*holdAudioGrace):
		require.Fail(t, "the call should end")
	}
}

func (ht *holdTest) requireNoEnd(t *testing.T) {
	t.Helper()
	select {
	case got := <-ht.end:
		require.Fail(t, "the call should not end", "got: %v", got)
	case <-time.After(holdAudioAgentTimeout + 2*holdAudioGrace):
	}
}

// inBubble runs a test with a fake clock.
func inBubble(t *testing.T, name string, test func(t *testing.T)) {
	t.Run(name, func(t *testing.T) { synctest.Test(t, test) })
}

func TestHoldAudio(t *testing.T) {
	const agent, human, phone = livekit.ParticipantInfo_AGENT, livekit.ParticipantInfo_STANDARD, livekit.ParticipantInfo_SIP

	inBubble(t, "without a status there is none", func(t *testing.T) {
		ht := newHoldTest(t)
		ht.run(t)
		ht.rec.requirePlays(t, false)
		ht.requireNoEnd(t)
	})

	inBubble(t, "plays while a job waits and until the agent speaks", func(t *testing.T) {
		ht := newHoldTest(t)
		ht.run(t)
		ht.SetStatus(agentJobWaiting)
		ht.rec.requirePlays(t, true)
		ht.SetStatus(agentJobAssigned)
		ht.rec.requirePlays(t, true)
		ht.RoomTrack("a", agent, RoomTrackStarted)
		ht.rec.requirePlays(t, true)
		ht.RoomTrack("a", agent, RoomTrackVoice)
		ht.rec.requirePlays(t, false)
		ht.RoomTrack("a", agent, RoomTrackEnded)
		time.Sleep(ht.grace)
		ht.rec.requirePlays(t, false)
	})

	inBubble(t, "an agent that says nothing picks up after a while", func(t *testing.T) {
		ht := newHoldTest(t)
		ht.EndAt(time.Now().Add(time.Second))
		ht.run(t)
		ht.SetStatus(agentJobWaiting)
		ht.rec.requirePlays(t, true)
		ht.RoomTrack("a", agent, RoomTrackStarted)
		time.Sleep(ht.grace - time.Second)
		ht.rec.requirePlays(t, true)
		time.Sleep(time.Second)
		ht.rec.requirePlays(t, false)
		ht.mu.Lock()
		input := ht.input
		ht.mu.Unlock()
		require.Nil(t, input, "nothing may be left in the mixer")
		ht.SetStatus(agentJobAssigned)
		ht.RoomTrack("a", agent, RoomTrackEnded)
		ht.requireNoEnd(t)
	})

	inBubble(t, "plays when the call waits for another agent later", func(t *testing.T) {
		ht := newHoldTest(t)
		ht.EndAt(time.Now().Add(time.Second))
		ht.SetStatus(agentJobAssigned)
		ht.RoomTrack("a", agent, RoomTrackStarted)
		ht.RoomTrack("a", agent, RoomTrackVoice)
		ht.run(t)
		ht.SetStatus(agentJobWaiting)
		ht.rec.requirePlays(t, false)
		ht.RoomTrack("a", agent, RoomTrackEnded)
		ht.rec.requirePlays(t, true)
		ht.requireNoEnd(t)
	})

	inBubble(t, "plays for the next agent when the first one is still there as that gets the job", func(t *testing.T) {
		for _, speaks := range []bool{false, true} { // while the other one joins
			ht := newHoldTest(t)
			ht.run(t)
			ht.RoomTrack("a", agent, RoomTrackStarted)
			ht.RoomTrack("a", agent, RoomTrackVoice)
			time.Sleep(20 * time.Second)
			ht.SetStatus(agentJobWaiting)
			time.Sleep(3 * time.Second)
			ht.SetStatus(agentJobAssigned)
			time.Sleep(time.Second)
			if speaks {
				ht.RoomTrack("a", agent, RoomTrackVoice)
			}
			ht.rec.requirePlays(t, false)
			ht.RoomTrack("a", agent, RoomTrackEnded)
			ht.rec.requirePlays(t, true)

			ht.RoomTrack("b", agent, RoomTrackStarted)
			ht.RoomTrack("b", agent, RoomTrackVoice)
			ht.RoomTrack("b", agent, RoomTrackEnded)
			time.Sleep(ht.grace)
			ht.rec.requirePlays(t, false) // no other agent is expected
		}
	})

	inBubble(t, "does not wait for an agent that joined before its status arrived", func(t *testing.T) {
		ht := newHoldTest(t)
		ht.run(t)
		ht.SetStatus(agentJobWaiting)
		ht.rec.requirePlays(t, true)
		ht.RoomTrack("a", agent, RoomTrackStarted)
		ht.RoomTrack("a", agent, RoomTrackVoice)
		ht.SetStatus(agentJobAssigned)
		ht.RoomTrack("a", agent, RoomTrackVoice)
		ht.RoomTrack("a", agent, RoomTrackEnded)
		time.Sleep(ht.grace)
		ht.rec.requirePlays(t, false)
	})

	inBubble(t, "still waits for the agent after a person spoke", func(t *testing.T) {
		ht := newHoldTest(t)
		ht.run(t)
		ht.SetStatus(agentJobWaiting)
		ht.SetStatus(agentJobAssigned)
		time.Sleep(time.Second)
		ht.RoomTrack("h", human, RoomTrackStarted)
		ht.RoomTrack("h", human, RoomTrackVoice)
		ht.RoomTrack("h", human, RoomTrackEnded)
		ht.rec.requirePlays(t, true)
	})

	inBubble(t, "does not wait for the agent of an earlier call in the room", func(t *testing.T) {
		ht := newHoldTest(t)
		ht.run(t)
		ht.SetStatus(agentJobAssigned) // set when the call joined
		ht.rec.requirePlays(t, false)
		ht.SetStatus(agentJobWaiting)
		ht.rec.requirePlays(t, true)
	})

	inBubble(t, "plays on when someone joins and leaves without a word", func(t *testing.T) {
		ht := newHoldTest(t)
		ht.run(t)
		ht.SetStatus(agentJobWaiting)
		ht.rec.requirePlays(t, true)
		ht.RoomTrack("h", human, RoomTrackStarted)
		ht.RoomTrack("h", human, RoomTrackEnded)
		time.Sleep(time.Second) // what is in the mixer now
		from := len(ht.rec.all())
		time.Sleep(200 * time.Millisecond)
		require.True(t, slices.ContainsFunc(ht.rec.all()[from:], isHoldFrame), "hold audio should not pause")
	})

	inBubble(t, "stops when the job is gone while the agent joins", func(t *testing.T) {
		for _, status := range []string{"", agentJobFailed} {
			ht := newHoldTest(t)
			ht.run(t)
			ht.SetStatus(agentJobWaiting)
			ht.SetStatus(agentJobAssigned)
			ht.rec.requirePlays(t, true)
			ht.SetStatus(status)
			ht.rec.requirePlays(t, false)
		}
	})

	inBubble(t, "does not start when an agent is there", func(t *testing.T) {
		ht := newHoldTest(t)
		ht.grace = time.Minute
		ht.run(t)
		ht.RoomTrack("a", agent, RoomTrackStarted)
		ht.SetStatus(agentJobWaiting)
		ht.SetStatus(agentJobAssigned)
		ht.rec.requirePlays(t, false)
		ht.SetStatus(agentJobWaiting)
		ht.rec.requirePlays(t, false)
	})

	inBubble(t, "does not play before it is due", func(t *testing.T) {
		ht := newHoldTest(t)
		go ht.Run(t.Context())
		ht.SetStatus(agentJobWaiting)
		ht.rec.requirePlays(t, false)
		ht.Start(0)
		ht.rec.requirePlays(t, true)
	})

	inBubble(t, "does not start again while someone who spoke is there", func(t *testing.T) {
		ht := newHoldTest(t)
		ht.run(t)
		ht.SetStatus(agentJobWaiting)
		ht.RoomTrack("h", human, RoomTrackStarted)
		ht.RoomTrack("h", human, RoomTrackVoice)
		// for example with another microphone
		ht.RoomTrack("h", human, RoomTrackEnded)
		ht.RoomTrack("h2", human, RoomTrackStarted)
		time.Sleep(holdAudioGrace)
		ht.rec.requirePlays(t, false)
	})

	inBubble(t, "starts at once when no one was there", func(t *testing.T) {
		ht := newHoldTest(t)
		ht.grace = time.Minute
		ht.down.Store(true)
		ht.run(t)
		ht.SetStatus(agentJobWaiting)
		ht.rec.requirePlays(t, true)
		// the room is new after a reconnect, and has no status at first
		ht.SetStatus("")
		ht.rec.requirePlays(t, false)
		ht.down.Store(false)
		ht.SetStatus(agentJobWaiting)
		ht.rec.requirePlays(t, true)
	})

	inBubble(t, "stops while someone else is heard", func(t *testing.T) {
		ht := newHoldTest(t)
		ht.run(t)
		ht.SetStatus(agentJobWaiting)
		ht.RoomTrack("h", human, RoomTrackStarted)
		ht.rec.requirePlays(t, true)
		ht.RoomTrack("h", human, RoomTrackVoice)
		ht.rec.requirePlays(t, false)
		ht.RoomTrack("h", human, RoomTrackEnded)
		ht.rec.requirePlays(t, true)
	})

	inBubble(t, "stops while there is no job", func(t *testing.T) {
		ht := newHoldTest(t)
		ht.EndAt(time.Now().Add(time.Minute))
		ht.run(t)
		ht.SetStatus(agentJobWaiting)
		ht.rec.requirePlays(t, true)
		ht.SetStatus("")
		ht.rec.requirePlays(t, false)
		ht.SetStatus(agentJobWaiting)
		ht.rec.requirePlays(t, true)
	})

	t.Run("ends the call", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			deadline time.Duration
			status   string
		}{
			{"when the job failed", time.Minute, agentJobFailed},
			{"when the job waits for too long", 0, agentJobWaiting},
			{"when the agent does not come", time.Hour, agentJobAssigned},
			{"when no one comes instead of the agent", 0, ""},
		} {
			inBubble(t, tc.name, func(t *testing.T) {
				ht := newHoldTest(t)
				ht.EndAt(time.Now().Add(tc.deadline))
				ht.run(t)
				ht.SetStatus(agentJobWaiting)
				ht.SetStatus(tc.status)
				ht.requireEnd(t)
			})
		}
	})

	inBubble(t, "does not end the call while an agent that has the job may still join", func(t *testing.T) {
		for _, joins := range []bool{false, true} {
			ht := newHoldTest(t)
			ht.EndAt(time.Now())
			ht.SetStatus(agentJobWaiting)
			ht.SetStatus(agentJobAssigned)
			start := time.Now()
			ht.run(t)
			ht.rec.requirePlays(t, true)
			if joins { // and leaves without a word, the application may send another one
				ht.RoomTrack("a", agent, RoomTrackStarted)
				ht.RoomTrack("a", agent, RoomTrackEnded)
				ht.rec.requirePlays(t, true)
			}
			ht.requireEnd(t)
			require.InDelta(t, holdAudioAgentTimeout, time.Since(start), float64(rtp.DefFrameDur))
		}
	})

	inBubble(t, "answers only when a job waits and the call has rung for long enough", func(t *testing.T) {
		ht := newHoldTest(t)
		requireReady := func(want bool) {
			t.Helper()
			require.Equal(t, want, ht.ready.IsBroken())
		}
		ht.SetStatus(agentJobWaiting)
		requireReady(false)
		ht.SetStatus("")
		ht.run(t)
		for _, status := range []string{agentJobAssigned, agentJobFailed, ""} {
			ht.SetStatus(status)
			requireReady(false)
		}
		ht.SetStatus(agentJobWaiting)
		requireReady(true)
	})

	inBubble(t, "does not end the call", func(t *testing.T) {
		ht := newHoldTest(t)
		ht.run(t)
		ht.SetStatus(agentJobFailed)
		ht.requireNoEnd(t) // it was not answered by hold audio

		ht.RoomTrack("h", human, RoomTrackStarted)
		ht.EndAt(time.Now())
		ht.requireNoEnd(t) // someone is there

		ht.RoomTrack("h", human, RoomTrackEnded)
		ht.RoomTrack("h2", human, RoomTrackStarted)
		ht.requireNoEnd(t) // someone is back after a reconnect

		failed := ht.Transfer()
		ht.RoomTrack("h2", human, RoomTrackEnded)
		ht.requireNoEnd(t) // the call is being transferred

		failed()
		ht.requireEnd(t)
	})

	inBubble(t, "does not end a call that someone took instead of the agent", func(t *testing.T) {
		ht := newHoldTest(t)
		ht.EndAt(time.Now())
		ht.RoomTrack("h", phone, RoomTrackStarted)
		ht.run(t)
		ht.SetStatus(agentJobWaiting)
		ht.RoomTrack("h", phone, RoomTrackVoice)
		ht.SetStatus("")
		ht.RoomTrack("h", phone, RoomTrackEnded)
		ht.requireNoEnd(t)
		// it goes back to an agent later
		ht.SetStatus(agentJobWaiting)
		ht.rec.requirePlays(t, true)
		ht.requireNoEnd(t)
	})

	inBubble(t, "ends a call when someone was called but did not answer", func(t *testing.T) {
		ht := newHoldTest(t)
		ht.run(t)
		ht.SetStatus(agentJobWaiting)
		ht.rec.requirePlays(t, true)
		ht.RoomTrack("h", phone, RoomTrackStarted)
		ht.RoomTrack("h", phone, RoomTrackRinging)
		ht.rec.requirePlays(t, false) // also not between two ringing tones
		ht.RoomTrack("h", phone, RoomTrackEnded)
		// someone who is only listening was not called
		ht.RoomTrack("h2", phone, RoomTrackStarted)
		ht.rec.requirePlays(t, true)
		ht.RoomTrack("h2", phone, RoomTrackEnded)
		ht.EndAt(time.Now())
		ht.requireEnd(t)
	})

	inBubble(t, "leaves time for another transfer", func(t *testing.T) {
		ht := newHoldTest(t)
		ht.EndAt(time.Now())
		failed := ht.Transfer()
		ht.run(t)
		start := time.Now()
		failed()
		ht.requireEnd(t)
		require.GreaterOrEqual(t, time.Since(start), holdAudioGrace)
	})

	inBubble(t, "waits after a track ended", func(t *testing.T) {
		ht := newHoldTest(t)
		ht.EndAt(time.Now())
		ht.RoomTrack("h", human, RoomTrackStarted)
		ht.run(t)
		ended := time.Now()
		ht.RoomTrack("h", human, RoomTrackEnded)
		ht.requireEnd(t)
		require.GreaterOrEqual(t, time.Since(ended), holdAudioGrace)
	})

	inBubble(t, "waits for the track of an agent that answered the call", func(t *testing.T) {
		ht := newHoldTest(t)
		ht.TrackExpected()
		ht.run(t)
		ht.SetStatus(agentJobWaiting)
		ht.SetStatus(agentJobAssigned)
		time.Sleep(100 * time.Millisecond)
		ht.RoomTrack("a", agent, RoomTrackStarted)
		ht.requireNoEnd(t)
		require.False(t, slices.ContainsFunc(ht.rec.all(), isHoldFrame))
	})

	inBubble(t, "stops when an agent that has the job does not join", func(t *testing.T) {
		ht := newHoldTest(t)
		ht.run(t)
		ht.SetStatus(agentJobWaiting)
		ht.SetStatus(agentJobAssigned)
		time.Sleep(holdAudioAgentTimeout - time.Second)
		ht.rec.requirePlays(t, true)
		time.Sleep(time.Second)
		ht.rec.requirePlays(t, false)
		// the next one is worth waiting for
		ht.SetStatus(agentJobWaiting)
		ht.rec.requirePlays(t, true)
	})

	inBubble(t, "does not end the call while the connection to the room is down", func(t *testing.T) {
		ht := newHoldTest(t)
		ht.EndAt(time.Now())
		ht.down.Store(true)
		ht.run(t)
		ht.SetStatus(agentJobWaiting)
		ht.rec.requirePlays(t, true)
		ht.requireNoEnd(t)
		ht.down.Store(false)
		ht.requireEnd(t)
	})

	inBubble(t, "waits while the connection to the room is down", func(t *testing.T) {
		ht := newHoldTest(t)
		ht.EndAt(time.Now())
		ht.RoomTrack("h", human, RoomTrackStarted)
		ht.RoomTrack("h", human, RoomTrackVoice)
		ht.run(t)
		ht.SetStatus(agentJobWaiting)

		ht.down.Store(true)
		ht.RoomTrack("h", human, RoomTrackEnded)
		ht.requireNoEnd(t)
		ht.down.Store(false)
		ht.RoomTrack("h2", human, RoomTrackStarted)
		ht.RoomTrack("h2", human, RoomTrackVoice)
		ht.requireNoEnd(t)
		require.False(t, slices.ContainsFunc(ht.rec.all(), isHoldFrame), "hold audio in a conversation")
	})

	inBubble(t, "makes up for frames that were missed", func(t *testing.T) {
		ht := newHoldTest(t)
		var stall, ticks atomic.Int64
		ht.recovering = func() bool {
			ticks.Add(1)
			time.Sleep(time.Duration(stall.Swap(0)))
			return false
		}
		ht.run(t)
		time.Sleep(time.Second)
		ticks.Store(0)
		for range 10 {
			stall.Store(int64(3 * rtp.DefFrameDur))
			time.Sleep(10 * rtp.DefFrameDur)
		}
		require.InDelta(t, 100, ticks.Load(), 3)

		// but not for a long time
		ticks.Store(0)
		stall.Store(int64(time.Minute))
		time.Sleep(time.Minute + 100*rtp.DefFrameDur)
		require.InDelta(t, 100, ticks.Load(), 3)
	})

	inBubble(t, "is never mixed with a voice", func(t *testing.T) {
		for _, event := range []RoomTrackEvent{RoomTrackVoice, RoomTrackRinging} {
			ht := newHoldTest(t)
			ht.due = true
			ht.SetStatus(agentJobWaiting)
			ht.tick()
			require.NotNil(t, ht.input)
			ht.RoomTrack("a", phone, event)
			require.Nil(t, ht.input, "must be removed before the frame is written")
		}

		for range 2 {
			ht := newHoldTest(t)
			ht.run(t)
			ht.SetStatus(agentJobWaiting)
			ht.rec.requirePlays(t, true)

			ht.RoomTrack("a", agent, RoomTrackStarted)
			track := &voiceNotifier{next: ht.mix.NewInput(), onVoice: func() { ht.RoomTrack("a", agent, RoomTrackVoice) }}
			for i := range 15 {
				v := int16(testVoice)
				if i < 5 {
					v = 0 // agents send silence first
				}
				require.NoError(t, track.WriteSample(constFrame(v)))
				time.Sleep(rtp.DefFrameDur)
			}
			heard := false
			for i, v := range ht.rec.all() {
				require.True(t, v == 0 || v == testVoice || isHoldFrame(v), "frame %d is mixed: %d", i, v)
				heard = heard || v == testVoice
				require.False(t, heard && isHoldFrame(v), "hold audio after the voice")
			}
			require.True(t, heard)
		}
	})

	inBubble(t, "is off without a file", func(t *testing.T) {
		h := newHoldAudio(logger.GetLogger, nil, nil, nil)
		require.Nil(t, h)
		h.Start(0)
		h.EndAt(time.Now())
		h.SetStatus(agentJobWaiting)
		h.RoomTrack("a", agent, RoomTrackStarted)
		h.Transfer()()
		require.Nil(t, h.Ready())
		require.False(t, h.Run(t.Context()))
	})
}

// newHoldCallTest returns a service with hold audio, and rooms where no one
// publishes until the test says so.
func newHoldCallTest(t *testing.T, ringingTimeout time.Duration) (*serviceTest, *recordingStateHandler, <-chan *testRoom) {
	states := &recordingStateHandler{}
	rooms := make(chan *testRoom, 1)
	st := NewServiceTest(t, &serviceTestConfig{
		GetRoom: func(log logger.Logger, st *RoomStats) RoomInterface {
			r := newTestRoomWithConfig(log, st, &testRoomConfig{ringForever: true})
			rooms <- r.(*testRoom)
			return r
		},
		GetStateHandler: states.GetStateHandler(),
	})
	st.Manager.conf.HoldAudio.After = testHoldAfter
	st.Manager.res.hold = testHoldFrames()
	st.Handler.(*TestHandler).DispatchCallFunc = func(ctx context.Context, info *CallInfo) CallDispatch {
		return CallDispatch{
			Result:         DispatchAccept,
			Room:           RoomConfig{RoomName: testRoomName},
			RingingTimeout: ringingTimeout,
		}
	}
	return st, states, rooms
}

// setStatusOnJoin sets the agent job status once the call joined the room.
func setStatusOnJoin(t *testing.T, rooms <-chan *testRoom, statuses ...string) {
	go func() {
		room := <-rooms
		for t.Context().Err() == nil {
			if set := room.connectConfig().OnAgentJobStatus; set != nil {
				for _, status := range statuses {
					set(status)
				}
				return
			}
			time.Sleep(time.Millisecond)
		}
	}()
}

func setHoldGrace(ic *inboundCall, grace time.Duration) {
	ic.hold.mu.Lock()
	defer ic.hold.mu.Unlock()
	ic.hold.grace = grace
}

func TestInboundHoldAudio(t *testing.T) {
	t.Run("answers a call that waits for an agent", func(t *testing.T) {
		st, states, rooms := newHoldCallTest(t, time.Minute)
		setStatusOnJoin(t, rooms, agentJobWaiting)
		start := time.Now()
		_, ic := st.CreateInboundCall(t)
		require.GreaterOrEqual(t, time.Since(start), testHoldAfter, "the call should ring first")
		require.Eventually(t, ic.started.IsBroken, 5*time.Second, 10*time.Millisecond)
		require.Eventually(t, func() bool {
			last := states.Last()
			return last != nil && last.CallStatus == livekit.SIPCallStatus_SCS_ACTIVE
		}, 5*time.Second, 10*time.Millisecond)

		room := ic.lkRoom.(*testRoom)
		rec := &frameRecorder{}
		room.WriteOutboundAudioTo(rec)
		rec.requirePlays(t, true)

		conf := room.connectConfig()
		conf.OnRoomTrack("a", livekit.ParticipantInfo_AGENT, RoomTrackStarted)
		conf.OnRoomTrack("a", livekit.ParticipantInfo_AGENT, RoomTrackVoice)
		rec.requirePlays(t, false)
		require.False(t, ic.done.Load(), "the call should go on")
	})

	t.Run("counts the time that the call rang during the setup", func(t *testing.T) {
		const setup = 700 * time.Millisecond
		st, _, rooms := newHoldCallTest(t, time.Minute)
		st.Manager.conf.HoldAudio.After = time.Second
		handler := st.Handler.(*TestHandler)
		dispatch := handler.DispatchCallFunc
		handler.DispatchCallFunc = func(ctx context.Context, info *CallInfo) CallDispatch {
			time.Sleep(setup)
			return dispatch(ctx, info)
		}
		setStatusOnJoin(t, rooms, agentJobWaiting)
		start := time.Now()
		st.CreateInboundCall(t)
		require.GreaterOrEqual(t, time.Since(start), time.Second)
		require.Less(t, time.Since(start), time.Second+setup)
	})

	t.Run("ends the call when no one picks up", func(t *testing.T) {
		const ringingTimeout = 2 * time.Second
		st, states, rooms := newHoldCallTest(t, ringingTimeout)
		st.Manager.conf.HoldAudio.After = time.Second
		setStatusOnJoin(t, rooms, agentJobWaiting)
		call := newTestCall(st.TestUA, false)
		byes := call.RegisterRequestChannel("BYE")
		req, localSDP, err := call.Invite(nil)
		require.NoError(t, err)
		call.SetLocalSDP(localSDP)
		start := time.Now()
		resp := st.TestUA.TransactionRequest(t, req, true)
		require.EqualValues(t, 200, resp.StatusCode)

		expectBye(t, byes, 200, "OK")
		require.GreaterOrEqual(t, time.Since(start), ringingTimeout)
		require.Less(t, time.Since(start), ringingTimeout+time.Second, "the time that it rang counts too")
		require.Eventually(t, func() bool {
			last := states.Last()
			return last != nil && last.EndedAtNs != 0
		}, 5*time.Second, 10*time.Millisecond)
		require.Equal(t, livekit.SIPCallStatus_SCS_ERROR, states.Last().CallStatus)
		require.Contains(t, states.Last().Error, "no agent picked up")
		ended := eventOf(t, states.Events(), EventCallEnded)
		require.Equal(t, stats.ServerError("no-agent"), stats.Termination{Result: stats.TerminationResult(ended.Result), Reason: ended.Reason})
	})

	t.Run("does not end a call while the connection to the room is down", func(t *testing.T) {
		const ringingTimeout = 2 * time.Second
		st, _, rooms := newHoldCallTest(t, ringingTimeout)
		setStatusOnJoin(t, rooms, agentJobWaiting)
		_, ic := st.CreateInboundCall(t)
		require.Eventually(t, ic.started.IsBroken, 5*time.Second, 10*time.Millisecond)
		setHoldGrace(ic, 100*time.Millisecond)
		ic.stats.Room.Recovering.Store(true)
		time.Sleep(ringingTimeout + 500*time.Millisecond)
		require.False(t, ic.done.Load())
		ic.stats.Room.Recovering.Store(false)
		require.Eventually(t, ic.done.Load, 2*time.Second, 10*time.Millisecond)
	})

	t.Run("a call keeps ringing without a job that waits", func(t *testing.T) {
		st, _, rooms := newHoldCallTest(t, time.Second)
		setStatusOnJoin(t, rooms, agentJobFailed)
		call := newTestCall(st.TestUA, false)
		req, _, err := call.Invite(nil)
		require.NoError(t, err)
		resp := st.TestUA.TransactionRequest(t, req, true)
		require.EqualValues(t, 486, resp.StatusCode)
	})

	t.Run("plays on a call with a PIN once it is due", func(t *testing.T) {
		st, _, rooms := newHoldCallTest(t, time.Second)
		st.Manager.res.enterPin, st.Manager.res.roomJoin = nil, nil // they take 6s
		setStatusOnJoin(t, rooms, agentJobWaiting)
		h := st.Handler.(*TestHandler)
		dispatch := h.DispatchCallFunc
		h.DispatchCallFunc = func(ctx context.Context, info *CallInfo) CallDispatch {
			if info.Pin == "" {
				return CallDispatch{Result: DispatchRequestPin}
			}
			return dispatch(ctx, info)
		}
		_, ic := st.CreateInboundCall(t)
		time.Sleep(testHoldAfter) // the time to enter the PIN does not count
		entered := time.Now()
		sendPin(ic, "12")
		playing := func() bool {
			ic.hold.mu.Lock()
			defer ic.hold.mu.Unlock()
			return ic.hold.input != nil
		}
		require.Eventually(t, ic.started.IsBroken, 5*time.Second, time.Millisecond)
		require.False(t, playing())
		require.Eventually(t, playing, 5*time.Second, 10*time.Millisecond)
		require.GreaterOrEqual(t, time.Since(entered), testHoldAfter)
		// it was not answered for hold audio, so it has no ringing timeout
		time.Sleep(1500 * time.Millisecond)
		require.False(t, ic.done.Load())
	})

	t.Run("does not end a call that was answered by the room", func(t *testing.T) {
		st, _, rooms := newHoldCallTest(t, time.Second)
		go func() { (<-rooms).simulateSubscribed() }()
		_, ic := st.CreateInboundCall(t)
		require.Eventually(t, ic.started.IsBroken, 5*time.Second, 10*time.Millisecond)
		setHoldGrace(ic, 100*time.Millisecond)
		ic.lkRoom.(*testRoom).connectConfig().OnAgentJobStatus(agentJobFailed)
		time.Sleep(1500 * time.Millisecond)
		require.False(t, ic.done.Load())
	})

	t.Run("does not play on a call that the agent answered", func(t *testing.T) {
		st, _, rooms := newHoldCallTest(t, time.Minute)
		room := make(chan *testRoom, 1)
		go func() {
			r := <-rooms
			room <- r
			setStatusOnJoin(t, room, agentJobWaiting, agentJobAssigned)
			time.Sleep(testHoldAfter + 200*time.Millisecond)
			r.simulateSubscribed()
		}()
		_, ic := st.CreateInboundCall(t)
		require.Eventually(t, ic.started.IsBroken, 5*time.Second, time.Millisecond)
		time.Sleep(300 * time.Millisecond) // the track starts later
		ic.lkRoom.(*testRoom).connectConfig().OnRoomTrack("a", livekit.ParticipantInfo_AGENT, RoomTrackStarted)
		time.Sleep(300 * time.Millisecond)
		ic.hold.mu.Lock()
		defer ic.hold.mu.Unlock()
		require.Equal(t, agentJobAssigned, ic.hold.status)
		require.True(t, ic.hold.due)
		require.Zero(t, ic.hold.pos, "hold audio was played")
	})

	t.Run("ends when the caller hangs up", func(t *testing.T) {
		st, states, rooms := newHoldCallTest(t, time.Minute)
		setStatusOnJoin(t, rooms, agentJobWaiting)
		call, ic := st.CreateInboundCall(t)
		require.Eventually(t, ic.started.IsBroken, 5*time.Second, 10*time.Millisecond)
		resp := st.TestUA.TransactionRequest(t, call.NewRequest(sip.BYE), true)
		require.EqualValues(t, 200, resp.StatusCode)
		require.Eventually(t, func() bool {
			last := states.Last()
			return last != nil && last.EndedAtNs != 0
		}, 5*time.Second, 10*time.Millisecond)
		require.Equal(t, livekit.SIPCallStatus_SCS_DISCONNECTED, states.Last().CallStatus)
	})

	t.Run("does not time out during a transfer", func(t *testing.T) {
		const ringingTimeout = 2 * time.Second
		st, _, rooms := newHoldCallTest(t, ringingTimeout)
		setStatusOnJoin(t, rooms, agentJobWaiting)
		start := time.Now()
		call, ic := st.CreateInboundCall(t)
		require.Eventually(t, ic.started.IsBroken, 5*time.Second, 10*time.Millisecond)
		setHoldGrace(ic, time.Second)
		byes := call.RegisterRequestChannel("BYE")
		refers := call.RegisterRequestChannel("REFER")

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		transferred := make(chan error, 1)
		go func() {
			_, err := ic.transferCall(ctx, "tel:+15551234567", nil, livekit.SIPDialtone_SIP_DIALTONE_DISABLED)
			transferred <- err
		}()
		select {
		case msg := <-refers:
			require.NoError(t, msg.tx.Respond(sip.NewResponseFromRequest(msg.req, 202, "Accepted", nil)))
		case <-time.After(ringingTimeout):
			t.Fatal("no REFER from server")
		}

		// the target keeps ringing past the deadline
		select {
		case <-byes:
			t.Fatal("the call ended during the transfer")
		case err := <-transferred:
			t.Fatalf("the transfer ended: %v", err)
		case <-time.After(time.Until(start.Add(ringingTimeout + time.Second))):
		}

		cancel() // the transfer fails, and there is still no one in the room
		require.Error(t, <-transferred)
		time.Sleep(700 * time.Millisecond)
		require.False(t, ic.done.Load(), "there must be time for another transfer")
		expectBye(t, byes, 200, "OK")
	})
}

func TestInitHoldAudio(t *testing.T) {
	load := func(path string) (*callManager, error) {
		cm := &callManager{conf: &config.Config{HoldAudio: config.HoldAudioConfig{File: path}}}
		return cm, cm.initHoldAudio()
	}
	write := func(data []byte) string {
		path := filepath.Join(t.TempDir(), "hold.ogg")
		require.NoError(t, os.WriteFile(path, data, 0o600))
		return path
	}

	cm, err := load("")
	require.NoError(t, err)
	require.Empty(t, cm.res.hold)

	cm, err = load(write(res.EnterPinOgg))
	require.NoError(t, err)
	require.NotEmpty(t, cm.res.hold)
	for _, frame := range cm.res.hold {
		require.Len(t, frame, res.SampleRate/msdk.DefFramesPerSec)
	}

	_, err = load(write([]byte("not audio")))
	require.ErrorContains(t, err, "must be Ogg Vorbis, 48000 Hz mono")
	for _, n := range []int{1, 100, len(res.EnterPinOgg) / 2, len(res.EnterPinOgg) - 1} {
		_, err = load(write(res.EnterPinOgg[:n]))
		require.Error(t, err, "only %d bytes", n)
	}
	_, err = load(filepath.Join(t.TempDir(), "missing.ogg"))
	require.ErrorIs(t, err, os.ErrNotExist)

	// the file is checked when the service starts
	_, err = NewCallManager("", &config.Config{HoldAudio: config.HoldAudioConfig{File: write(nil)}}, logger.GetLogger(), nil, newTestNonces(t), nil)
	require.ErrorContains(t, err, "cannot use hold audio")
}

func TestRoomAgentJobStatus(t *testing.T) {
	var got []string
	r := NewRoom(logger.GetLogger(), &RoomStats{})
	t.Cleanup(func() { _ = r.Close() })
	sdk := lksdk.NewRoom(r.newRoomCallback(&config.Config{}, RoomConfig{
		OnAgentJobStatus: func(status string) { got = append(got, status) },
	}))
	r.room.Store(sdk)
	r.ready.Break()

	info := func(version uint32, status string) *livekit.ParticipantInfo {
		p := testLocalInfo("PA_sip")
		p.Version = version
		p.Attributes = map[string]string{"other": status}
		if status != "" {
			p.Attributes[attrAgentJobStatus] = status
		}
		return p
	}
	sdk.OnRoomJoined(testRoomInfo(), info(1, ""), testRemoteInfo(), &livekit.ServerInfo{}, nil)
	require.Empty(t, got)
	for i, status := range []string{agentJobWaiting, agentJobAssigned, ""} {
		sdk.OnParticipantUpdate([]*livekit.ParticipantInfo{info(uint32(i+2), status)})
	}
	// another SIP participant has the attribute too
	other := testRemoteInfo()[0]
	for i, status := range []string{"", agentJobWaiting} {
		other.Version = uint32(i + 10)
		other.Attributes = map[string]string{attrAgentJobStatus: status}
		sdk.OnParticipantUpdate([]*livekit.ParticipantInfo{other})
	}
	require.Equal(t, []string{agentJobWaiting, agentJobAssigned, ""}, got)

	// the server also sets it if hold audio is off
	sdk = lksdk.NewRoom(r.newRoomCallback(&config.Config{}, RoomConfig{}))
	sdk.OnRoomJoined(testRoomInfo(), info(1, agentJobWaiting), testRemoteInfo(), &livekit.ServerInfo{}, nil)
	sdk.OnParticipantUpdate([]*livekit.ParticipantInfo{info(2, agentJobAssigned)})
}

// Sends a track over a real connection, to test what the room does with it.
func TestRoomTrackEvents(t *testing.T) {
	type event struct {
		id    string
		kind  livekit.ParticipantInfo_Kind
		event RoomTrackEvent
		mixed bool // the caller could hear the voice already
	}
	events := make(chan event, 1000)
	rec := &frameRecorder{}
	r := NewRoom(logger.GetLogger(), &RoomStats{})
	t.Cleanup(func() { _ = r.Close() })
	r.WriteOutboundAudioTo(rec)
	r.ready.Break()
	cb := r.newRoomCallback(&config.Config{}, RoomConfig{
		OnRoomTrack: func(id string, kind livekit.ParticipantInfo_Kind, e RoomTrackEvent) {
			mixed := slices.ContainsFunc(rec.all(), func(v int16) bool { return max(v, -v) > 1000 })
			events <- event{id, kind, e, mixed}
		},
	})
	sdk := lksdk.NewRoom(cb)
	sdk.OnRoomJoined(testRoomInfo(), testLocalInfo("PA_sip"), []*livekit.ParticipantInfo{{
		Sid:      "PA_agent",
		Identity: "agent",
		Kind:     livekit.ParticipantInfo_AGENT,
	}}, &livekit.ServerInfo{}, nil)
	agent := sdk.GetParticipantByIdentity("agent")
	require.NotNil(t, agent)
	next := func() event {
		select {
		case e := <-events:
			return e
		case <-time.After(5 * time.Second):
			require.Fail(t, "no event")
			return event{}
		}
	}

	send, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	require.NoError(t, err)
	defer send.Close()
	recv, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	require.NoError(t, err)
	defer recv.Close()
	local, err := webrtc.NewTrackLocalStaticSample(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypePCMU, ClockRate: 8000}, "voice", "s")
	require.NoError(t, err)
	_, err = send.AddTrack(local)
	require.NoError(t, err)
	tracks := make(chan *webrtc.TrackRemote, 1)
	recv.OnTrack(func(track *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		tracks <- track
		cb.OnTrackSubscribed(track, &lksdk.RemoteTrackPublication{}, agent)
	})
	offer, err := send.CreateOffer(nil)
	require.NoError(t, err)
	gathered := webrtc.GatheringCompletePromise(send)
	require.NoError(t, send.SetLocalDescription(offer))
	<-gathered
	require.NoError(t, recv.SetRemoteDescription(*send.LocalDescription()))
	answer, err := recv.CreateAnswer(nil)
	require.NoError(t, err)
	gathered = webrtc.GatheringCompletePromise(recv)
	require.NoError(t, recv.SetLocalDescription(answer))
	<-gathered
	require.NoError(t, send.SetRemoteDescription(*recv.LocalDescription()))

	var voice atomic.Bool
	go func() {
		for t.Context().Err() == nil {
			data := make([]byte, 160)
			for i := range data {
				data[i] = 0xff // silence
				if voice.Load() {
					data[i] = 0x90
				}
			}
			_ = local.WriteSample(media.Sample{Data: data, Duration: rtp.DefFrameDur})
			time.Sleep(rtp.DefFrameDur)
		}
	}()

	id := "/1" // the publication has no SID here
	require.Equal(t, event{id: id, kind: livekit.ParticipantInfo_AGENT, event: RoomTrackStarted}, next())
	select {
	case e := <-events:
		require.Fail(t, "silence is no voice", "%v", e)
	case <-time.After(200 * time.Millisecond):
	}
	voice.Store(true)
	require.Equal(t, event{id: id, kind: livekit.ParticipantInfo_AGENT, event: RoomTrackVoice}, next(), "must be reported before it is mixed")

	// the same on a track of a call that rings
	setStatus := func(version uint32, status CallStatus) {
		sdk.OnParticipantUpdate([]*livekit.ParticipantInfo{{
			Sid:        "PA_agent",
			Identity:   "agent",
			Kind:       livekit.ParticipantInfo_AGENT,
			Version:    version,
			Attributes: map[string]string{livekit.AttrSIPCallStatus: status.Attribute()},
		}})
	}
	for i, status := range []CallStatus{CallDialing, CallActive, CallRinging, CallActive} {
		want := RoomTrackVoice
		if status != CallActive {
			want = RoomTrackRinging
		}
		setStatus(uint32(i+1), status)
		require.Eventually(t, func() bool { return next().event == want }, 5*time.Second, time.Millisecond, status)
	}
	require.NoError(t, recv.Close())
	require.Eventually(t, func() bool { return next().event == RoomTrackEnded }, 5*time.Second, time.Millisecond)

	// a new subscription is another track, even if its start is reported first
	track := <-tracks
	cb.OnTrackSubscribed(track, &lksdk.RemoteTrackPublication{}, agent)
	started := next()
	require.Equal(t, RoomTrackStarted, started.event)
	require.NotEqual(t, id, started.id)
	require.Equal(t, RoomTrackEnded, next().event)

	// nobody listens if hold audio is off
	cb = r.newRoomCallback(&config.Config{}, RoomConfig{})
	cb.OnTrackSubscribed(track, &lksdk.RemoteTrackPublication{}, agent)
	time.Sleep(100 * time.Millisecond)
	require.Empty(t, events)
}

func TestVoiceNotifier(t *testing.T) {
	rec := &frameRecorder{}
	notified := 0
	n := &voiceNotifier{next: rec, onVoice: func() {
		notified++
		require.Len(t, rec.all(), notified, "must be called before the frame is written")
	}}
	require.NoError(t, n.WriteSample(constFrame(1))) // too quiet
	require.Zero(t, notified)
	require.NoError(t, n.WriteSample(constFrame(testVoice)))
	require.NoError(t, n.WriteSample(constFrame(testVoice)))
	require.Equal(t, 2, notified)
	require.Equal(t, []int16{1, testVoice, testVoice}, rec.all())
}
