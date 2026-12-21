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
	"encoding/json"
	"fmt"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	prtp "github.com/pion/rtp"

	msdk "github.com/livekit/media-sdk"

	"github.com/livekit/media-sdk/jitter"
	"github.com/livekit/media-sdk/rtp"

	"github.com/livekit/protocol/logger"
	"github.com/livekit/sip/pkg/stats"
)

var _ json.Marshaler = (*Stats)(nil)

// jitterStatsTargets are the call-level totals a jitter buffer reports into.
type jitterStatsTargets struct {
	Lost             *atomic.Uint64
	Dropped          *atomic.Uint64
	SSRCSwitches     *atomic.Uint64
	Reordered        *atomic.Uint64
	SequenceRestarts *atomic.Uint64
	Stray            *atomic.Uint64
	Duplicate        *atomic.Uint64
}

// newJitterOptions returns the options for every SIP jitter buffer. Both legs
// carry audio, where sequence-restart detection is safe.
func newJitterOptions(t jitterStatsTargets) []jitter.Option {
	return append(newJitterStatsOptions(t), jitter.WithSequenceRestartDetection())
}

// newJitterStatsOptions accumulates one buffer's counters into shared call-level
// totals.
//
// A call can build more than one buffer: the room leg creates one per subscribed
// track, and the SIP leg rebuilds its pipeline on renegotiation. Each buffer
// counts from zero, so assigning its values absolutely lets a later buffer
// overwrite the call total. Accumulate deltas instead.
//
// A buffer serializes its own callbacks under its lock, so the previous values
// need no synchronization. Separate buffers get separate closures.
func newJitterStatsOptions(t jitterStatsTargets) []jitter.Option {
	a := &jitterStatsAccumulator{targets: t}
	return []jitter.Option{
		jitter.WithPacketLossHandler(a.onPacketLoss),
		jitter.WithStatsHandler(a.onStats),
	}
}

// jitterStatsAccumulator holds one buffer's last-reported values so the shared
// totals can be advanced by the delta. One per buffer.
type jitterStatsAccumulator struct {
	targets jitterStatsTargets
	prev    jitter.BufferStats
}

// add advances a shared total by this buffer's delta. Per-buffer counters are
// monotonic, so a non-increasing report means nothing new to add.
func (a *jitterStatsAccumulator) add(dst *atomic.Uint64, cur uint64, prev *uint64) {
	if cur <= *prev {
		return
	}
	dst.Add(cur - *prev)
	*prev = cur
}

func (a *jitterStatsAccumulator) onPacketLoss(packetsLost, packetsDropped uint64) {
	a.add(a.targets.Lost, packetsLost, &a.prev.PacketsLost)
	a.add(a.targets.Dropped, packetsDropped, &a.prev.PacketsDropped)
}

func (a *jitterStatsAccumulator) onStats(st *jitter.BufferStats) {
	a.add(a.targets.SSRCSwitches, st.SSRCSwitches, &a.prev.SSRCSwitches)
	a.add(a.targets.Reordered, st.PacketsReordered, &a.prev.PacketsReordered)
	a.add(a.targets.SequenceRestarts, st.SequenceRestarts, &a.prev.SequenceRestarts)
	a.add(a.targets.Stray, st.PacketsStray, &a.prev.PacketsStray)
	a.add(a.targets.Duplicate, st.PacketsDuplicate, &a.prev.PacketsDuplicate)
}

type Stats struct {
	Port   PortStats
	Room   RoomStats
	Closed atomic.Bool
}

type StatsSnapshot struct {
	Port   PortStatsSnapshot  `json:"port"`
	Room   RoomStatsSnapshot  `json:"room"`
	Mixer  MixerStatsSnapshot `json:"mixer"`
	Closed bool               `json:"closed"`
}

type MixerStatsSnapshot struct {
	Tracks       int64  `json:"tracks"`
	TracksTotal  uint64 `json:"tracks_total"`
	Restarts     uint64 `json:"restarts"`
	TimingResets uint64 `json:"timing_resets"`

	Mixes         uint64 `json:"mixes"`
	TimedMixes    uint64 `json:"mixes_timed"`
	JumpMixes     uint64 `json:"mixes_jump"`
	ZeroMixes     uint64 `json:"mixes_zero"`
	NegativeMixes uint64 `json:"mixes_negative"`

	InputSamples        uint64 `json:"input_samples"`
	InputFrames         uint64 `json:"input_frames"`
	InputSamplesDropped uint64 `json:"input_samples_dropped"`
	InputFramesDropped  uint64 `json:"input_frames_dropped"`

	MixedSamples uint64 `json:"mixed_samples"`
	MixedFrames  uint64 `json:"mixed_frames"`

	OutputSamples uint64 `json:"output_samples"`
	OutputFrames  uint64 `json:"output_frames"`

	WriteErrors  uint64 `json:"write_errors"`
	BlockedMixes uint64 `json:"blocked_mixes"`
}

