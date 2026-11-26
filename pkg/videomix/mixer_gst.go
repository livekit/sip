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
	case CodecVP9:
		if (hw == HWAccelAuto || hw == HWAccelVAAPI) && vaDevice() && elementsAvailable("vavp9dec") {
			return "vavp9dec"
		}
		return "vp9dec"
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

	mu     sync.Mutex
	inputs map[string]*gstInput
	order  []string            // input IDs in the order they were added
	views  map[string]*gstView // by excluded identity
	closed bool

	busDone chan struct{}
}

// New creates a GStreamer mixer and starts its pipeline. Views and inputs are added to the
// running pipeline; a view's picture is black until inputs are added.
func New(conf Config) (Mixer, error) {
	conf.applyDefaults()
	initGst()
	m := &gstMixer{
		conf:    conf,
		log:     conf.Log.WithComponent("videomix"),
		inputs:  make(map[string]*gstInput),
		views:   make(map[string]*gstView),
		busDone: make(chan struct{}),
	}
	var err error
	m.pipeline, err = gst.NewPipeline("sip-videomix")
	if err != nil {
		return nil, err
	}
	if err := m.pipeline.SetState(gst.StatePlaying); err != nil {
		_ = m.pipeline.SetState(gst.StateNull)
		return nil, err
	}
	go m.watchBus()
	return m, nil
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

// detachTimeout bounds how long teardown waits for a pad to go idle before stopping elements anyway.
const detachTimeout = 2 * time.Second

// waitThen runs fn on a new goroutine once wg is done, or after detachTimeout.
// State changes cannot run on a streaming thread, so teardown always ends up here.
func waitThen(wg *sync.WaitGroup, fn func()) {
	go func() {
		done := make(chan struct{})
		go func() { wg.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(detachTimeout):
		}
		fn()
	}()
}

func (m *gstMixer) stopElements(elems []*gst.Element) {
	for _, e := range elems {
		_ = e.SetState(gst.StateNull)
	}
	_ = m.pipeline.RemoveMany(elems...)
}

// gstView is one composed picture: black background + compositor ! tee, feeding encoder groups.
// It shows every input except those owned by exclude.
type gstView struct {
	exclude string
	elems   []*gst.Element
	comp    *gst.Element
	tee     *gst.Element
	groups  map[OutputSpec]*gstGroup
}

// gstLink is one input's branch into one view: input tee ! queue ! compositor sink pad.
type gstLink struct {
	queue   *gst.Element
	teePad  *gst.Pad // request pad on the input's tee
	compPad *gst.Pad // request pad on the view's compositor
}

// gstInput is one room track, decoded once: appsrc ! rtpjitterbuffer ! depay ! [parse] ! decoder ! videoconvert ! tee,
// with one link per view.
type gstInput struct {
	id      string
	info    InputInfo
	visible bool // guarded by gstMixer.mu
	src     *app.Source
	elems   []*gst.Element
	tee     *gst.Element
	links   map[*gstView]*gstLink // guarded by gstMixer.mu

	mu  sync.Mutex
	buf []byte
}

func (m *gstMixer) newViewLocked(exclude string) (*gstView, error) {
	rawCaps := fmt.Sprintf("video/x-raw,width=%d,height=%d,framerate=%d/1", m.conf.Width, m.conf.Height, m.conf.FPS)
	// A live black background keeps the compositor producing frames when no input is shown.
	els, err := newElements("videotestsrc", "compositor", "tee")
	if err != nil {
		return nil, err
	}
	bg, comp, tee := els[0], els[1], els[2]
	bg.SetArg("pattern", "black")
	_ = bg.SetProperty("is-live", true)
	bgCaps, err := capsFilter(rawCaps)
	if err != nil {
		return nil, err
	}
	comp.SetArg("background", "black")
	outCaps, err := capsFilter(rawCaps)
	if err != nil {
		return nil, err
	}
	_ = tee.SetProperty("allow-not-linked", true)
	chain := []*gst.Element{bg, bgCaps, comp, outCaps, tee}
	if err := m.pipeline.AddMany(chain...); err != nil {
		return nil, err
	}
	if err := gst.ElementLinkMany(chain...); err != nil {
		_ = m.pipeline.RemoveMany(chain...)
		return nil, err
	}
	v := &gstView{exclude: exclude, elems: chain, comp: comp, tee: tee, groups: make(map[OutputSpec]*gstGroup)}
	// Downstream first, so the source never pushes into an element that is not running yet.
	for i := len(chain) - 1; i >= 0; i-- {
		chain[i].SyncStateWithParent()
	}
	for _, id := range m.order {
		if err := m.linkLocked(m.inputs[id], v); err != nil {
			m.log.Warnw("cannot link video input to view", err, "id", id, "exclude", exclude)
		}
	}
	m.views[exclude] = v
	m.relayoutLocked()
	m.log.Debugw("video mixer view added", "exclude", exclude)
	return v, nil
}

// removeViewLocked tears a view down once its last encoder group is gone. The inputs stay:
// each input tee pad is detached when idle, before the view's elements stop, so no input
// ever pushes into a stopped branch.
func (m *gstMixer) removeViewLocked(v *gstView) {
	if m.views[v.exclude] != v {
		return
	}
	delete(m.views, v.exclude)
	elems := slices.Clone(v.elems)
	var wg sync.WaitGroup
	for _, in := range m.inputs {
		link := in.links[v]
		if link == nil {
			continue
		}
		delete(in.links, v)
		elems = append(elems, link.queue)
		wg.Add(1)
		tee := in.tee
		link.teePad.AddProbe(gst.PadProbeTypeIdle, func(pad *gst.Pad, _ *gst.PadProbeInfo) gst.PadProbeReturn {
			if peer := pad.GetPeer(); peer != nil {
				pad.Unlink(peer)
			}
			tee.ReleaseRequestPad(pad)
			wg.Done()
			return gst.PadProbeRemove
		})
	}
	waitThen(&wg, func() { m.stopElements(elems) })
	m.log.Debugw("video mixer view removed", "exclude", v.exclude)
}

// linkLocked adds an input's branch into a view: the compositor side is linked and running
// before the input's tee starts feeding it.
func (m *gstMixer) linkLocked(in *gstInput, v *gstView) error {
	queue, err := gst.NewElement("queue")
	if err != nil {
		return err
	}
	_ = queue.SetProperty("max-size-buffers", uint(3))
	queue.SetArg("leaky", "downstream")
	if err := m.pipeline.Add(queue); err != nil {
		return err
	}
	compPad := v.comp.GetRequestPad("sink_%u")
	if compPad == nil {
		_ = m.pipeline.Remove(queue)
		return errors.New("cannot get compositor pad")
	}
	// Hidden until the layout places it; keep the source's aspect ratio inside its tile.
	_ = compPad.SetProperty("alpha", float64(0))
	compPad.SetArg("sizing-policy", "keep-aspect-ratio")
	queueSrc := queue.GetStaticPad("src")
	if r := queueSrc.Link(compPad); r != gst.PadLinkOK {
		v.comp.ReleaseRequestPad(compPad)
		_ = m.pipeline.Remove(queue)
		return fmt.Errorf("cannot link input to compositor: %v", r)
	}
	m.guardTimestamps(in.id, queueSrc)
	queue.SyncStateWithParent()
	teePad := in.tee.GetRequestPad("src_%u")
	if teePad == nil {
		queueSrc.Unlink(compPad)
		v.comp.ReleaseRequestPad(compPad)
		_ = queue.SetState(gst.StateNull)
		_ = m.pipeline.Remove(queue)
		return errors.New("cannot get input tee pad")
	}
	if r := teePad.Link(queue.GetStaticPad("sink")); r != gst.PadLinkOK {
		in.tee.ReleaseRequestPad(teePad)
		queueSrc.Unlink(compPad)
		v.comp.ReleaseRequestPad(compPad)
		_ = queue.SetState(gst.StateNull)
		_ = m.pipeline.Remove(queue)
		return fmt.Errorf("cannot link input tee: %v", r)
	}
	in.links[v] = &gstLink{queue: queue, teePad: teePad, compPad: compPad}
	return nil
}

func (m *gstMixer) AddInput(id string, info InputInfo) (Input, error) {
	dec := pickDecoder(m.conf.HWAccel, info.Codec)
	var (
		depay, encName string
		parse          []string
	)
	switch info.Codec {
	case CodecVP8:
		depay, encName = "rtpvp8depay", "VP8"
	case CodecVP9:
		depay, encName = "rtpvp9depay", "VP9"
	default:
		depay, encName = "rtph264depay", "H264"
		parse = []string{"h264parse"}
	}
	if dec == "" || !elementsAvailable(dec, depay) {
		return nil, fmt.Errorf("no decoder for %s", info.Codec)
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
	names = append(names, dec, "videoconvert", "tee")
	els, err := newElements(names...)
	if err != nil {
		return nil, err
	}
	jb := els[0]
	_ = jb.SetProperty("latency", uint(100))
	_ = jb.SetProperty("drop-on-latency", true)
	tee := els[len(els)-1]
	_ = tee.SetProperty("allow-not-linked", true)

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
	in := &gstInput{id: id, info: info, visible: true, src: src, elems: chain, tee: tee, links: make(map[*gstView]*gstLink)}
	for _, v := range m.views {
		if err := m.linkLocked(in, v); err != nil {
			m.log.Warnw("cannot link video input to view", err, "id", id, "exclude", v.exclude)
		}
	}
	for i := len(chain) - 1; i >= 0; i-- {
		chain[i].SyncStateWithParent()
	}
	m.inputs[id] = in
	m.order = append(m.order, id)
	m.relayoutLocked()
	m.log.Debugw("video mixer input added", "id", id, "owner", info.Owner, "kind", info.Kind, "codec", info.Codec, "decoder", dec)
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

func (m *gstMixer) SetInputVisible(id string, visible bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	in := m.inputs[id]
	if in == nil || in.visible == visible {
		return
	}
	in.visible = visible
	m.relayoutLocked()
	m.log.Debugw("video mixer input visibility", "id", id, "visible", visible)
}

func (m *gstMixer) RemoveInput(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.removeLocked(id)
}

// removeLocked detaches an input from the running pipeline. Each queue's src pad is unlinked
// from its compositor when idle, so no buffer is in flight to a released compositor pad.
func (m *gstMixer) removeLocked(id string) {
	in := m.inputs[id]
	if in == nil {
		return
	}
	delete(m.inputs, id)
	m.order = slices.DeleteFunc(m.order, func(s string) bool { return s == id })
	m.relayoutLocked()

	elems := slices.Clone(in.elems)
	var wg sync.WaitGroup
	for v, link := range in.links {
		elems = append(elems, link.queue)
		wg.Add(1)
		comp, compPad := v.comp, link.compPad
		link.queue.GetStaticPad("src").AddProbe(gst.PadProbeTypeIdle, func(pad *gst.Pad, _ *gst.PadProbeInfo) gst.PadProbeReturn {
			pad.Unlink(compPad)
			comp.ReleaseRequestPad(compPad)
			wg.Done()
			return gst.PadProbeRemove
		})
	}
	in.links = nil
	waitThen(&wg, func() { m.stopElements(elems) })
	m.log.Debugw("video mixer input removed", "id", id)
}

// relayoutLocked places every input in every view.
func (m *gstMixer) relayoutLocked() {
	inputs := make([]layoutInput, 0, len(m.order))
	for _, id := range m.order {
		in := m.inputs[id]
		inputs = append(inputs, layoutInput{ID: id, Owner: in.info.Owner, Kind: in.info.Kind, Visible: in.visible})
	}
	for _, v := range m.views {
		rects := viewLayout(inputs, v.exclude, m.conf.Width, m.conf.Height)
		for i, id := range m.order {
			link := m.inputs[id].links[v]
			if link == nil {
				continue
			}
			pad := link.compPad
			r, shown := rects[id]
			if !shown {
				_ = pad.SetProperty("alpha", float64(0))
				continue
			}
			_ = pad.SetProperty("xpos", r.X)
			_ = pad.SetProperty("ypos", r.Y)
			_ = pad.SetProperty("width", r.W)
			_ = pad.SetProperty("height", r.H)
			_ = pad.SetProperty("zorder", uint(i+1))
			_ = pad.SetProperty("alpha", float64(1))
		}
	}
}

// gstGroup is one encoder branch of a view: tee ! queue ! videoscale ! caps ! encoder ! caps ! h264parse ! caps ! appsink.
type gstGroup struct {
	m       *gstMixer
	view    *gstView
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

func (m *gstMixer) AddOutput(spec OutputSpec, exclude string, onPacket func(*rtp.Packet)) (Output, error) {
	spec = spec.normalize(m.conf)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, errors.New("mixer closed")
	}
	v := m.views[exclude]
	if v == nil {
		var err error
		if v, err = m.newViewLocked(exclude); err != nil {
			return nil, err
		}
	}
	g := v.groups[spec]
	if g == nil {
		var err error
		g, err = m.newGroupLocked(v, spec)
		if err != nil {
			if len(v.groups) == 0 {
				m.removeViewLocked(v)
			}
			return nil, err
		}
		v.groups[spec] = g
	}
	id := g.nextSub.Add(1)
	g.mu.Lock()
	g.subs[id] = onPacket
	g.mu.Unlock()
	// The new subscriber can only start decoding at a keyframe.
	g.forceKeyframe(true)
	return &gstOutput{g: g, id: id}, nil
}

func (m *gstMixer) newGroupLocked(v *gstView, spec OutputSpec) (*gstGroup, error) {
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
		view:    v,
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
	for i := len(chain) - 1; i >= 0; i-- {
		chain[i].SyncStateWithParent()
	}
	g.teePad = v.tee.GetRequestPad("src_%u")
	if g.teePad == nil {
		m.stopElements(chain)
		return nil, errors.New("cannot get tee pad")
	}
	if r := g.teePad.Link(queue.GetStaticPad("sink")); r != gst.PadLinkOK {
		v.tee.ReleaseRequestPad(g.teePad)
		m.stopElements(chain)
		return nil, fmt.Errorf("cannot link output group: %v", r)
	}
	m.log.Infow("video mixer encoder started", "spec", spec.String(), "encoder", encName, "exclude", v.exclude)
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

// removeSub drops a subscriber; the last one stops the group's encoder, and the view's last
// group stops the view.
func (g *gstGroup) removeSub(id uint64) {
	m, v := g.m, g.view
	m.mu.Lock()
	defer m.mu.Unlock()
	g.mu.Lock()
	delete(g.subs, id)
	empty := len(g.subs) == 0
	g.mu.Unlock()
	if !empty || m.closed || v.groups[g.spec] != g {
		return
	}
	delete(v.groups, g.spec)
	var wg sync.WaitGroup
	wg.Add(1)
	tee := v.tee
	g.teePad.AddProbe(gst.PadProbeTypeIdle, func(pad *gst.Pad, _ *gst.PadProbeInfo) gst.PadProbeReturn {
		if peer := pad.GetPeer(); peer != nil {
			pad.Unlink(peer)
		}
		tee.ReleaseRequestPad(pad)
		wg.Done()
		return gst.PadProbeRemove
	})
	waitThen(&wg, func() { m.stopElements(g.elems) })
	m.log.Infow("video mixer encoder stopped", "spec", g.spec.String(), "exclude", v.exclude, "frames", g.frames.Load())
	if len(v.groups) == 0 {
		m.removeViewLocked(v)
	}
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
	st := Stats{Inputs: len(m.inputs), Views: len(m.views)}
	for _, v := range m.views {
		st.Groups += len(v.groups)
		for _, g := range v.groups {
			g.mu.Lock()
			st.Outputs += len(g.subs)
			g.mu.Unlock()
		}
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
