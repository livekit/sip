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
	"errors"
	"fmt"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-gst/go-gst/gst"
	"github.com/go-gst/go-gst/gst/app"
	"github.com/pion/rtp"

	"github.com/livekit/protocol/logger"
)

var initOnce sync.Once

func initGst() { initOnce.Do(func() { gst.Init(nil) }) }

// Available reports whether video composition is built in and the required elements exist.
func Available() bool {
	initGst()
	for _, name := range []string{"compositor", "appsrc", "appsink", "rtph264depay", "h264parse"} {
		if gst.Find(name) == nil {
			return false
		}
	}
	return pickEncoder(HWAccelNone, 1) != ""
}

// elementsAvailable reports whether all factories exist.
func elementsAvailable(names ...string) bool {
	for _, n := range names {
		if gst.Find(n) == nil {
			return false
		}
	}
	return true
}

func vaDevice() bool {
	_, err := os.Stat("/dev/dri/renderD128")
	return err == nil
}

// pickEncoder chooses an H.264 encoder. Hardware encoders cannot bound slice sizes,
// so packetization mode 0 always uses x264.
func pickEncoder(hw HWAccel, mode int) string {
	if mode == 1 {
		if (hw == HWAccelAuto || hw == HWAccelVAAPI) && vaDevice() && elementsAvailable("vah264enc") {
			return "vah264enc"
		}
		if (hw == HWAccelAuto || hw == HWAccelNVENC) && elementsAvailable("nvh264enc") {
			return "nvh264enc"
		}
	}
	for _, n := range []string{"x264enc", "openh264enc"} {
		if elementsAvailable(n) {
			return n
		}
	}
	return ""
}

func pickDecoder(hw HWAccel, codec Codec) string {
	switch codec {
	case CodecVP8:
		if (hw == HWAccelAuto || hw == HWAccelVAAPI) && vaDevice() && elementsAvailable("vavp8dec") {
			return "vavp8dec"
		}
		return "vp8dec"
	default:
		if (hw == HWAccelAuto || hw == HWAccelVAAPI) && vaDevice() && elementsAvailable("vah264dec") {
			return "vah264dec"
		}
		if (hw == HWAccelAuto || hw == HWAccelNVENC) && elementsAvailable("nvh264dec") {
			return "nvh264dec"
		}
		for _, n := range []string{"avdec_h264", "openh264dec"} {
			if elementsAvailable(n) {
				return n
			}
		}
		return ""
	}
}

func newElements(factories ...string) ([]*gst.Element, error) {
	out := make([]*gst.Element, 0, len(factories))
	for _, f := range factories {
		e, err := gst.NewElement(f)
		if err != nil {
			return nil, fmt.Errorf("cannot create %s: %w", f, err)
		}
		out = append(out, e)
	}
	return out, nil
}

func capsFilter(caps string) (*gst.Element, error) {
	e, err := gst.NewElement("capsfilter")
	if err != nil {
		return nil, err
	}
	if err := e.SetProperty("caps", gst.NewCapsFromString(caps)); err != nil {
		return nil, err
	}
	return e, nil
}

type gstMixer struct {
	conf     Config
	log      logger.Logger
	pipeline *gst.Pipeline
	comp     *gst.Element
	tee      *gst.Element

	mu     sync.Mutex
	inputs map[string]*gstInput
	order  []string
	groups map[OutputSpec]*gstGroup
	closed bool

	busDone chan struct{}
}

// New creates a GStreamer mixer and starts its pipeline. The composed picture is black
// until inputs are added.
func New(conf Config) (Mixer, error) {
	conf.applyDefaults()
	initGst()
	m := &gstMixer{
		conf:    conf,
		log:     conf.Log.WithComponent("videomix"),
		inputs:  make(map[string]*gstInput),
		groups:  make(map[OutputSpec]*gstGroup),
		busDone: make(chan struct{}),
	}
	if err := m.build(); err != nil {
		if m.pipeline != nil {
			_ = m.pipeline.SetState(gst.StateNull)
		}
		return nil, err
	}
	go m.watchBus()
	return m, nil
}

