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

//go:build gst

package videomix

import (
	"context"
	"fmt"
	"os"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/go-gst/go-gst/gst"
	"github.com/go-gst/go-gst/gst/app"
	"github.com/pion/rtp"
	"github.com/pion/rtp/codecs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/livekit/protocol/logger"
)

// rtpSource generates live H.264 RTP like a room publisher: videotestsrc ! x264enc ! rtph264pay ! appsink.
func rtpSource(t *testing.T, ctx context.Context, pattern string, w, h int, out func(*rtp.Packet)) {
	t.Helper()
	rtpSourceWith(t, ctx, pattern, w, h, "constrained-baseline", out)
}

// rtpSourceWith is rtpSource with an H.264 profile. A main profile stream has B-frames: its
// decoder reports latency, like a real camera's.
func rtpSourceWith(t *testing.T, ctx context.Context, pattern string, w, h int, profile string, out func(*rtp.Packet)) {
	t.Helper()
	initGst()
	enc := "x264enc tune=zerolatency speed-preset=ultrafast key-int-max=15"
	if profile != "constrained-baseline" {
		enc = "x264enc speed-preset=ultrafast key-int-max=15 bframes=2"
	}
	desc := fmt.Sprintf("videotestsrc is-live=true pattern=%s ! video/x-raw,width=%d,height=%d,framerate=15/1 ! "+
		"%s ! video/x-h264,profile=%s ! "+
		"rtph264pay config-interval=-1 mtu=1200 pt=96 ! appsink name=sink sync=false", pattern, w, h, enc, profile)
	pipeline, err := gst.NewPipelineFromString(desc)
	require.NoError(t, err)
	sinkEl, err := pipeline.GetElementByName("sink")
	require.NoError(t, err)
	sink := app.SinkFromElement(sinkEl)
	sink.SetCallbacks(&app.SinkCallbacks{NewSampleFunc: func(s *app.Sink) gst.FlowReturn {
		sample := s.PullSample()
		if sample == nil {
			return gst.FlowEOS
		}
		var p rtp.Packet
		if err := p.Unmarshal(sample.GetBuffer().Bytes()); err == nil {
			out(&p)
		}
		return gst.FlowOK
	}})
	require.NoError(t, pipeline.SetState(gst.StatePlaying))
	go func() {
		<-ctx.Done()
		_ = pipeline.SetState(gst.StateNull)
	}()
}

// decodedFrames decodes an output's RTP stream and reports decoded frame sizes.
type decodedFrames struct {
	mu     sync.Mutex
	dep    codecs.H264Packet
	au     []byte
	src    *app.Source
	frames int
	width  int
	height int
	luma   float64 // mean luma of the last frame: about 16 for black, 235 for white
}

func newDecoder(t *testing.T, ctx context.Context) *decodedFrames {
	t.Helper()
	d := &decodedFrames{}
	pipeline, err := gst.NewPipelineFromString("appsrc name=src is-live=true format=time do-timestamp=true " +
		"caps=video/x-h264,stream-format=byte-stream,alignment=au ! h264parse ! avdec_h264 ! appsink name=sink sync=false")
	require.NoError(t, err)
	srcEl, err := pipeline.GetElementByName("src")
	require.NoError(t, err)
	d.src = app.SrcFromElement(srcEl)
	sinkEl, err := pipeline.GetElementByName("sink")
	require.NoError(t, err)
	app.SinkFromElement(sinkEl).SetCallbacks(&app.SinkCallbacks{NewSampleFunc: func(s *app.Sink) gst.FlowReturn {
		sample := s.PullSample()
		if sample == nil {
			return gst.FlowEOS
		}
		st := sample.GetCaps().GetStructureAt(0)
		w, _ := st.GetValue("width")
		h, _ := st.GetValue("height")
		luma := -1.0
		if buf := sample.GetBuffer(); buf != nil {
			if mapped := buf.Map(gst.MapRead); mapped != nil {
				luma = meanLuma(mapped.Bytes(), w.(int)*h.(int))
				buf.Unmap()
			}
		}
		d.mu.Lock()
		d.frames++
		d.width, _ = w.(int)
		d.height, _ = h.(int)
		d.luma = luma
		d.mu.Unlock()
		return gst.FlowOK
	}})
	require.NoError(t, pipeline.SetState(gst.StatePlaying))
	go func() {
		<-ctx.Done()
		_ = pipeline.SetState(gst.StateNull)
	}()
	return d
}