func (s *Stats) Update() {
	if s == nil {
		return
	}
	s.Port.Update()
	s.Room.Update()
}

func (s *Stats) Load() StatsSnapshot {
	p := &s.Port
	r := &s.Room
	m := &r.Mixer
	return StatsSnapshot{
		Port: p.Load(),
		Room: r.Load(),
		Mixer: MixerStatsSnapshot{
			Tracks:              m.Tracks.Load(),
			TracksTotal:         m.TracksTotal.Load(),
			Restarts:            m.Restarts.Load(),
			TimingResets:        m.TimingResets.Load(),
			Mixes:               m.Mixes.Load(),
			TimedMixes:          m.TimedMixes.Load(),
			JumpMixes:           m.JumpMixes.Load(),
			ZeroMixes:           m.ZeroMixes.Load(),
			NegativeMixes:       m.NegativeMixes.Load(),
			InputSamples:        m.InputSamples.Load(),
			InputFrames:         m.InputFrames.Load(),
			InputFramesDropped:  m.InputFramesDropped.Load(),
			InputSamplesDropped: m.InputSamplesDropped.Load(),
			MixedSamples:        m.MixedSamples.Load(),
			MixedFrames:         m.MixedFrames.Load(),
			OutputSamples:       m.OutputSamples.Load(),
			OutputFrames:        m.OutputFrames.Load(),
			WriteErrors:         m.WriteErrors.Load(),
			BlockedMixes:        m.BlockedMixes.Load(),
		},
		Closed: s.Closed.Load(),
	}
}

func (s *Stats) Log(log logger.Logger, callStart time.Time) {
	const expectedSampleRate = RoomSampleRate
	st := s.Load()
	log.Infow("call statistics",
		"stats", st,
		"durMin", int(time.Since(callStart).Minutes()),
		"sip_rx_ppm", ratePPM(st.Port.AudioRX, expectedSampleRate),
		"sip_tx_ppm", ratePPM(st.Port.AudioTX, expectedSampleRate),
		"lk_publish_ppm", ratePPM(st.Room.PublishTX, expectedSampleRate),
		"expected_pcm_hz", expectedSampleRate,
	)
}

func (s *Stats) MarshalJSON() ([]byte, error) {
	return json.Marshal(s.Load())
}

func ratePPM(rate float64, expected int) float64 {
	if expected <= 0 {
		return 0
	}
	return (rate - float64(expected)) / float64(expected) * 1_000_000
}

const (
	channels       = 1
	RoomSampleRate = 48000
)

var staticPayloadTypes = map[uint8]string{
	0:  "Auto_PCMU/8000",
	3:  "Auto_GSM/8000",
	4:  "Auto_G723/8000",
	5:  "Auto_DVI4/8000",
	6:  "Auto_DVI4/16000",
	7:  "Auto_LPC/8000",
	8:  "Auto_PCMA/8000",
	9:  "Auto_G722/8000",
	10: "Auto_L16/44100/2",
	11: "Auto_L16/44100",
	12: "Auto_QCELP/8000",
	13: "Auto_CN/8000",
	14: "Auto_MPA/90000",
	15: "Auto_G728/16000",
	16: "Auto_DVI4/11025",
	17: "Auto_DVI4/22050",
	18: "Auto_G729/8000",
	25: "Auto_CELLB/90000",
	26: "Auto_JPEG/90000",
	28: "Auto_NV/90000",
	31: "Auto_H261/90000",
	32: "Auto_MPV/90000",
	33: "Auto_MP2T/90000",
	34: "Auto_H263/90000",
}

func newRTPStatsHandler(mon *stats.CallMonitor, typ string, r rtp.Handler) *rtpStatsHandler {
	if r == nil {
		r = rtp.HandlerFunc(nil)
	}
	return &rtpStatsHandler{h: r, typ: typ, mon: mon}
}