func (m *gstMixer) build() error {
	var err error
	m.pipeline, err = gst.NewPipeline("sip-videomix")
	if err != nil {
		return err
	}
	rawCaps := fmt.Sprintf("video/x-raw,width=%d,height=%d,framerate=%d/1", m.conf.Width, m.conf.Height, m.conf.FPS)

	// A live black background keeps the compositor producing frames when no input is active.
	els, err := newElements("videotestsrc", "compositor", "tee")
	if err != nil {
		return err
	}
	bg, comp, tee := els[0], els[1], els[2]
	bg.SetArg("pattern", "black")
	_ = bg.SetProperty("is-live", true)
	bgCaps, err := capsFilter(rawCaps)
	if err != nil {
		return err
	}
	comp.SetArg("background", "black")
	outCaps, err := capsFilter(rawCaps)
	if err != nil {
		return err
	}
	_ = tee.SetProperty("allow-not-linked", true)
	if err := m.pipeline.AddMany(bg, bgCaps, comp, outCaps, tee); err != nil {
		return err
	}
	if err := gst.ElementLinkMany(bg, bgCaps, comp, outCaps, tee); err != nil {
		return err
	}
	m.comp, m.tee = comp, tee
	return m.pipeline.SetState(gst.StatePlaying)
}

func (m *gstMixer) watchBus() {
	defer close(m.busDone)
	bus := m.pipeline.GetPipelineBus()
	for {
		msg := bus.TimedPopFiltered(gst.ClockTime(200*time.Millisecond), gst.MessageError|gst.MessageWarning|gst.MessageEOS)
		m.mu.Lock()
		closed := m.closed
		m.mu.Unlock()
		if closed {
			return
		}
		if msg == nil {
			continue
		}
		switch msg.Type() {
		case gst.MessageError:
			gerr := msg.ParseError()
			m.log.Warnw("video mixer error", gerr, "source", msg.Source(), "debug", gerr.DebugString())
		case gst.MessageWarning:
			m.log.Debugw("video mixer warning", "warning", msg.ParseWarning().Error(), "source", msg.Source())
		}
	}
}

// gstInput is one room track: appsrc ! rtpjitterbuffer ! depay ! [parse] ! decoder ! videoconvert ! queue ! compositor.
type gstInput struct {
	id    string
	src   *app.Source
	elems []*gst.Element
	pad   *gst.Pad // compositor sink pad

	mu  sync.Mutex
	buf []byte
}

func (m *gstMixer) AddInput(id string, codec Codec) (Input, error) {
	dec := pickDecoder(m.conf.HWAccel, codec)
	depay, encName := "rtph264depay", "H264"
	var parse []string
	if codec == CodecVP8 {
		depay, encName = "rtpvp8depay", "VP8"
	} else {
		parse = []string{"h264parse"}
	}
	if dec == "" || !elementsAvailable(depay) {
		return nil, fmt.Errorf("no decoder for %s", codec)
	}

	src, err := app.NewAppSrc()
	if err != nil {
		return nil, err
	}
	src.SetCaps(gst.NewCapsFromString(fmt.Sprintf("application/x-rtp,media=video,clock-rate=%d,encoding-name=%s", clockRate, encName)))
	_ = src.SetProperty("is-live", true)
	_ = src.SetProperty("do-timestamp", true)
	src.SetArg("format", "time")
	// Never block the caller: drop the oldest data if the decoder falls behind.
	_ = src.SetProperty("max-bytes", uint64(2<<20))
	src.SetArg("leaky-type", "downstream")

	names := append([]string{"rtpjitterbuffer", depay}, parse...)
	names = append(names, dec, "videoconvert", "queue")
	els, err := newElements(names...)
	if err != nil {
		return nil, err
	}
	jb := els[0]
	_ = jb.SetProperty("latency", uint(100))
	_ = jb.SetProperty("drop-on-latency", true)
	queue := els[len(els)-1]
	_ = queue.SetProperty("max-size-buffers", uint(3))
	queue.SetArg("leaky", "downstream")

	chain := append([]*gst.Element{src.Element}, els...)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, errors.New("mixer closed")
	}
	if old := m.inputs[id]; old != nil {
		m.removeLocked(id)
	}
	if err := m.pipeline.AddMany(chain...); err != nil {
		return nil, err
	}
	if err := gst.ElementLinkMany(chain...); err != nil {
		_ = m.pipeline.RemoveMany(chain...)
		return nil, err
	}
	pad := m.comp.GetRequestPad("sink_%u")
	if pad == nil {
		_ = m.pipeline.RemoveMany(chain...)
		return nil, errors.New("cannot get compositor pad")
	}
	if r := queue.GetStaticPad("src").Link(pad); r != gst.PadLinkOK {
		m.comp.ReleaseRequestPad(pad)
		_ = m.pipeline.RemoveMany(chain...)
		return nil, fmt.Errorf("cannot link input: %v", r)
	}
	m.guardTimestamps(id, queue.GetStaticPad("src"))
	for _, e := range chain {
		e.SyncStateWithParent()
	}
	in := &gstInput{id: id, src: src, elems: chain, pad: pad}
	m.inputs[id] = in
	m.order = append(m.order, id)
	m.relayoutLocked()
	m.log.Debugw("video mixer input added", "id", id, "codec", codec, "decoder", dec)
	return in, nil
}