func (d *decodedFrames) writeRTP(p *rtp.Packet) {
	d.mu.Lock()
	defer d.mu.Unlock()
	b, err := d.dep.Unmarshal(p.Payload)
	if err == nil {
		d.au = append(d.au, b...)
	}
	if p.Marker && len(d.au) > 0 {
		d.src.PushBuffer(gst.NewBufferFromBytes(d.au))
		d.au = nil
	}
}

// meanLuma averages the Y plane of an I420 frame (its first n bytes; test sizes have no row padding).
func meanLuma(b []byte, n int) float64 {
	if n <= 0 || len(b) < n {
		return -1
	}
	var sum int
	for _, v := range b[:n] {
		sum += int(v)
	}
	return float64(sum) / float64(n)
}

func (d *decodedFrames) lastLuma() float64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.luma
}

func (d *decodedFrames) stats() (frames, w, h int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.frames, d.width, d.height
}

func newTestMixer(t *testing.T) Mixer {
	t.Helper()
	require.True(t, Available(), "GStreamer elements missing")
	m, err := New(Config{Width: 640, Height: 360, FPS: 15, HWAccel: HWAccelNone, Log: logger.NewTestLogger(t)})
	require.NoError(t, err)
	t.Cleanup(m.Close)
	return m
}

func TestMixerComposesAndEncodes(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m := newTestMixer(t)

	for i, pattern := range []string{"smpte", "ball"} {
		in, err := m.AddInput(fmt.Sprintf("track-%d", i), InputInfo{Owner: fmt.Sprintf("p%d", i), Codec: CodecH264})
		require.NoError(t, err)
		rtpSource(t, ctx, pattern, 320, 180, func(p *rtp.Packet) { _ = in.WriteRTP(p) })
	}

	full := newDecoder(t, ctx)
	small := newDecoder(t, ctx)
	o1, err := m.AddOutput(OutputSpec{Width: 640, Height: 360, BitrateKbps: 800, PacketizationMode: 1}, View{}, full.writeRTP)
	require.NoError(t, err)
	o2, err := m.AddOutput(OutputSpec{Width: 320, Height: 180, BitrateKbps: 300, PacketizationMode: 1}, View{}, small.writeRTP)
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		f1, _, _ := full.stats()
		f2, _, _ := small.stats()
		return f1 >= 10 && f2 >= 10
	}, 15*time.Second, 50*time.Millisecond, "both outputs decode")

	_, w, h := full.stats()
	assert.Equal(t, [2]int{640, 360}, [2]int{w, h})
	_, w, h = small.stats()
	assert.Equal(t, [2]int{320, 180}, [2]int{w, h})

	st := m.Stats()
	assert.Equal(t, Stats{Inputs: 2, Views: 1, Groups: 2, Outputs: 2}, st)

	// A third call with the same capabilities shares the first encoder.
	shared := newDecoder(t, ctx)
	o3, err := m.AddOutput(OutputSpec{Width: 640, Height: 360, BitrateKbps: 820, PacketizationMode: 1}, View{}, shared.writeRTP)
	require.NoError(t, err)
	assert.Equal(t, 2, m.Stats().Groups, "encode once per group")
	require.Eventually(t, func() bool { f, _, _ := shared.stats(); return f >= 5 }, 10*time.Second, 50*time.Millisecond,
		"the late joiner gets a keyframe and decodes")

	o3.RequestKeyframe()
	o2.Close()
	require.Eventually(t, func() bool { return m.Stats().Groups == 1 }, 5*time.Second, 20*time.Millisecond, "last subscriber stops the encoder")

	m.RemoveInput("track-1")
	assert.Equal(t, 1, m.Stats().Inputs)
	before, _, _ := full.stats()
	require.Eventually(t, func() bool { f, _, _ := full.stats(); return f > before+5 }, 10*time.Second, 50*time.Millisecond,
		"output keeps running after an input leaves")
	o1.Close()
	o3.Close()
}