type rtpStatsHandler struct {
	h   rtp.Handler
	typ string
	mon *stats.CallMonitor
}

func (r *rtpStatsHandler) String() string {
	return fmt.Sprintf("StatsHandler(%s) -> %s", r.typ, r.h.String())
}

func (r *rtpStatsHandler) HandleRTP(h *rtp.Header, payload []byte) error {
	if r.mon != nil {
		typ := r.typ
		if typ == "" && h.PayloadType < 96 {
			typ = staticPayloadTypes[h.PayloadType]
		}
		if typ == "" {
			typ = strconv.Itoa(int(h.PayloadType))
		}
		r.mon.RTPPacketRecv(typ)
	}
	return r.h.HandleRTP(h, payload)
}

func (r *rtpStatsHandler) Close() {
	if closer, ok := r.h.(rtp.HandlerCloser); ok {
		closer.Close()
	}
}

func newRTPStatsWriter(mon *stats.CallMonitor, audioPayloadType uint8, dtmfPayloadType uint8, audioType string, dtmfType string, w rtp.WriteStream) rtp.WriteStream {
	return &rtpStatsWriter{
		w:                w,
		audioPayloadType: audioPayloadType,
		dtmfPayloadType:  dtmfPayloadType,
		audioType:        audioType,
		dtmfType:         dtmfType,
		mon:              mon,
	}
}

type rtpStatsWriter struct {
	w                rtp.WriteStream
	audioPayloadType uint8
	dtmfPayloadType  uint8
	audioType        string
	dtmfType         string
	mon              *stats.CallMonitor
}

func (w *rtpStatsWriter) String() string {
	return fmt.Sprintf("StatsWriter(%s) -> %s", w.audioType, w.w.String())
}

func (w *rtpStatsWriter) WriteRTP(h *prtp.Header, payload []byte) (int, error) {
	if w.mon != nil {
		typ := ""
		switch h.PayloadType {
		case w.audioPayloadType:
			typ = w.audioType
		case w.dtmfPayloadType:
			typ = w.dtmfType
		}
		if typ == "" && h.PayloadType < 96 {
			typ = staticPayloadTypes[h.PayloadType]
		}
		if typ == "" {
			typ = strconv.Itoa(int(h.PayloadType))
		}
		w.mon.RTPPacketSend(typ)
	}
	return w.w.WriteRTP(h, payload)
}

func newMediaWriterCount(w msdk.PCM16Writer, frames, samples *atomic.Uint64) msdk.PCM16Writer {
	return &mediaWriterCount{
		w:       w,
		frames:  frames,
		samples: samples,
	}
}

type mediaWriterCount struct {
	w       msdk.PCM16Writer
	frames  *atomic.Uint64
	samples *atomic.Uint64
}

func (w *mediaWriterCount) String() string {
	return w.w.String()
}

func (w *mediaWriterCount) SampleRate() int {
	return w.w.SampleRate()
}

func (w *mediaWriterCount) Close() error {
	return w.w.Close()
}

func (w *mediaWriterCount) WriteSample(sample msdk.PCM16Sample) error {
	w.frames.Add(1)
	w.samples.Add(uint64(len(sample)))
	return w.w.WriteSample(sample)
}

func newRTPHandlerCount(h rtp.Handler, packets, bytes *atomic.Uint64) *rtpHandlerCount {
	return &rtpHandlerCount{
		h:       h,
		packets: packets,
		bytes:   bytes,
	}
}

type rtpHandlerCount struct {
	h       rtp.Handler
	packets *atomic.Uint64
	bytes   *atomic.Uint64
}

func (h *rtpHandlerCount) String() string {
	return h.h.String()
}

func (h *rtpHandlerCount) Close() {
	if closer, ok := h.h.(rtp.HandlerCloser); ok {
		closer.Close()
	}
}

func (h *rtpHandlerCount) HandleRTP(hdr *prtp.Header, payload []byte) error {
	h.packets.Add(1)
	h.bytes.Add(uint64(len(payload)))
	return h.h.HandleRTP(hdr, payload)
}

const maxPositiveSeqDiff = int16(30 * rtp.DefFramesPerSec)
const maxNegativeSeqDiff = int16(-5 * rtp.DefFramesPerSec)
const rapidPacketThreshold = int64(float64(1000/rtp.DefFramesPerSec) * 0.5)
const delayedPacketThreshold = int64(float64(1000/rtp.DefFramesPerSec) * 1.5)

