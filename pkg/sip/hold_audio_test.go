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
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	msdk "github.com/livekit/media-sdk"
	"github.com/livekit/media-sdk/res"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/sip/pkg/config"
	"github.com/livekit/sipgo/sip"
)

const testHoldAfter = 300 * time.Millisecond

// newHoldAudioTest returns a service that plays three frames of hold audio, and
// rooms where no one publishes until the test says so.
func newHoldAudioTest(t *testing.T, ringingTimeout time.Duration) (*serviceTest, *recordingStateHandler) {
	states := &recordingStateHandler{}
	st := NewServiceTest(t, &serviceTestConfig{
		GetRoom:         newTestRoomConfig(&testRoomConfig{ringForever: true}),
		GetStateHandler: states.GetStateHandler(),
	})
	st.Manager.conf.HoldAudio.After = testHoldAfter
	for _, v := range []int16{1000, 2000, 3000} {
		frame := make(msdk.PCM16Sample, res.SampleRate/msdk.DefFramesPerSec)
		for i := range frame {
			frame[i] = v
		}
		st.Manager.res.hold = append(st.Manager.res.hold, frame)
	}
	st.Handler.(*TestHandler).DispatchCallFunc = func(ctx context.Context, info *CallInfo) CallDispatch {
		return CallDispatch{
			Result:         DispatchAccept,
			Room:           RoomConfig{RoomName: testRoomName},
			RingingTimeout: ringingTimeout,
		}
	}
	return st, states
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

func (r *frameRecorder) count(v int16) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, f := range r.frames {
		if f == v {
			n++
		}
	}
	return n
}

func (r *frameRecorder) last(n int) []int16 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]int16(nil), r.frames[max(0, len(r.frames)-n):]...)
}

func TestInboundHoldAudio(t *testing.T) {
	t.Run("repeats until a track is subscribed", func(t *testing.T) {
		st, states := newHoldAudioTest(t, time.Minute)
		start := time.Now()
		_, ic := st.CreateInboundCall(t)
		require.GreaterOrEqual(t, time.Since(start), testHoldAfter, "the call should ring first")
		require.Eventually(t, ic.started.IsBroken, 5*time.Second, 10*time.Millisecond)
		require.Eventually(t, func() bool {
			last := states.Last()
			return last != nil && last.CallStatus == livekit.SIPCallStatus_SCS_ACTIVE
		}, 5*time.Second, 10*time.Millisecond, "a call on hold is answered")

		room := ic.lkRoom.(*testRoom)
		rec := &frameRecorder{}
		room.WriteOutboundAudioTo(rec)
		require.Eventually(t, func() bool {
			return rec.count(1000) >= 5 && rec.count(2000) >= 5 && rec.count(3000) >= 5
		}, 5*time.Second, 10*time.Millisecond, "hold audio should repeat")

		room.simulateSubscribed()
		require.Eventually(t, func() bool {
			last := rec.last(10)
			for _, f := range last {
				if f != 0 {
					return false
				}
			}
			return len(last) == 10
		}, 5*time.Second, 10*time.Millisecond, "hold audio should stop")
		require.False(t, ic.done.Load(), "the call should go on")
	})

	t.Run("ends the call when no one picks up", func(t *testing.T) {
		const ringingTimeout = time.Second
		st, states := newHoldAudioTest(t, ringingTimeout)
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
		require.Eventually(t, func() bool {
			last := states.Last()
			return last != nil && last.EndedAtNs != 0
		}, 5*time.Second, 10*time.Millisecond)
		// the same outcome as a call that times out while it rings
		require.Equal(t, livekit.SIPCallStatus_SCS_ERROR, states.Last().CallStatus)
		require.Contains(t, states.Last().Error, "room subscription timed out")
	})

	t.Run("ends when the caller hangs up", func(t *testing.T) {
		st, states := newHoldAudioTest(t, time.Minute)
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
		st, _ := newHoldAudioTest(t, ringingTimeout)
		start := time.Now()
		call, ic := st.CreateInboundCall(t)
		require.Eventually(t, ic.started.IsBroken, 5*time.Second, 10*time.Millisecond)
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
		expectBye(t, byes, 200, "OK")
	})

	t.Run("does not play when a track is subscribed while ringing", func(t *testing.T) {
		st, _ := newHoldAudioTest(t, time.Minute)
		st.Manager.getRoom = newTestRoomConfig(nil) // subscribes on join
		st.Manager.conf.HoldAudio.After = time.Minute - time.Second
		_, ic := st.CreateInboundCall(t)
		rec := &frameRecorder{}
		ic.lkRoom.(*testRoom).WriteOutboundAudioTo(rec)
		require.Eventually(t, ic.started.IsBroken, 5*time.Second, 10*time.Millisecond)
		require.Eventually(t, func() bool { return len(rec.last(20)) == 20 }, 5*time.Second, 10*time.Millisecond)
		require.Zero(t, rec.count(1000)+rec.count(2000)+rec.count(3000))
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
	_, err = load(filepath.Join(t.TempDir(), "missing.ogg"))
	require.ErrorIs(t, err, os.ErrNotExist)
}
