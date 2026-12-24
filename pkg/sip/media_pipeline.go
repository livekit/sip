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
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"unicode/utf8"

	msdk "github.com/livekit/media-sdk"
	"github.com/livekit/media-sdk/dtmf"
	"github.com/livekit/media-sdk/mixer"
	"github.com/livekit/media-sdk/rtp"
	"github.com/livekit/media-sdk/sdp"
	"github.com/livekit/media-sdk/srtp"
	"github.com/livekit/protocol/logger"
	"github.com/livekit/sip/pkg/stats"
)

type MediaPortPipelineConfig struct {
	log       logger.Logger
	opts      *MediaOptions
	mon       *stats.CallMonitor
	stats     *PortStats
	onNewSSRC func() bool
	onPacket  func()
}

func NewMediaPortPipeline(
	conf *MediaPortPipelineConfig,
	mc *sdp.MediaConfig,
	port *udpConn,
	audioToRoom msdk.PCM16Writer,
	dtmfToRoom msdk.WriteCloser[string],
	incomingSampleRate int,
) (*mediaPortPipeline, error) {
	p := &mediaPortPipeline{
		conf: conf,
	}
	err := p.init(mc, port, audioToRoom, dtmfToRoom, incomingSampleRate)
	if err != nil {
		p.Close()
		return nil, err
	}
	return p, nil
}

// A data structure owning the implementation of everything between a udpConn and two output Switches
// Has two directions, with both audio and optionally DTMF for each.
// Constructed once per negotiation, possibly N times in the lifetime of udpConn/Switch anchors.
type mediaPortPipeline struct {
	conf *MediaPortPipelineConfig // Expected to be owned by caller, not managed

	// Owned by pipeline
	ctx       context.Context
	cancel    context.CancelFunc
	sess      rtp.Session
	out       rtp.WriteStream // RTP writer of sess, kept across reconfigure
	rtpLoopWG sync.WaitGroup
	// gen counts the handler sets. A reader that stopped decoding on errors
	// starts again when it changes.
	gen atomic.Uint64
	// hmu stops the read loops while reconfigure replaces the handlers.
	hmu           sync.RWMutex
	muxToRoom     atomic.Pointer[rtp.HandlerCloser]
	dtmfMixer     *mixer.Mixer
	audioToRoom   rtp.HandlerCloser
	dtmfToRoom    rtp.HandlerCloser
	dtmfHandler   msdk.WriteCloser[string] // Reference, not closed
	audioToPort   msdk.PCM16Writer         // post-mixer chain towards port
	mixerToPort   msdk.PCM16Writer         // Reference, not closed
	dtmfToPort    msdk.WriteCloser[string]
	lastDTMFEvent atomic.Uint64 // composite (timestamp, event code) of last DTMF packet seen
}

// Returns insulated (nopCloser) connectors, preventing anchor close from closing pipeline.
func (p *mediaPortPipeline) GetConnectors() (msdk.PCM16Writer, msdk.WriteCloser[string]) {
	if p.audioToPort == nil {
		return nil, nil
	}
	if p.dtmfToPort == nil {
		return msdk.NopCloser(p.mixerToPort), nil
	}
	return msdk.NopCloser(p.mixerToPort), msdk.NopCloser(p.dtmfToPort)
}

// Build pipeline between a udpConn and two output Switches.
// Requires fields to be set:
// - log
// - opts
// - mon
// - stats
// - onNewSSRC
// - onPacket
func (p *mediaPortPipeline) init(
	mc *sdp.MediaConfig,
	port *udpConn,
	audioToRoom msdk.PCM16Writer,
	dtmfToRoom msdk.WriteCloser[string],
	incomingSampleRate int,
) error {
	p.ctx, p.cancel = context.WithCancel(context.Background())

	var crypto string
	if mc.Crypto != nil {
		crypto = mc.Crypto.Profile.String()
	}
	var dtmfInfo sdp.CodecInfo
	if d := mc.Audio.DTMF; d != nil {
		dtmfInfo = *d
	}
	p.conf.log.Infow("using codecs",
		"audio-codec", mc.Audio.Info.SDPFullName(), "audio-rtp", mc.Audio.Type,
		"audio-codec-params", mc.Audio.Info.Params,
		"dtmf-codec", dtmfInfo.Info.SDPFullName(), "dtmf-rtp", dtmfInfo.Type,
		"srtp", crypto,
	)

	port.SetDst(mc.Remote)
	if p.conf.opts.IgnoreLocalAddrInSDP && mc.Remote.Addr().IsPrivate() {
		port.SetSymmetric(true) // Already initialized with opts, turn on for edge case
	}
	p.lastDTMFEvent.Store(math.MaxUint64)

	var err error
	if mc.Crypto != nil {
		p.sess, err = srtp.NewSession(p.conf.log, port, mc.Crypto)
	} else {
		p.sess = rtp.NewSession(p.conf.log, port)
	}
	if err != nil {
		return fmt.Errorf("failed to setup pipeline session: %w", err)
	}

	p.rtpLoopWG.Go(p.rtpLoop)
	p.out, err = p.sess.OpenWriteStream()
	if err != nil {
		return fmt.Errorf("failed to open write stream: %w", err)
	}
	return p.setupMedia(mc, audioToRoom, dtmfToRoom, incomingSampleRate)
}