func Diff16(cur, prev uint16) int16 {
	return int16(cur - prev)
}

type rtpCountingStats struct {
	packets        atomic.Uint64
	bytes          atomic.Uint64
	resets         atomic.Uint64
	gaps           atomic.Uint64
	gapsSum        atomic.Uint64
	late           atomic.Uint64
	lateSum        atomic.Uint64
	delayedPackets atomic.Uint64
	delayedSum     atomic.Uint64 // total duration of delayed packets in milliseconds
	rapidPackets   atomic.Uint64 // Number of packets that arrived in less than half the expected duration
	expected       atomic.Uint64 // packets expected from each source's sequence numbers (RFC 3550 A.3)
	reordered      atomic.Uint64 // packets that arrived behind their source's highest sequence number
	jitterUs       atomic.Uint64 // RFC 3550 interarrival jitter of the audio source heard last, in microseconds
	jitterMaxUs    atomic.Uint64 // highest jitter of any audio source, in microseconds
	firstPacket    atomic.Int64  // arrival of the first packet, Unix milliseconds
	lastPacket     atomic.Int64  // arrival of the latest packet, Unix milliseconds
}

// lost is the number of packets expected from the sequence numbers that never arrived. Late packets count as
// received, duplicates can make it negative; it is never below 0.
func (s *rtpCountingStats) lost() uint64 {
	exp, got := s.expected.Load(), s.packets.Load()
	if got >= exp {
		return 0
	}
	return exp - got
}

// duration is the time between the first and the latest packet.
func (s *rtpCountingStats) duration() time.Duration {
	first, last := s.firstPacket.Load(), s.lastPacket.Load()
	if first == 0 || last < first {
		return 0
	}
	return time.Duration(last-first) * time.Millisecond
}

func newRTPStreamStats(h rtp.Handler, stats *rtpCountingStats) *rtpStreamStats {
	if stats == nil {
		stats = &rtpCountingStats{}
	}
	return &rtpStreamStats{
		h:     h,
		stats: stats,
		now:   time.Now,
		srcs:  make(map[uint32]*rtpSource),
	}
}

// withJitter makes the stream compute the RFC 3550 interarrival jitter of the packets of payload type typ, whose
// RTP clock runs at clockRate Hz. Other payload types (telephone-event) are left out: their timestamps mark the
// start of an event, not the sampling instant.
func (h *rtpStreamStats) withJitter(typ uint8, clockRate int) *rtpStreamStats {
	if clockRate > 0 {
		h.jitterType = typ
		h.clockRate = float64(clockRate)
	}
	return h
}

type rtpStreamStats struct {
	packets    atomic.Uint64 // per rtpStreamStats, where rtpStreamStats.stats.packets may not be exclusive to this stream
	lastSeq    atomic.Uint64
	lastPacket atomic.Int64
	h          rtp.Handler
	stats      *rtpCountingStats
	now        func() time.Time

	jitterType uint8
	clockRate  float64 // 0: no jitter

	mu   sync.Mutex
	srcs map[uint32]*rtpSource // by SSRC
}

// maxRTPSources bounds the per-SSRC state a stream keeps; the source heard least recently makes room for a new one.
const maxRTPSources = 16

// rtpSource is the receive state of one SSRC: its highest sequence number and its jitter estimate.
type rtpSource struct {
	seen    bool
	highSeq uint16
	jit     rtpJitter
	heard   time.Time
}

// sequence adds packet seq and returns how many packets its arrival says the source sent since the highest one
// seen (RFC 3550 A.3) and whether it arrived behind that highest one. A jump beyond the restart limits starts a new
// sequence (and jitter estimate) with this packet; a duplicate of the highest packet adds nothing.
func (s *rtpSource) sequence(seq uint16) (expected uint64, reordered bool) {
	if !s.seen {
		s.seen, s.highSeq = true, seq
		return 1, false
	}
	d := Diff16(seq, s.highSeq)
	switch {
	case d > maxPositiveSeqDiff || d < maxNegativeSeqDiff:
		s.highSeq, s.jit = seq, rtpJitter{}
		return 1, false
	case d > 0:
		s.highSeq = seq
		return uint64(d), false
	case d < 0:
		return 0, true
	}
	return 0, false
}