// guardTimestamps keeps one input's untimestamped frame from stopping the whole mixer.
// The compositor fails with "Need timestamped buffers!" on a frame with no PTS, and the
// error stops every input. A decoder fed live WebRTC H.264 can emit such a frame, so a
// frame without a PTS is stamped with the current running time, which is what
// do-timestamp would have given it in a live pipeline. A frame that can't be changed
// in place is dropped.
func (m *gstMixer) guardTimestamps(id string, pad *gst.Pad) {
	var stamped, dropped atomic.Uint64
	pad.AddProbe(gst.PadProbeTypeBuffer, func(_ *gst.Pad, info *gst.PadProbeInfo) gst.PadProbeReturn {
		buf := info.GetBuffer()
		if buf == nil || buf.PresentationTimestamp() != gst.ClockTimeNone {
			return gst.PadProbeOK
		}
		clock := m.pipeline.GetClock()
		if clock == nil || !buf.IsWritable() {
			if n := dropped.Add(1); n == 1 || n%300 == 0 {
				m.log.Infow("video mixer dropped frame without timestamp", "id", id, "count", n)
			}
			return gst.PadProbeDrop
		}
		now, base := clock.GetTime(), m.pipeline.GetBaseTime()
		if now < base {
			return gst.PadProbeDrop
		}
		buf.SetPresentationTimestamp(now - base)
		if n := stamped.Add(1); n == 1 || n%300 == 0 {
			m.log.Infow("video mixer stamped frame without timestamp", "id", id, "count", n)
		}
		return gst.PadProbeOK
	})
}

func (in *gstInput) WriteRTP(p *rtp.Packet) error {
	in.mu.Lock()
	n := p.MarshalSize()
	if cap(in.buf) < n {
		in.buf = make([]byte, n)
	}
	b := in.buf[:n]
	_, err := p.MarshalTo(b)
	if err != nil {
		in.mu.Unlock()
		return err
	}
	buf := gst.NewBufferFromBytes(b) // copies into GStreamer memory
	in.mu.Unlock()
	if r := in.src.PushBuffer(buf); r != gst.FlowOK {
		return fmt.Errorf("push: %v", r)
	}
	return nil
}

func (m *gstMixer) RemoveInput(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.removeLocked(id)
}

// removeLocked detaches an input from the running pipeline. The queue's src pad is blocked
// with an idle probe before unlinking, so no buffer is in flight to the compositor.
func (m *gstMixer) removeLocked(id string) {
	in := m.inputs[id]
	if in == nil {
		return
	}
	delete(m.inputs, id)
	m.order = slices.DeleteFunc(m.order, func(s string) bool { return s == id })
	m.relayoutLocked()

	queueSrc := in.elems[len(in.elems)-1].GetStaticPad("src")
	comp, pipeline := m.comp, m.pipeline
	queueSrc.AddProbe(gst.PadProbeTypeIdle, func(pad *gst.Pad, _ *gst.PadProbeInfo) gst.PadProbeReturn {
		pad.Unlink(in.pad)
		comp.ReleaseRequestPad(in.pad)
		// State changes cannot run on a streaming thread.
		go func() {
			for _, e := range in.elems {
				_ = e.SetState(gst.StateNull)
			}
			_ = pipeline.RemoveMany(in.elems...)
		}()
		return gst.PadProbeRemove
	})
	m.log.Debugw("video mixer input removed", "id", id)
}

func (m *gstMixer) relayoutLocked() {
	rects := gridLayout(len(m.order), m.conf.Width, m.conf.Height)
	for i, id := range m.order {
		r, pad := rects[i], m.inputs[id].pad
		_ = pad.SetProperty("xpos", r.X)
		_ = pad.SetProperty("ypos", r.Y)
		_ = pad.SetProperty("width", r.W)
		_ = pad.SetProperty("height", r.H)
		_ = pad.SetProperty("zorder", uint(i+1))
	}
}

// gstGroup is one encoder branch: tee ! queue ! videoscale ! caps ! encoder ! caps ! h264parse ! caps ! appsink.
type gstGroup struct {
	m       *gstMixer
	spec    OutputSpec
	encoder string
	elems   []*gst.Element
	teePad  *gst.Pad
	enc     *gst.Element

	mu      sync.Mutex
	subs    map[uint64]func(*rtp.Packet)
	pk      *h264Packetizer
	pkts    []*rtp.Packet
	lastKF  time.Time
	nextSub atomic.Uint64
	frames  atomic.Uint64
}