func (p *mediaPortPipeline) setupMedia(mc *sdp.MediaConfig, audioToRoom msdk.PCM16Writer, dtmfToRoom msdk.WriteCloser[string], incomingSampleRate int) error {
	if err := p.setupInput(mc, audioToRoom, dtmfToRoom); err != nil {
		return fmt.Errorf("failed to setup pipeline input: %w", err)
	}
	if err := p.setupOutput(mc, incomingSampleRate); err != nil {
		return fmt.Errorf("failed to setup pipeline output: %w", err)
	}
	return nil
}

// reconfigure replaces the codec and DTMF handlers for a new media config and
// keeps the RTP session. A new SRTP session starts with a rollover counter of
// 0, so it cannot authenticate a peer stream that continues after its sequence
// number wrapped. Use it only if the SRTP keys do not change.
func (p *mediaPortPipeline) reconfigure(mc *sdp.MediaConfig, audioToRoom msdk.PCM16Writer, dtmfToRoom msdk.WriteCloser[string], incomingSampleRate int) error {
	p.cancel() // stop active DTMF digit send
	p.hmu.Lock()
	defer p.hmu.Unlock()
	err := p.closeMedia()
	p.ctx, p.cancel = context.WithCancel(context.Background())
	p.lastDTMFEvent.Store(math.MaxUint64)
	p.gen.Add(1)
	return errors.Join(err, p.setupMedia(mc, audioToRoom, dtmfToRoom, incomingSampleRate))
}

// Construct the Audio and optionally DTMF pipeline from SIP RTP to LK PCM, in reverse order.
func (p *mediaPortPipeline) setupInput(mc *sdp.MediaConfig, audioToRoom msdk.PCM16Writer, dtmfToRoom msdk.WriteCloser[string]) error {
	var err error
	var inboundLatencyEntry atomic.Int64
	sink := msdk.NopCloser(audioToRoom) // Prevent pipeline close from closing room
	sink = newLatencyPCMExit(sink, &inboundLatencyEntry, &p.conf.stats.LatencyInE2E)
	codecInfo := mc.Audio.Info
	sink = msdk.ResampleWriter(sink, codecInfo.SampleRate)
	sink = newMediaWriterCount(sink, &p.conf.stats.AudioInFrames, &p.conf.stats.AudioInSamples)

	if p.conf.opts.LogSignalChanges {
		l, err := NewSignalLogger(p.conf.log, "input", sink)
		if err != nil {
			sink.Close()
			return err
		}
		sink = l
	}

	audioHandler, err := rtp.DecodePCMWithCodec(sink, mc.Audio.Codec, mc.Audio.Info.CodecConfig, mc.Audio.Type)
	if err != nil {
		sink.Close()
		return err
	}

	// SilenceFiller injects silence after decoding, but it needs access to RTP headers
	// And these are only available before decoding, hence it wraps both audioHandler & sink
	audioHandler = newSilenceFiller(audioHandler, sink, codecInfo.RTPClockRate, codecInfo.SampleRate, p.conf.log)

	audioHandler = NewSerializedRTPHandler(audioHandler) // SilenceFiller/Codecs are not thread-safe

	mux := rtp.NewMux(nil)
	mux.SetDefault(newRTPStatsHandler(p.conf.mon, "", nil))

	audioType := newRTPHandlerCount(
		newRTPStatsHandler(p.conf.mon, codecInfo.SDPFullName(), audioHandler),
		&p.conf.stats.AudioPackets, &p.conf.stats.AudioBytes,
	)
	p.audioToRoom = audioType
	mux.Register(mc.Audio.Type, audioType)

	if d := mc.Audio.DTMF; d != nil && d.Type != 0 {
		name := d.Info.SDPFullName()
		p.dtmfHandler = dtmfToRoom // Close doesn't propagate through rtp.HandlerFunc
		dtmfType := newRTPHandlerCount(
			newRTPStatsHandler(p.conf.mon, name, rtp.HandlerFunc(p.handleEventRTP)),
			&p.conf.stats.DTMFPackets, &p.conf.stats.DTMFBytes,
		)
		p.dtmfToRoom = dtmfType
		mux.Register(d.Type, dtmfType)
	}

	hnd := rtp.NewNopCloser(mux)
	if p.conf.opts.EnableJitterBuffer {
		// Renegotiation rebuilds the pipeline against the same stats, so a later
		// buffer must add to the call totals rather than replace them.
		hnd = rtp.HandleJitter(hnd, newJitterOptions(jitterStatsTargets{
			Lost:             &p.conf.stats.JitterBufferPacketsLost,
			Dropped:          &p.conf.stats.JitterBufferPacketsDropped,
			SSRCSwitches:     &p.conf.stats.JitterBufferSSRCSwitches,
			Reordered:        &p.conf.stats.JitterBufferPacketsReordered,
			SequenceRestarts: &p.conf.stats.JitterBufferSequenceRestarts,
			Stray:            &p.conf.stats.JitterBufferPacketsStray,
			Duplicate:        &p.conf.stats.JitterBufferPacketsDuplicate,
		})...)
	}
	// Stream stats go before the jitter buffer, so they see the network arrival
	// order and timing, not the buffer's reordered and paced output.
	hnd = newRTPStreamStats(hnd, &p.conf.stats.MuxStats)
	hnd = newLatencyRTPEntry(hnd, &inboundLatencyEntry)

	p.muxToRoom.Store(&hnd)
	return nil
}

