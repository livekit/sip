// Copyright 2026 LiveKit, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package sip

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	msdk "github.com/livekit/media-sdk"
	"github.com/livekit/media-sdk/rtp"
	"github.com/livekit/media-sdk/sdp"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
	"github.com/livekit/psrpc"
	lksdk "github.com/livekit/server-sdk-go/v2"
)

type captureWriter struct {
	mu      sync.Mutex
	samples []msdk.PCM16Sample
}

func (w *captureWriter) String() string  { return "captureWriter" }
func (w *captureWriter) SampleRate() int { return RoomSampleRate }
func (w *captureWriter) Close() error    { return nil }

func (w *captureWriter) WriteSample(s msdk.PCM16Sample) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.samples = append(w.samples, append(msdk.PCM16Sample(nil), s...))
	return nil
}

func (w *captureWriter) last() msdk.PCM16Sample {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.samples[len(w.samples)-1]
}

type negotiatedMediaPort struct {
	MediaPort
	audio *sdp.AudioConfig
}

func (p *negotiatedMediaPort) NegotiatedAudio() *sdp.AudioConfig { return p.audio }

func isNotFound(err error) bool {
	e, ok := errors.AsType[psrpc.Error](err)
	return ok && e.Code() == psrpc.NotFound
}

// update runs fn on c and fails the test if UpdateCall would have failed.
func update(t *testing.T, c *callController, fn func(CallController)) {
	t.Helper()
	require.NoError(t, c.update(func(cc CallController) error {
		fn(cc)
		return nil
	}))
}

func TestUpdateCallFindsInboundAndOutbound(t *testing.T) {
	in, out := &inboundCall{}, &outboundCall{}
	in.ctl.setProjectID("p_in")
	out.ctl.setProjectID("p_out")
	cm := &callManager{
		byLocalTag:  map[LocalTag]*inboundCall{"SCL_in": in},
		activeCalls: map[LocalTag]*outboundCall{"SCL_out": out},
	}

	for id, want := range map[string]string{"SCL_in": "p_in", "SCL_out": "p_out"} {
		var got string
		require.NoError(t, cm.UpdateCall(id, func(c CallController) error {
			got = c.ProjectID()
			return nil
		}))
		require.Equal(t, want, got, id)
	}

	called := false
	err := cm.UpdateCall("SCL_missing", func(CallController) error {
		called = true
		return nil
	})
	require.True(t, isNotFound(err), "got %v", err)
	require.False(t, called)
}

func TestUpdateCallReturnsFnError(t *testing.T) {
	var c callController
	want := errors.New("refused")
	require.ErrorIs(t, c.update(func(CallController) error { return want }), want)
}

func TestUpdateCallAfterClose(t *testing.T) {
	var c callController
	c.close()
	called := false
	err := c.update(func(CallController) error {
		called = true
		return nil
	})
	require.True(t, isNotFound(err), "got %v", err)
	require.False(t, called)
}

func TestProjectIDUnsetIsEmpty(t *testing.T) {
	var c callController
	update(t, &c, func(cc CallController) {
		require.Equal(t, "", cc.ProjectID())
	})
}

func TestValues(t *testing.T) {
	type keyA struct{}
	type keyB struct{}
	var c callController

	update(t, &c, func(cc CallController) {
		require.Nil(t, cc.Value(keyA{}))
		cc.SetValue(keyA{}, 1)
		cc.SetValue(keyB{}, "b")
	})
	update(t, &c, func(cc CallController) {
		require.Equal(t, 1, cc.Value(keyA{}))
		require.Equal(t, "b", cc.Value(keyB{}))
		cc.SetValue(keyA{}, nil)
	})
	update(t, &c, func(cc CallController) {
		require.Nil(t, cc.Value(keyA{}))
		require.Equal(t, "b", cc.Value(keyB{}))
	})
}

