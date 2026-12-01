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
	"math"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	msdk "github.com/livekit/media-sdk"
	"github.com/livekit/media-sdk/rtp"
	"github.com/livekit/media-sdk/sdp"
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
	cases := []struct {
		name        string
		media       func() MediaPort
		wantEnabled bool
		wantOK      bool
	}{
		{name: "no media func"},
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
			name: "negotiated with telephone-event",
			media: func() MediaPort {
				return &negotiatedMediaPort{audio: &sdp.AudioConfig{DTMF: &sdp.CodecInfo{Type: 101}}}
			},
			wantEnabled: true,
			wantOK:      true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := callController{media: tc.media}
			update(t, &c, func(cc CallController) {
				enabled, ok := cc.TelephoneEvents()
				require.Equal(t, tc.wantEnabled, enabled)
				require.Equal(t, tc.wantOK, ok)
			})
		})
	}
}

func TestInboundAudioGainBeforeWriter(t *testing.T) {
	var c callController
	update(t, &c, func(cc CallController) {
		require.NoError(t, cc.SetInboundAudioGain(0))
	})

	dst := &captureWriter{}
	w := c.wrapInboundAudio(dst)
	require.NoError(t, w.WriteSample(msdk.PCM16Sample{100, -100, 200}))
	require.Equal(t, msdk.PCM16Sample{0, 0, 0}, dst.last(), "a gain set before the writer exists applies once it does")
}

func TestInboundAudioGainAfterWriter(t *testing.T) {
	var c callController
	dst := &captureWriter{}
	w := c.wrapInboundAudio(dst)

	in := msdk.PCM16Sample{100, -100, 200}
	require.NoError(t, w.WriteSample(in))
	require.Equal(t, in, dst.last(), "the default gain is 1")

	update(t, &c, func(cc CallController) {
		require.NoError(t, cc.SetInboundAudioGain(0))
	})
	require.NoError(t, w.WriteSample(in))
	require.Equal(t, msdk.PCM16Sample{0, 0, 0}, dst.last(), "silence keeps the sample length")

	update(t, &c, func(cc CallController) {
		require.NoError(t, cc.SetInboundAudioGain(1))
	})
	require.NoError(t, w.WriteSample(in))
	require.Equal(t, in, dst.last())
}

func TestInboundAudioGainReplacedWriter(t *testing.T) {
	var c callController
	c.wrapInboundAudio(&captureWriter{})
	update(t, &c, func(cc CallController) {
		require.NoError(t, cc.SetInboundAudioGain(0))
	})

	dst := &captureWriter{}
	w := c.wrapInboundAudio(dst)
	require.NoError(t, w.WriteSample(msdk.PCM16Sample{100}))
	require.Equal(t, msdk.PCM16Sample{0}, dst.last(), "a new writer takes the current gain")
}

func TestInboundAudioGainInvalid(t *testing.T) {
	var c callController
	dst := &captureWriter{}
	w := c.wrapInboundAudio(dst)
	update(t, &c, func(cc CallController) {
		require.NoError(t, cc.SetInboundAudioGain(0))
		require.Error(t, cc.SetInboundAudioGain(-1))
	})
	require.NoError(t, w.WriteSample(msdk.PCM16Sample{100}))
	require.Equal(t, msdk.PCM16Sample{0}, dst.last(), "an invalid gain leaves the previous one")

	// The stored gain is unchanged too, so a later writer stays silent.
	dst2 := &captureWriter{}
	w2 := c.wrapInboundAudio(dst2)
	require.NoError(t, w2.WriteSample(msdk.PCM16Sample{100}))
	require.Equal(t, msdk.PCM16Sample{0}, dst2.last())
}