func TestMixerPacketizationMode0(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m := newTestMixer(t)
	in, err := m.AddInput("track", InputInfo{Owner: "p", Codec: CodecH264})
	require.NoError(t, err)
	rtpSource(t, ctx, "smpte", 640, 360, func(p *rtp.Packet) { _ = in.WriteRTP(p) })

	dec := newDecoder(t, ctx)
	var mu sync.Mutex
	var bad, total int
	_, err = m.AddOutput(OutputSpec{Width: 640, Height: 360, BitrateKbps: 1500, PacketizationMode: 0}, View{}, func(p *rtp.Packet) {
		mu.Lock()
		total++
		typ := p.Payload[0] & 0x1f
		if typ < 1 || typ > 23 || len(p.Payload) > rtpMTU {
			bad++
		}
		mu.Unlock()
		dec.writeRTP(p)
	})
	require.NoError(t, err)
	require.Eventually(t, func() bool { f, _, _ := dec.stats(); return f >= 10 }, 15*time.Second, 50*time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	assert.Zero(t, bad, "every packet is a single NAL unit within the MTU")
	assert.Greater(t, total, 10)
}

func TestMixerEmptyRoomSendsBlack(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m := newTestMixer(t)
	dec := newDecoder(t, ctx)
	_, err := m.AddOutput(OutputSpec{Width: 320, Height: 180, BitrateKbps: 256, PacketizationMode: 1}, View{}, dec.writeRTP)
	require.NoError(t, err)
	require.Eventually(t, func() bool { f, _, _ := dec.stats(); return f >= 5 }, 10*time.Second, 50*time.Millisecond,
		"the endpoint gets video even before anyone publishes")
}

// lumaSettles waits until an output's picture has the expected mean luma.
func lumaSettles(t *testing.T, d *decodedFrames, ok func(float64) bool, msg string) {
	t.Helper()
	require.Eventually(t, func() bool { return ok(d.lastLuma()) }, 15*time.Second, 50*time.Millisecond,
		"%s (last mean luma %.0f)", msg, d.lastLuma())
}

func white(l float64) bool { return l > 200 }
func black(l float64) bool { return l >= 0 && l < 40 }
func mixed(l float64) bool { return l > 40 && l < 150 }

func TestMixerViewLeavesOutOwner(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m := newTestMixer(t)
	spec := OutputSpec{Width: 320, Height: 180, BitrateKbps: 512, PacketizationMode: 1}

	// The full view exists before the input; the other view is added to a running input.
	all := newDecoder(t, ctx)
	oAll, err := m.AddOutput(spec, View{}, all.writeRTP)
	require.NoError(t, err)
	in, err := m.AddInput("poly-cam", InputInfo{Owner: "poly", Codec: CodecH264})
	require.NoError(t, err)
	rtpSource(t, ctx, "white", 320, 180, func(p *rtp.Packet) { _ = in.WriteRTP(p) })
	self := newDecoder(t, ctx)
	oSelf, err := m.AddOutput(spec, View{Exclude: "poly"}, self.writeRTP)
	require.NoError(t, err)

	lumaSettles(t, all, white, "the full view shows the camera")
	lumaSettles(t, self, black, "the owner's view leaves its own camera out")
	assert.Equal(t, Stats{Inputs: 1, Views: 2, Groups: 2, Outputs: 2}, m.Stats())

	// Removing a view keeps the input and the other view running.
	oSelf.Close()
	require.Eventually(t, func() bool { return m.Stats().Views == 1 }, 5*time.Second, 20*time.Millisecond)
	before, _, _ := all.stats()
	require.Eventually(t, func() bool { f, _, _ := all.stats(); return f > before+10 }, 10*time.Second, 50*time.Millisecond,
		"the full view keeps running after the other view stops")
	lumaSettles(t, all, white, "the camera is still shown")
	oAll.Close()
}

func TestMixerScreenShareAndVisibility(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m := newTestMixer(t)
	add := func(id, owner, pattern string, kind InputKind) {
		in, err := m.AddInput(id, InputInfo{Owner: owner, Kind: kind, Codec: CodecH264})
		require.NoError(t, err)
		rtpSource(t, ctx, pattern, 320, 180, func(p *rtp.Packet) { _ = in.WriteRTP(p) })
	}
	add("cam-a", "a", "white", InputCamera)
	add("cam-b", "b", "black", InputCamera)
	dec := newDecoder(t, ctx)
	_, err := m.AddOutput(OutputSpec{Width: 320, Height: 180, BitrateKbps: 512, PacketizationMode: 1}, View{}, dec.writeRTP)
	require.NoError(t, err)
	lumaSettles(t, dec, mixed, "two cameras share a grid")

	add("screen-b", "b", "white", InputScreen)
	lumaSettles(t, dec, white, "a screen share fills the picture alone")

	m.SetInputVisible("screen-b", false)
	lumaSettles(t, dec, mixed, "hiding the share brings the grid back")

	m.SetInputVisible("cam-a", false)
	lumaSettles(t, dec, black, "a camera turned off leaves the grid")
	m.SetInputVisible("cam-a", true)
	lumaSettles(t, dec, mixed, "turned back on, it returns")

	// A solo view shows one camera full frame, whatever else is in the room.
	solo := newDecoder(t, ctx)
	oSolo, err := m.AddOutput(OutputSpec{Width: 320, Height: 180, BitrateKbps: 512, PacketizationMode: 1}, View{Solo: "cam-a"}, solo.writeRTP)
	require.NoError(t, err)
	lumaSettles(t, solo, white, "camera a alone, full frame")
	m.SetInputVisible("cam-a", false)
	m.SetInputVisible("screen-b", true)
	lumaSettles(t, dec, white, "the grid view shows the share")
	lumaSettles(t, solo, black, "the solo view ignores the share, and its camera is off")
	m.SetInputVisible("cam-a", true)
	m.SetInputVisible("screen-b", false)
	lumaSettles(t, solo, white, "camera a is back")
	assert.Equal(t, 2, m.Stats().Views)
	oSolo.Close()
	require.Eventually(t, func() bool { return m.Stats().Views == 1 }, 5*time.Second, 20*time.Millisecond)

	m.RemoveInput("screen-b")
	m.RemoveInput("cam-b")
	lumaSettles(t, dec, white, "the last camera fills the picture")
}

func cpuTime() time.Duration {
	var ru syscall.Rusage
	_ = syscall.Getrusage(syscall.RUSAGE_SELF, &ru)
	return time.Duration(ru.Utime.Nano() + ru.Stime.Nano())
}

// TestMixerCPU reports the CPU cost of composition. Run with VIDEOMIX_CPU=1.
// The test publishers (x264 encoders) run in the same process, so their cost is measured
// alone first and subtracted.
func TestMixerCPU(t *testing.T) {
	if os.Getenv("VIDEOMIX_CPU") == "" {
		t.Skip("set VIDEOMIX_CPU=1 to measure")
	}
	const window = 10 * time.Second
	measure := func(run func()) float64 {
		run()
		time.Sleep(2 * time.Second) // warm up
		start, wall := cpuTime(), time.Now()
		time.Sleep(window)
		return float64(cpuTime()-start) / float64(time.Since(wall)) * 100
	}

	ctx, cancel := context.WithCancel(context.Background())
	var inputs []func(*rtp.Packet)
	var mu sync.Mutex
	sources := measure(func() {
		for i := range 4 {
			rtpSource(t, ctx, []string{"smpte", "ball", "snow", "pinwheel"}[i], 640, 360, func(p *rtp.Packet) {
				mu.Lock()
				defer mu.Unlock()
				if i < len(inputs) && inputs[i] != nil {
					inputs[i](p)
				}
			})
		}
	})
	t.Logf("4 test publishers alone: %.0f%% CPU", sources)

	m := newTestMixer(t)
	mu.Lock()
	for i := range 4 {
		in, err := m.AddInput(fmt.Sprintf("t%d", i), InputInfo{Owner: fmt.Sprintf("p%d", i), Codec: CodecH264})
		require.NoError(t, err)
		inputs = append(inputs, func(p *rtp.Packet) { _ = in.WriteRTP(p) })
	}
	mu.Unlock()

	var outs []Output
	for _, calls := range []int{1, 3, 10} {
		cpu := measure(func() {
			for len(outs) < calls {
				// Alternate between two endpoint types: 720p-class and 360p-class.
				spec := OutputSpec{Width: 640, Height: 360, BitrateKbps: 1024, PacketizationMode: 1}
				if len(outs)%2 == 1 {
					spec = OutputSpec{Width: 320, Height: 180, BitrateKbps: 384, PacketizationMode: 1}
				}
				o, err := m.AddOutput(spec, View{}, func(*rtp.Packet) {})
				require.NoError(t, err)
				outs = append(outs, o)
			}
		})
		mix := cpu - sources
		t.Logf("4 inputs -> %2d calls (%d encoders): %.0f%% CPU for composition, %.1f%% per call",
			calls, m.Stats().Groups, mix, mix/float64(calls))
	}
	cancel()
}

// TestMixerGridTilesForCamerasOff: a person with the camera off gets an initials tile, named;
// the grid is no longer black.
func TestMixerGridTilesForCamerasOff(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m := newTestMixer(t)
	spec := OutputSpec{Width: 320, Height: 180, BitrateKbps: 512, PacketizationMode: 1}
	dec := newDecoder(t, ctx)
	_, err := m.AddOutput(spec, View{Exclude: "poly"}, dec.writeRTP)
	require.NoError(t, err)
	lumaSettles(t, dec, black, "nobody else: black")

	m.SetParticipant(Participant{Identity: "poly", Name: "Poly", Person: true})
	m.SetParticipant(Participant{Identity: "alice", Name: "Alice Smith", Person: true})
	lumaSettles(t, dec, func(l float64) bool { return l > 42 && l < 120 }, "alice's initials tile")
	assert.Equal(t, map[string]bool{"alice": true}, m.ShownParticipants())

	// Her camera comes on: the tile shows it.
	in, err := m.AddInput("alice-cam", InputInfo{Owner: "alice", Codec: CodecH264})
	require.NoError(t, err)
	rtpSource(t, ctx, "white", 320, 180, func(p *rtp.Packet) { _ = in.WriteRTP(p) })
	m.SetParticipant(Participant{Identity: "alice", Name: "Alice Smith", Person: true, Camera: true})
	lumaSettles(t, dec, white, "her camera, with her name at the bottom left")

	m.RemoveParticipant("alice")
	m.RemoveInput("alice-cam")
	lumaSettles(t, dec, black, "she left")
}

// TestMixerGridSurvivesCameraStopping: a camera that stops sending (turned off in the browser)
// must not freeze the grid, even when another camera's decoder adds latency.
func TestMixerGridSurvivesCameraStopping(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m := newTestMixer(t)
	spec := OutputSpec{Width: 320, Height: 180, BitrateKbps: 512, PacketizationMode: 1}
	dec := newDecoder(t, ctx)
	_, err := m.AddOutput(spec, View{Exclude: "poly"}, dec.writeRTP)
	require.NoError(t, err)
	m.SetParticipant(Participant{Identity: "poly", Name: "Poly", Person: true})

	// alice: a camera whose decoder adds latency (B-frames); bob: a camera that will stop.
	for _, who := range []string{"alice", "bob"} {
		m.SetParticipant(Participant{Identity: who, Name: who, Person: true, Camera: true})
	}
	alice, err := m.AddInput("alice-cam", InputInfo{Owner: "alice", Codec: CodecH264})
	require.NoError(t, err)
	rtpSourceWith(t, ctx, "white", 320, 180, "main", func(p *rtp.Packet) { _ = alice.WriteRTP(p) })
	bob, err := m.AddInput("bob-cam", InputInfo{Owner: "bob", Codec: CodecH264})
	require.NoError(t, err)
	bobCtx, stopBob := context.WithCancel(ctx)
	rtpSource(t, bobCtx, "white", 320, 180, func(p *rtp.Packet) { _ = bob.WriteRTP(p) })
	require.Eventually(t, func() bool { f, _, _ := dec.stats(); return f >= 15 }, 15*time.Second, 50*time.Millisecond)

	// bob turns his camera off: his RTP stops and his tile shows initials.
	stopBob()
	m.SetInputVisible("bob-cam", false)
	m.SetParticipant(Participant{Identity: "bob", Name: "bob", Person: true})
	before, _, _ := dec.stats()
	require.Eventually(t, func() bool { f, _, _ := dec.stats(); return f > before+30 }, 15*time.Second, 50*time.Millisecond,
		"the grid keeps running while a camera is silent")
}