func TestTelephoneEvents(t *testing.T) {
	negotiated := func() MediaPort {
		return &negotiatedMediaPort{audio: &sdp.AudioConfig{DTMF: &sdp.CodecInfo{Type: 101}}}
	}
	cases := []struct {
		name        string
		unanswered  bool
		media       func() MediaPort
		wantEnabled bool
		wantOK      bool
	}{
		{name: "not answered", unanswered: true, media: negotiated},
		{name: "media not created", media: func() MediaPort { return nil }},
		{
			name:  "not negotiated",
			media: func() MediaPort { return &negotiatedMediaPort{} },
		},
		{
			name: "negotiated without telephone-event",
			media: func() MediaPort {
				return &negotiatedMediaPort{audio: &sdp.AudioConfig{}}
			},
			wantOK: true,
		},
		{
			name:        "negotiated with telephone-event",
			media:       negotiated,
			wantEnabled: true,
			wantOK:      true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := callController{media: tc.media}
			if !tc.unanswered {
				c.setAnswered()
			}
			update(t, &c, func(cc CallController) {
				enabled, ok := cc.TelephoneEvents()
				require.Equal(t, tc.wantEnabled, enabled)
				require.Equal(t, tc.wantOK, ok)
			})
		})
	}
}

func muted(t *testing.T, c *callController, muted bool) {
	t.Helper()
	update(t, c, func(cc CallController) {
		cc.SetInboundAudioMuted(muted)
	})
}

func TestInboundAudioMutedBeforeWriter(t *testing.T) {
	var c callController
	muted(t, &c, true)

	dst := &captureWriter{}
	w := c.wrapInboundAudio(dst)
	require.NoError(t, w.WriteSample(msdk.PCM16Sample{100, -100, 200}))
	require.Equal(t, msdk.PCM16Sample{0, 0, 0}, dst.last(), "muting before the writer exists applies once it does")
}

func TestInboundAudioMutedAfterWriter(t *testing.T) {
	var c callController
	dst := &captureWriter{}
	w := c.wrapInboundAudio(dst)

	in := msdk.PCM16Sample{100, -100, 200}
	require.NoError(t, w.WriteSample(in))
	require.Equal(t, in, dst.last(), "audio is not muted by default")

	muted(t, &c, true)
	require.NoError(t, w.WriteSample(in))
	require.Equal(t, msdk.PCM16Sample{0, 0, 0}, dst.last(), "silence keeps the sample length")

	muted(t, &c, false)
	require.NoError(t, w.WriteSample(in))
	require.Equal(t, in, dst.last())
}

func TestInboundAudioMutedReplacedWriter(t *testing.T) {
	var c callController
	c.wrapInboundAudio(&captureWriter{})
	muted(t, &c, true)

	dst := &captureWriter{}
	w := c.wrapInboundAudio(dst)
	require.NoError(t, w.WriteSample(msdk.PCM16Sample{100}))
	require.Equal(t, msdk.PCM16Sample{0}, dst.last(), "a new writer stays muted")
}

func TestInboundDTMFOptions(t *testing.T) {
	var c callController
	require.Nil(t, c.inboundDTMFOptions())

	opts := []lksdk.DataPublishOption{lksdk.WithDataPublishTopic("a")}
	update(t, &c, func(cc CallController) {
		cc.SetInboundDTMFOptions(opts)
	})
	require.Len(t, c.inboundDTMFOptions(), 1)

	// The controller keeps its own copy.
	opts[0] = nil
	require.NotNil(t, c.inboundDTMFOptions()[0])

	update(t, &c, func(cc CallController) {
		cc.SetInboundDTMFOptions(nil)
	})
	require.Nil(t, c.inboundDTMFOptions())

	update(t, &c, func(cc CallController) {
		cc.SetInboundDTMFOptions([]lksdk.DataPublishOption{})
	})
	require.Nil(t, c.inboundDTMFOptions(), "an empty slice clears the options")
}