// Processes an incoming telephony-event packet, turns into SipDTMF, and forwards it.
func (p *mediaPortPipeline) handleEventRTP(h *rtp.Header, payload []byte) error {
	ev, err := dtmf.Decode(payload)
	if err != nil {
		return nil
	}
	// RFC 4733 requires all packets of a given digit to share identical timestamps.
	// Some SIP devices or carriers may reuse the timestamp of the previous digit
	// for the next one, so we combine timestamp and event code for deduplication.
	// The marker bit could be used instead, but it is prone to occasional loss.
	eventID := uint64(h.Timestamp)<<8 | uint64(ev.Code)
	if eventID == p.lastDTMFEvent.Load() {
		return nil
	}
	p.lastDTMFEvent.Store(eventID)
	return p.dtmfHandler.WriteSample(string(ev.Digit))
}

// Construct the Audio and optionally DTMF pipeline from LK PCM to SIP RTP
// Returns the insulated (nopCloser) connectors, and an error.
func (p *mediaPortPipeline) setupOutput(mc *sdp.MediaConfig, incomingSampleRate int) error {
	var w rtp.Writer = p.out

	var dtmfInfo sdp.CodecInfo
	if d := mc.Audio.DTMF; d != nil {
		dtmfInfo = *d
	}

	// Latency measurement: shared timestamp between entry (PCM writer) and exit (RTP writer).
	var outboundLatencyEntry atomic.Int64

	codecInfo := mc.Audio.Info
	w = newLatencyRTPExit(w, &outboundLatencyEntry, &p.conf.stats.LatencyOut)
	w = newRTPStatsWriter(p.conf.mon, mc.Audio.Type, dtmfInfo.Type, codecInfo.SDPFullName(), dtmf.SDPNameOnly, w)
	s := rtp.NewSeqWriter(w, codecInfo.RTPClockRate)
	audioOutRTP := s.NewStream(mc.Audio.Type, codecInfo.RTPClockRate)

	audioOut, err := rtp.EncodePCMWithCodec(audioOutRTP, mc.Audio.Codec, mc.Audio.Info.CodecConfig)
	if err != nil {
		return err
	}

	audioOut = newMediaWriterCount(audioOut, &p.conf.stats.AudioOutFrames, &p.conf.stats.AudioOutSamples)

	if p.conf.opts.LogSignalChanges {
		l, err := NewSignalLogger(p.conf.log, "mixed", audioOut)
		if err != nil {
			audioOut.Close() // need to close since it's not linked to the port yet
			return err
		}
		audioOut = l
	}

	audioOut = msdk.ResampleWriter(audioOut, incomingSampleRate)

	audioOut = newLatencyPCMEntry(audioOut, &outboundLatencyEntry)

	p.audioToPort = audioOut
	p.mixerToPort = audioOut

	if dtmfInfo.Type != 0 {
		var audioSwitch *msdk.WriteCloserSwitch[msdk.PCM16Sample]
		dropAudioDuringDTMF := p.conf.opts.DropAudioDuringDTMF
		if dtmfInfo.Info.RTPClockRate != codecInfo.RTPClockRate {
			// Asterisk releases older than ~Oct 2024 don't support >8kHz dtmf,
			// AND have bug(s) when receiving audio during DTMF. It is what it is.
			// Mismatching clock rates are a fingerprint of releases - Force audio drop during DTMF.
			dropAudioDuringDTMF = true
			p.conf.log.Infow("dropping audio during DTMF due to clock rate mismatch",
				"audio-clock-rate", codecInfo.RTPClockRate, "dtmf-clock-rate", dtmfInfo.Info.RTPClockRate)
		}
		if dropAudioDuringDTMF {
			audioSwitch = msdk.NewWriteCloserSwitch[msdk.PCM16Sample](p.mixerToPort.SampleRate())
			_ = audioSwitch.Swap(p.mixerToPort) // just created, always returns nil
			p.mixerToPort = audioSwitch
		}

		var dtmfAudio msdk.PCM16Writer = nil
		if p.conf.opts.DTMFAudio && !dropAudioDuringDTMF {
			// Add separate mixer for DTMF audio.
			// TODO: optimize, if we'll ever need this code path
			mix, err := mixer.NewMixer(p.mixerToPort, rtp.DefFrameDur, 1, mixer.WithOutputChannel())
			if err != nil {
				return err
			}
			p.mixerToPort = mix.NewInput()
			dtmfAudio = mix.NewInput()
			p.dtmfMixer = mix
		}

		p.dtmfToPort = &dtmfOutWriter{
			log:         p.conf.log,
			pcmRate:     dtmfInfo.Info.SampleRate,
			ctx:         p.ctx,
			dtmfEvents:  s.NewManualStream(dtmfInfo.Type),
			dtmfAudio:   dtmfAudio,
			audioSwitch: audioSwitch,
		}
	}
	return nil
}