func TestInboundAudioGainInvalidBeforeWriter(t *testing.T) {
	var c callController
	update(t, &c, func(cc CallController) {
		require.NoError(t, cc.SetInboundAudioGain(0))
		require.Error(t, cc.SetInboundAudioGain(-1))
		require.Error(t, cc.SetInboundAudioGain(float32(math.NaN())))
	})

	dst := &captureWriter{}
	w := c.wrapInboundAudio(dst)
	require.NoError(t, w.WriteSample(msdk.PCM16Sample{100}))
	require.Equal(t, msdk.PCM16Sample{0}, dst.last(), "an invalid gain before the writer exists leaves the previous one")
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
			gain := float32(i % 2)
			opts := []lksdk.DataPublishOption{lksdk.WithDataPublishReliable(true)}
			_ = c.update(func(cc CallController) error {
				cc.SetInboundDTMFOptions(opts)
				cc.SetValue(struct{}{}, i)
				return cc.SetInboundAudioGain(gain)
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

// dataPublishOptionProbe returns an option that counts how often it is applied.
// lksdk.DataPublishOption takes an unexported type, so it is built by reflection.
func dataPublishOptionProbe(applied *atomic.Int32) lksdk.DataPublishOption {
	return reflect.MakeFunc(reflect.TypeFor[lksdk.DataPublishOption](), func([]reflect.Value) []reflect.Value {
		applied.Add(1)
		return nil
	}).Interface().(lksdk.DataPublishOption)
}

// applyDataPublishOptions applies opts to fresh options, as PublishDataPacket does.
func applyDataPublishOptions(opts []lksdk.DataPublishOption) {
	arg := reflect.New(reflect.TypeFor[lksdk.DataPublishOption]().In(0).Elem())
	for _, o := range opts {
		reflect.ValueOf(o).Call([]reflect.Value{arg})
	}
}

// requireCallControllerMedia checks, on a live call, that UpdateCall reaches
// the media the call wired up: the gain on the caller's audio to the room and
// the options on its inbound digits.
func requireCallControllerMedia(t *testing.T, st *serviceTest, callID string, room RoomInterface, media MediaPort) {
	t.Helper()
	tr, ok := room.(*testRoom)
	require.True(t, ok, "room should be a *testRoom")
	port := getMediaPort(t, media)
	update := func(fn func(CallController) error) {
		t.Helper()
		require.NoError(t, st.Manager.UpdateCall(callID, fn))
	}

	update(func(c CallController) error {
		enabled, ok := c.TelephoneEvents()
		require.True(t, ok, "a live call has negotiated SDP")
		require.True(t, enabled, "the test offer includes telephone-event")
		return nil
	})

	// The caller's audio, as the media pipeline writes it.
	var track *audioCapture
	require.Eventually(t, func() bool {
		track = tr.getInboundAudio()
		return track != nil
	}, 5*time.Second, 10*time.Millisecond, "call should publish its track")
	tone := make(msdk.PCM16Sample, port.audioIn.SampleRate()/rtp.DefFramesPerSec)
	for i := range tone {
		tone[i] = 1000
	}
	write := func() {
		t.Helper()
		require.NoError(t, port.audioIn.WriteSample(tone))
	}

	write()
	require.Positive(t, track.toneSamples(), "audio reaches the room at the default gain")

	update(func(c CallController) error { return c.SetInboundAudioGain(0) })
	tones, total := track.toneSamples(), track.totalSamples()
	write()
	require.Greater(t, track.totalSamples(), total, "silence still reaches the room")
	require.Equal(t, tones, track.toneSamples(), "the caller is silenced")

	update(func(c CallController) error { return c.SetInboundAudioGain(1) })
	write()
	require.Greater(t, track.toneSamples(), tones, "audio reaches the room again")

	// The options each inbound digit is published with.
	opts := tr.getInboundDTMFOpts()
	require.NotNil(t, opts, "call should give its DTMF writer the call's options")
	require.Empty(t, opts())

	var applied atomic.Int32
	update(func(c CallController) error {
		c.SetInboundDTMFOptions([]lksdk.DataPublishOption{dataPublishOptionProbe(&applied)})
		return nil
	})
	applyDataPublishOptions(opts())
	require.EqualValues(t, 1, applied.Load(), "a digit gets the call's options")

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