// Digits go through the room's DTMF writer to the room, each with the call's
// options at the time it arrives.
func TestInboundDTMFDigitsCarryCallOptions(t *testing.T) {
	r := NewRoom(logger.NewTestLogger(t), &RoomStats{})
	t.Cleanup(func() { _ = r.Close() })
	type sent struct {
		digit string
		opts  []lksdk.DataPublishOption
	}
	var got []sent
	r.inboundDTMF.send = func(data lksdk.DataPacket, opts ...lksdk.DataPublishOption) error {
		d, ok := data.(*livekit.SipDTMF)
		require.True(t, ok, "a digit is published as SipDTMF, got %T", data)
		got = append(got, sent{digit: d.Digit, opts: opts})
		return nil
	}

	var c callController
	w := r.GetInboundDTMFWriter(rtp.DefClockRate, c.inboundDTMFOptions)
	require.NoError(t, w.WriteSample("1"))

	update(t, &c, func(cc CallController) {
		cc.SetInboundDTMFOptions([]lksdk.DataPublishOption{lksdk.WithDataPublishTopic("call")})
	})
	require.NoError(t, w.WriteSample("2"))

	update(t, &c, func(cc CallController) {
		cc.SetInboundDTMFOptions(nil)
	})
	require.NoError(t, w.WriteSample("3"))

	// Each digit has the writer's own option, plus the call's at that time.
	require.Len(t, got, 3)
	require.Equal(t, "1", got[0].digit)
	require.Len(t, got[0].opts, 1, "a digit before the call sets options has none of the call's")
	require.Equal(t, "2", got[1].digit)
	require.Len(t, got[1].opts, 2, "a digit gets the call's options")
	require.Equal(t, "3", got[2].digit)
	require.Len(t, got[2].opts, 1, "a digit after the call clears its options has none of the call's")
}

func TestOnEnded(t *testing.T) {
	var c callController
	var order []int
	update(t, &c, func(cc CallController) {
		cc.OnEnded(func() { order = append(order, 1) })
		cc.OnEnded(nil)
		cc.OnEnded(func() { order = append(order, 2) })
	})
	require.Empty(t, order, "callbacks wait for the call to end")

	c.close()
	require.Equal(t, []int{1, 2}, order, "callbacks run in registration order")

	c.close()
	require.Equal(t, []int{1, 2}, order, "callbacks run once")
}

func TestOnEndedAfterCloseIsNoop(t *testing.T) {
	var c callController
	ctl := &callControlLocked{c: &c}
	c.close()
	ran := false
	ctl.OnEnded(func() { ran = true })
	c.close()
	require.False(t, ran)
}

func TestOnEndedRunsWithoutLock(t *testing.T) {
	var c callController
	var err error
	update(t, &c, func(cc CallController) {
		cc.OnEnded(func() {
			// Would deadlock if close held mu while running callbacks.
			err = c.update(func(CallController) error { return nil })
		})
	})
	c.close()
	require.True(t, isNotFound(err), "got %v", err)
}

func TestCloseDropsValues(t *testing.T) {
	type key struct{}
	var c callController
	update(t, &c, func(cc CallController) {
		cc.SetValue(key{}, 1)
	})
	c.close()
	require.Nil(t, c.values)
}

// Exercises the media paths against UpdateCall for the race detector.
func TestCallControllerConcurrent(t *testing.T) {
	var c callController
	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			opts := []lksdk.DataPublishOption{lksdk.WithDataPublishReliable(true)}
			_ = c.update(func(cc CallController) error {
				cc.SetInboundDTMFOptions(opts)
				cc.SetValue(struct{}{}, i)
				cc.SetInboundAudioMuted(i%2 == 0)
				return nil
			})
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			w := c.wrapInboundAudio(&captureWriter{})
			_ = w.WriteSample(msdk.PCM16Sample{1, 2, 3})
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			_ = c.inboundDTMFOptions()
		}
	}()
	wg.Wait()
	c.close()
}

type processorTap struct {
	msdk.WriteCloser[msdk.PCM16Sample]
	heard *audioCapture
}

func (p *processorTap) WriteSample(s msdk.PCM16Sample) error {
	_ = p.heard.WriteSample(s)
	return p.WriteCloser.WriteSample(s)
}

func newServiceTestWithProcessor(t *testing.T) (*serviceTest, *audioCapture) {
	heard := &audioCapture{rate: RoomSampleRate}
	st := NewServiceTest(t, &serviceTestConfig{
		MediaProcessor: func(w msdk.WriteCloser[msdk.PCM16Sample]) msdk.WriteCloser[msdk.PCM16Sample] {
			return &processorTap{WriteCloser: w, heard: heard}
		},
		ProjectID: testCallProjectID,
	})
	return st, heard
}