func (p *mediaPortPipeline) rtpLoop() {
	// Need a loop to process all incoming packets.
	for {
		r, ssrc, err := p.sess.AcceptStream()
		if err != nil {
			if !errors.Is(err, io.EOF) && !errors.Is(err, os.ErrDeadlineExceeded) && !strings.Contains(err.Error(), "closed") {
				p.conf.log.Errorw("cannot accept RTP stream", err)
			}
			return
		}
		p.conf.stats.Streams.Add(1)
		if p.conf.onNewSSRC != nil {
			p.conf.onNewSSRC()
		}
		log := p.conf.log.WithValues("ssrc", ssrc)
		log.Debugw("accepting RTP stream")
		p.rtpLoopWG.Go(func() { p.rtpReadLoop(log, r) })
	}
}

func (p *mediaPortPipeline) rtpReadLoop(log logger.Logger, r rtp.ReadStream) {
	const maxErrors = 50 // 1 sec, given 20 ms frames
	buf := make([]byte, rtp.MTUSize+1)
	overflow := false
	var (
		h        rtp.Header
		errorCnt int
		failed   bool   // too many errors: read and drop packets
		failGen  uint64 // handler set that failed
	)
	for {
		h = rtp.Header{}
		n, err := r.ReadRTP(&h, buf)
		if err == io.EOF {
			return
		} else if err != nil {
			log.Errorw("read RTP failed", err)
			return
		}
		if p.conf.onPacket != nil {
			p.conf.onPacket()
		}
		p.conf.stats.Packets.Add(1)
		if failed {
			// The session keeps the stream of this SSRC, so no other reader
			// can take it. Stay on it for a new handler set.
			if p.gen.Load() == failGen {
				p.conf.stats.IgnoredPackets.Add(1)
				continue
			}
			failed, errorCnt = false, 0
		}
		if n > rtp.MTUSize {
			if !overflow {
				overflow = true
				log.Errorw("RTP packet is larger than MTU limit", nil, "payloadSize", n)
			}
			p.conf.stats.IgnoredPackets.Add(1)
			continue // ignore partial messages
		}

		p.hmu.RLock()
		ptr := p.muxToRoom.Load()
		if ptr == nil || *ptr == nil {
			p.hmu.RUnlock()
			p.conf.stats.IgnoredPackets.Add(1)
			continue
		}
		hnd := *ptr
		payload := buf[:n]
		if p.conf.opts.EnableJitterBuffer {
			// The jitter buffer can hold the packet after HandleRTP returns,
			// and the next read overwrites buf. Give the packet its own copy.
			payload = bytes.Clone(payload)
		}
		err = hnd.HandleRTP(&h, payload)
		p.hmu.RUnlock()
		if err != nil {
			log := log.WithValues(
				"payloadSize", n,
				"rtpHeader", h,
				"pipeline", hnd.String(),
				"errorCount", errorCnt,
			)
			log.Debugw("handle RTP failed", "error", err)
			errorCnt++
			p.conf.stats.FailedPackets.Add(1)
			if errorCnt >= maxErrors {
				log.Errorw("dropping RTP stream due to persisted errors", err)
				failed, failGen = true, p.gen.Load()
			}
			continue
		}
		p.conf.stats.InputPackets.Add(1)
		errorCnt = 0
	}
}