func (m *gstMixer) AddOutput(spec OutputSpec, onPacket func(*rtp.Packet)) (Output, error) {
	spec = spec.normalize(m.conf)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, errors.New("mixer closed")
	}
	g := m.groups[spec]
	if g == nil {
		var err error
		g, err = m.newGroupLocked(spec)
		if err != nil {
			return nil, err
		}
		m.groups[spec] = g
	}
	id := g.nextSub.Add(1)
	g.mu.Lock()
	g.subs[id] = onPacket
	g.mu.Unlock()
	// The new subscriber can only start decoding at a keyframe.
	g.forceKeyframe(true)
	return &gstOutput{g: g, id: id}, nil
}

func (m *gstMixer) newGroupLocked(spec OutputSpec) (*gstGroup, error) {
	encName := pickEncoder(m.conf.HWAccel, spec.PacketizationMode)
	if encName == "" {
		return nil, errors.New("no H.264 encoder available")
	}
	els, err := newElements("queue", "videoscale", "videoconvert", encName, "h264parse", "appsink")
	if err != nil {
		return nil, err
	}
	queue, scale, convert, enc, parse, sinkEl := els[0], els[1], els[2], els[3], els[4], els[5]
	queue.SetArg("leaky", "downstream")
	_ = queue.SetProperty("max-size-buffers", uint(2))
	scaleCaps, err := capsFilter(fmt.Sprintf("video/x-raw,format=I420,width=%d,height=%d", spec.Width, spec.Height))
	if err != nil {
		return nil, err
	}
	gop := uint(m.conf.FPS * 10) // keyframes are mostly on demand; a long GOP saves bits
	switch encName {
	case "x264enc":
		enc.SetArg("speed-preset", "ultrafast")
		enc.SetArg("tune", "zerolatency")
		_ = enc.SetProperty("bitrate", uint(spec.BitrateKbps))
		_ = enc.SetProperty("key-int-max", gop)
		_ = enc.SetProperty("bframes", uint(0))
		_ = enc.SetProperty("threads", uint(2))
		if spec.PacketizationMode == 0 {
			// Single NAL unit mode: every slice must fit one RTP packet.
			_ = enc.SetProperty("option-string", fmt.Sprintf("slice-max-size=%d", rtpMTU-100))
		}
	case "openh264enc":
		_ = enc.SetProperty("bitrate", uint(spec.BitrateKbps*1000))
		_ = enc.SetProperty("gop-size", gop)
	case "vah264enc":
		_ = enc.SetProperty("bitrate", uint(spec.BitrateKbps))
		_ = enc.SetProperty("key-int-max", gop)
		enc.SetArg("rate-control", "cbr")
	case "nvh264enc":
		_ = enc.SetProperty("bitrate", uint(spec.BitrateKbps))
		_ = enc.SetProperty("gop-size", int(gop))
		_ = enc.SetProperty("zerolatency", true)
		enc.SetArg("preset", "low-latency-hq")
	}
	encCaps, err := capsFilter("video/x-h264,profile=constrained-baseline")
	if err != nil {
		return nil, err
	}
	_ = parse.SetProperty("config-interval", -1) // SPS/PPS before every IDR
	auCaps, err := capsFilter("video/x-h264,stream-format=byte-stream,alignment=au")
	if err != nil {
		return nil, err
	}
	sink := app.SinkFromElement(sinkEl)
	_ = sink.SetProperty("sync", false)
	_ = sink.SetProperty("max-buffers", uint(4))
	_ = sink.SetProperty("drop", true)

	g := &gstGroup{
		m:       m,
		spec:    spec,
		encoder: encName,
		enc:     enc,
		subs:    make(map[uint64]func(*rtp.Packet)),
		pk:      newH264Packetizer(spec.PacketizationMode),
	}
	sink.SetCallbacks(&app.SinkCallbacks{NewSampleFunc: g.onSample})

	chain := []*gst.Element{queue, scale, convert, scaleCaps, enc, encCaps, parse, auCaps, sinkEl}
	g.elems = chain
	if err := m.pipeline.AddMany(chain...); err != nil {
		return nil, err
	}
	if err := gst.ElementLinkMany(chain...); err != nil {
		_ = m.pipeline.RemoveMany(chain...)
		return nil, err
	}
	g.teePad = m.tee.GetRequestPad("src_%u")
	if g.teePad == nil {
		_ = m.pipeline.RemoveMany(chain...)
		return nil, errors.New("cannot get tee pad")
	}
	if r := g.teePad.Link(queue.GetStaticPad("sink")); r != gst.PadLinkOK {
		m.tee.ReleaseRequestPad(g.teePad)
		_ = m.pipeline.RemoveMany(chain...)
		return nil, fmt.Errorf("cannot link output group: %v", r)
	}
	for _, e := range chain {
		e.SyncStateWithParent()
	}
	m.log.Infow("video mixer encoder started", "spec", spec.String(), "encoder", encName)
	return g, nil
}