const testCallProjectID = "p_call_controller"

// requireCallControllerProjectID checks the project UpdateCall reports for a live call.
func requireCallControllerProjectID(t *testing.T, st *serviceTest, callID, want string) {
	t.Helper()
	var got string
	require.NoError(t, st.Manager.UpdateCall(callID, func(c CallController) error {
		got = c.ProjectID()
		return nil
	}))
	require.Equal(t, want, got, "the call's project")
}

// requireCallControllerMedia checks, on a live call, that UpdateCall reaches
// the media the call wired up: muting the caller's audio, before the media
// processor and the room, and the options on its inbound digits.
func requireCallControllerMedia(t *testing.T, st *serviceTest, callID string, room RoomInterface, media MediaPort, processed *audioCapture) {
	t.Helper()
	tr, ok := room.(*testRoom)
	require.True(t, ok, "room should be a *testRoom")
	port := getMediaPort(t, media)
	update := func(fn func(CallController) error) {
		t.Helper()
		require.NoError(t, st.Manager.UpdateCall(callID, fn))
	}

	// The call wires up its DTMF writer last, after its audio to the room, and
	// is answered after both.
	var enabled bool
	require.Eventually(t, func() bool {
		var ok bool
		update(func(c CallController) error {
			enabled, ok = c.TelephoneEvents()
			return nil
		})
		return ok && tr.getInboundDTMFOpts() != nil
	}, 5*time.Second, 10*time.Millisecond, "call should be answered with its media wired up")
	require.True(t, enabled, "the test offer includes telephone-event")

	// The caller's audio, as the media pipeline writes it.
	track := tr.getInboundAudio()
	require.NotNil(t, track, "call should publish its track")
	tone := make(msdk.PCM16Sample, port.audioIn.SampleRate()/rtp.DefFramesPerSec)
	for i := range tone {
		tone[i] = 1000
	}
	write := func() {
		t.Helper()
		require.NoError(t, port.audioIn.WriteSample(tone))
	}

	write()
	require.Positive(t, track.toneSamples(), "audio reaches the room unmuted")
	require.Positive(t, processed.toneSamples(), "audio reaches the media processor unmuted")

	update(func(c CallController) error {
		c.SetInboundAudioMuted(true)
		return nil
	})
	tones, total := track.toneSamples(), track.totalSamples()
	heardTones, heardTotal := processed.toneSamples(), processed.totalSamples()
	write()
	require.Greater(t, track.totalSamples(), total, "silence still reaches the room")
	require.Equal(t, tones, track.toneSamples(), "the caller is silenced")
	require.Greater(t, processed.totalSamples(), heardTotal, "silence still reaches the media processor")
	require.Equal(t, heardTones, processed.toneSamples(), "the media processor never hears a muted caller")

	update(func(c CallController) error {
		c.SetInboundAudioMuted(false)
		return nil
	})
	write()
	require.Greater(t, track.toneSamples(), tones, "audio reaches the room again")

	// The options each inbound digit is published with.
	opts := tr.getInboundDTMFOpts()
	require.NotNil(t, opts, "call should give its DTMF writer the call's options")
	require.Empty(t, opts())

	update(func(c CallController) error {
		c.SetInboundDTMFOptions([]lksdk.DataPublishOption{lksdk.WithDataPublishTopic("call")})
		return nil
	})
	require.Len(t, opts(), 1, "a digit gets the call's options")

	update(func(c CallController) error {
		c.SetInboundDTMFOptions(nil)
		return nil
	})
	require.Empty(t, opts())
}

// requireCallControllerEnded checks that ending a live call runs its OnEnded
// callbacks and stops UpdateCall.
func requireCallControllerEnded(t *testing.T, st *serviceTest, callID string, end func()) {
	t.Helper()
	ended := make(chan struct{})
	require.NoError(t, st.Manager.UpdateCall(callID, func(c CallController) error {
		c.OnEnded(func() { close(ended) })
		return nil
	}))

	end()
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		require.Fail(t, "OnEnded should run when the call ends")
	}

	err := st.Manager.UpdateCall(callID, func(CallController) error { return nil })
	require.True(t, isNotFound(err), "got %v", err)
}