func (p *mediaPortPipeline) Close() error {
	if p.cancel != nil {
		p.cancel() // stop active DTMF digit send
	}
	var errs []error
	if p.sess != nil {
		errs = append(errs, p.sess.Close())
		p.rtpLoopWG.Wait()
	}
	errs = append(errs, p.closeMedia())
	return errors.Join(errs...)
}

// closeMedia closes the codec and DTMF handlers of both directions. The RTP
// session stays open.
func (p *mediaPortPipeline) closeMedia() error {
	var errs []error
	if closer := p.muxToRoom.Swap(nil); closer != nil {
		(*closer).Close() // Doesn't propagate onwards
	}
	if p.audioToRoom != nil {
		p.audioToRoom.Close()
	}
	if p.dtmfToRoom != nil {
		p.dtmfToRoom.Close()
	}
	if p.dtmfMixer != nil {
		p.dtmfMixer.Stop()
	}
	if p.audioToPort != nil {
		errs = append(errs, p.audioToPort.Close())
	}
	if p.dtmfToPort != nil {
		errs = append(errs, p.dtmfToPort.Close())
	}
	p.audioToRoom, p.dtmfToRoom, p.dtmfHandler = nil, nil, nil
	p.dtmfMixer, p.audioToPort, p.mixerToPort, p.dtmfToPort = nil, nil, nil, nil
	return errors.Join(errs...)
}

func NewSerializedRTPHandler(w rtp.HandlerCloser) rtp.HandlerCloser {
	return &serializedRTPHandler{w: w}
}

type serializedRTPHandler struct {
	mu sync.Mutex
	w  rtp.HandlerCloser
}

func (s *serializedRTPHandler) String() string {
	return s.w.String()
}

func (s *serializedRTPHandler) HandleRTP(h *rtp.Header, payload []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.HandleRTP(h, payload)
}

func (s *serializedRTPHandler) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.w.Close()
}

// dtmfOutWriter sends SipDTMF as RFC 4733 telephone-events (optional in-band audio).
type dtmfOutWriter struct {
	log     logger.Logger
	pcmRate int

	mu          sync.Mutex
	ctx         context.Context // canceled by pipeline Close, aborts an in-flight digit train
	dtmfEvents  *rtp.Stream
	dtmfAudio   msdk.PCM16Writer
	audioSwitch *msdk.WriteCloserSwitch[msdk.PCM16Sample] // if set, audio is disconnected while digits are sent
}

func (w *dtmfOutWriter) String() string {
	return fmt.Sprintf("dtmfOutWriter(dtmfAudio: %v)", w.dtmfAudio != nil)
}

func (w *dtmfOutWriter) SampleRate() int {
	return 0
}

func (w *dtmfOutWriter) Close() error {
	if w == nil || w.dtmfAudio == nil {
		return nil
	}
	return w.dtmfAudio.Close()
}

func (w *dtmfOutWriter) WriteSample(sample string) error {
	if len(sample) == 0 {
		return fmt.Errorf("empty DTMF sample")
	}
	var errs []error
	for i, digit := range sample {
		if digit >= utf8.RuneSelf {
			errs = append(errs, fmt.Errorf("invalid DTMF sample %q at position %d", digit, i))
			continue
		}
		if digit == 'w' || digit == 'W' { // Supported pause
			continue
		}
		if _, tones := dtmf.Tone(byte(digit)); len(tones) == 0 {
			errs = append(errs, fmt.Errorf("invalid DTMF sample %q at position %d", digit, i))
		}
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.audioSwitch != nil {
		prevWriter := w.audioSwitch.Swap(nil)
		defer func() {
			popped := w.audioSwitch.Swap(prevWriter)
			if popped != nil {
				panic("audioSwitch accessed outside of lock")
			}
		}()
	}
	err := dtmf.Write(w.ctx, w.dtmfAudio, w.dtmfEvents, w.pcmRate, sample)
	if err != nil {
		return err
	}
	return nil
}