func (g *gstGroup) onSample(sink *app.Sink) gst.FlowReturn {
	sample := sink.PullSample()
	if sample == nil {
		return gst.FlowEOS
	}
	buf := sample.GetBuffer()
	if buf == nil {
		return gst.FlowOK
	}
	pts := time.Duration(buf.PresentationTimestamp())
	mapped := buf.Map(gst.MapRead)
	if mapped == nil {
		return gst.FlowOK
	}
	data := mapped.Bytes()

	g.mu.Lock()
	g.pkts = g.pk.packetize(data, pts, g.pkts)
	subs := make([]func(*rtp.Packet), 0, len(g.subs))
	for _, fn := range g.subs {
		subs = append(subs, fn)
	}
	pkts := g.pkts
	for _, p := range pkts {
		for _, fn := range subs {
			fn(p)
		}
	}
	g.mu.Unlock()
	buf.Unmap()
	g.frames.Add(1)
	return gst.FlowOK
}

// forceKeyframe asks the encoder for an IDR with SPS/PPS, at most once per KeyframeMinInterval
// unless force is set (a new subscriber always needs one).
func (g *gstGroup) forceKeyframe(force bool) {
	g.mu.Lock()
	now := time.Now()
	if !force && now.Sub(g.lastKF) < g.m.conf.KeyframeMinInterval {
		g.mu.Unlock()
		return
	}
	g.lastKF = now
	g.mu.Unlock()
	// Upstream GstForceKeyUnit event (gst_video_event_new_upstream_force_key_unit); its fields are optional.
	s := gst.NewStructure("GstForceKeyUnit")
	_ = s.SetValue("all-headers", true)
	ev := gst.NewCustomEvent(gst.EventTypeCustomUpstream, s)
	if pad := g.enc.GetStaticPad("src"); pad != nil {
		pad.SendEvent(ev)
	}
}

// removeSub drops a subscriber; the last one stops the group's encoder.
func (g *gstGroup) removeSub(id uint64) {
	m := g.m
	m.mu.Lock()
	defer m.mu.Unlock()
	g.mu.Lock()
	delete(g.subs, id)
	empty := len(g.subs) == 0
	g.mu.Unlock()
	if !empty || m.closed || m.groups[g.spec] != g {
		return
	}
	delete(m.groups, g.spec)
	tee, pipeline, teePad := m.tee, m.pipeline, g.teePad
	teePad.AddProbe(gst.PadProbeTypeIdle, func(pad *gst.Pad, _ *gst.PadProbeInfo) gst.PadProbeReturn {
		if peer := pad.GetPeer(); peer != nil {
			pad.Unlink(peer)
		}
		tee.ReleaseRequestPad(pad)
		go func() {
			for _, e := range g.elems {
				_ = e.SetState(gst.StateNull)
			}
			_ = pipeline.RemoveMany(g.elems...)
		}()
		return gst.PadProbeRemove
	})
	m.log.Infow("video mixer encoder stopped", "spec", g.spec.String(), "frames", g.frames.Load())
}

type gstOutput struct {
	g    *gstGroup
	id   uint64
	once sync.Once
}

func (o *gstOutput) Spec() OutputSpec { return o.g.spec }
func (o *gstOutput) RequestKeyframe() { o.g.forceKeyframe(false) }
func (o *gstOutput) Close()           { o.once.Do(func() { o.g.removeSub(o.id) }) }

func (m *gstMixer) Stats() Stats {
	m.mu.Lock()
	defer m.mu.Unlock()
	st := Stats{Inputs: len(m.inputs), Groups: len(m.groups)}
	for _, g := range m.groups {
		g.mu.Lock()
		st.Outputs += len(g.subs)
		g.mu.Unlock()
	}
	return st
}

func (m *gstMixer) Close() {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.closed = true
	m.mu.Unlock()
	_ = m.pipeline.SetState(gst.StateNull)
	<-m.busDone
}