// rtpJitter is the RFC 3550 6.4.1 interarrival jitter estimator of one source, in RTP timestamp units.
type rtpJitter struct {
	ok        bool
	arrival   time.Time
	timestamp uint32
	j         float64
}

// update adds a packet that arrived at t with RTP timestamp ts and returns the jitter in seconds.
func (j *rtpJitter) update(t time.Time, ts uint32, clockRate float64) float64 {
	if !j.ok {
		*j = rtpJitter{ok: true, arrival: t, timestamp: ts}
		return 0
	}
	// D(i,j) = (Rj - Ri) - (Sj - Si), both in timestamp units; the timestamp difference is signed so that a packet
	// that arrives out of order and the 32-bit wrap are handled.
	d := t.Sub(j.arrival).Seconds()*clockRate - float64(int32(ts-j.timestamp))
	if d < 0 {
		d = -d
	}
	j.j += (d - j.j) / 16
	j.arrival, j.timestamp = t, ts
	return j.j / clockRate
}

// source is the state of ssrc, made on its first packet; the caller holds h.mu.
func (h *rtpStreamStats) source(ssrc uint32, t time.Time) *rtpSource {
	src := h.srcs[ssrc]
	if src == nil {
		if len(h.srcs) >= maxRTPSources {
			var oldest uint32
			var at time.Time
			for id, s := range h.srcs {
				if at.IsZero() || s.heard.Before(at) {
					oldest, at = id, s.heard
				}
			}
			delete(h.srcs, oldest)
		}
		src = &rtpSource{}
		h.srcs[ssrc] = src
	}
	src.heard = t
	return src
}

// countSource updates the per-source sequence and jitter state with the packet and adds the result to the totals.
// Sources keep their own sequence numbers and timestamps, so interleaved sources are neither loss nor jitter.
func (h *rtpStreamStats) countSource(t time.Time, hdr *prtp.Header) {
	audio := h.clockRate != 0 && hdr.PayloadType == h.jitterType
	h.mu.Lock()
	src := h.source(hdr.SSRC, t)
	expected, reordered := src.sequence(hdr.SequenceNumber)
	var sec float64
	if audio {
		sec = src.jit.update(t, hdr.Timestamp, h.clockRate)
	}
	h.mu.Unlock()

	h.stats.expected.Add(expected)
	if reordered {
		h.stats.reordered.Add(1)
	}
	if !audio {
		return
	}
	us := uint64(sec * 1e6)
	h.stats.jitterUs.Store(us)
	for {
		cur := h.stats.jitterMaxUs.Load()
		if us <= cur || h.stats.jitterMaxUs.CompareAndSwap(cur, us) {
			break
		}
	}
}

func (h *rtpStreamStats) String() string {
	return h.h.String()
}

func (h *rtpStreamStats) Close() {
	if closer, ok := h.h.(rtp.HandlerCloser); ok {
		closer.Close()
	}
}

func (h *rtpStreamStats) HandleRTP(hdr *prtp.Header, payload []byte) error {
	count := h.packets.Add(1)
	h.stats.packets.Add(1)
	h.stats.bytes.Add(uint64(len(payload)))

	at := h.now()
	now := at.UnixMilli()
	h.stats.firstPacket.CompareAndSwap(0, now)
	h.stats.lastPacket.Store(now)
	h.countSource(at, hdr)
	lastSeq := uint16(h.lastSeq.Swap(uint64(hdr.SequenceNumber)))
	lastPacket := h.lastPacket.Swap(now)
	if count > 1 {
		diff := Diff16(hdr.SequenceNumber, lastSeq)
		if diff > maxPositiveSeqDiff || diff < maxNegativeSeqDiff {
			h.stats.resets.Add(1)
		} else {
			if diff < 0 {
				h.stats.late.Add(1)
				h.stats.lateSum.Add(uint64(-diff))
			} else if diff > 1 {
				h.stats.gaps.Add(1)
				h.stats.gapsSum.Add(uint64(diff))
			}
		}

		sinceLastPacket := now - lastPacket
		if sinceLastPacket < rapidPacketThreshold {
			h.stats.rapidPackets.Add(1)
		} else if sinceLastPacket > delayedPacketThreshold {
			h.stats.delayedPackets.Add(1)
			h.stats.delayedSum.Add(uint64(sinceLastPacket))
		}
	}

	return h.h.HandleRTP(hdr, payload)
}
