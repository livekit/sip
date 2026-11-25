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

package rtcp

import (
	"errors"
	"sync"
	"time"

	"github.com/pion/rtcp"
	"github.com/pion/rtp"

	"github.com/livekit/protocol/logger"
)

// KeyframeMethod is how a keyframe is requested over RTCP.
type KeyframeMethod int

const (
	// KeyframePLI is a Picture Loss Indication (RFC 4585 §6.3.1), negotiated with "a=rtcp-fb:* nack pli".
	KeyframePLI KeyframeMethod = iota
	// KeyframeFIR is a Full Intra Request (RFC 5104 §4.3.1), negotiated with "a=rtcp-fb:* ccm fir".
	KeyframeFIR
)

func (m KeyframeMethod) String() string {
	if m == KeyframeFIR {
		return "FIR"
	}
	return "PLI"
}

const (
	DefaultReportInterval      = 5 * time.Second // RFC 3550 §6.2 minimum for regular RTP/AVP
	DefaultKeyframeMinInterval = 500 * time.Millisecond
	maxReceptionReports        = 31
)

// ErrRateLimited is returned by RequestKeyframe when a request for the same source was sent too recently.
var ErrRateLimited = errors.New("rtcp: keyframe request rate limited")

// Handlers are called from the session's read loop for incoming RTCP. Any of them may be nil.
type Handlers struct {
	// OnKeyframeRequest is called on PLI or FIR from the peer for our media source.
	OnKeyframeRequest func(mediaSSRC uint32, method KeyframeMethod)
	// OnBitrateLimit is called on TMMBR; the session answers with TMMBN on its own.
	OnBitrateLimit func(mediaSSRC uint32, bps uint64)
	// OnNACK is called with the lost sequence numbers the peer asks us to retransmit.
	OnNACK func(mediaSSRC uint32, seqs []uint16)
	// OnREMB is called on a receiver estimated maximum bitrate (draft-alvestrand-rmcat-remb).
	OnREMB func(bps float32, ssrcs []uint32)
	// OnReceptionReport is called for each report block about our media sent by the peer.
	OnReceptionReport func(r rtcp.ReceptionReport)
	// OnBye is called when the peer leaves.
	OnBye func(ssrcs []uint32)
}

// Config configures an RTCP session for one media stream (m-line).
type Config struct {
	// SSRC is our media source. Reports and feedback are sent from it.
	SSRC uint32
	// CNAME is the canonical name sent in SDES (RFC 3550 §6.5.1). It should match the audio stream's CNAME
	// so the peer can sync audio and video.
	CNAME string
	// ClockRate is the RTP clock rate of the stream (90000 for video).
	ClockRate uint32
	// ReportInterval between SR/RR. Defaults to DefaultReportInterval.
	ReportInterval time.Duration
	// KeyframeMinInterval rate-limits keyframe requests per source. Defaults to DefaultKeyframeMinInterval.
	KeyframeMinInterval time.Duration
	Handlers            Handlers
	Log                 logger.Logger
}

// Session sends periodic sender/receiver reports and handles RTCP feedback for one media stream.
type Session struct {
	conf Config
	tr   Transport
	log  logger.Logger

	mu       sync.Mutex
	start    time.Time
	recv     map[uint32]*receiverStats
	recvList []uint32 // in arrival order, so reports are stable
	send     senderStats
	firSeq   map[uint32]uint8
	lastKF   map[uint32]time.Time

	startOnce sync.Once
	closeOnce sync.Once
	done      chan struct{}
	wg        sync.WaitGroup
}

// NewSession creates an RTCP session over a transport. Call Start to begin reading and reporting.
func NewSession(tr Transport, conf Config) *Session {
	if conf.ReportInterval <= 0 {
		conf.ReportInterval = DefaultReportInterval
	}
	if conf.KeyframeMinInterval <= 0 {
		conf.KeyframeMinInterval = DefaultKeyframeMinInterval
	}
	if conf.CNAME == "" {
		conf.CNAME = "livekit"
	}
	log := conf.Log
	if log == nil {
		log = logger.GetLogger()
	}
	return &Session{
		conf:   conf,
		tr:     tr,
		log:    log,
		start:  time.Now(),
		recv:   make(map[uint32]*receiverStats),
		firSeq: make(map[uint32]uint8),
		lastKF: make(map[uint32]time.Time),
		done:   make(chan struct{}),
	}
}

// Start begins reading incoming RTCP and sending periodic reports.
func (s *Session) Start() {
	s.startOnce.Do(func() {
		s.wg.Add(2)
		go s.readLoop()
		go s.reportLoop()
	})
}

// Close sends RTCP BYE, stops the session and closes the transport.
func (s *Session) Close() error {
	var err error
	s.closeOnce.Do(func() {
		close(s.done)
		pkts := s.buildReport(time.Now())
		pkts = append(pkts, &rtcp.Goodbye{Sources: []uint32{s.conf.SSRC}})
		_ = s.tr.WriteRTCP(pkts)
		err = s.tr.Close()
		s.wg.Wait()
	})
	return err
}

// OnRTPReceived updates receiver statistics. Call it for every RTP packet from the peer.
func (s *Session) OnRTPReceived(h *rtp.Header, arrival time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.recv[h.SSRC]
	if r == nil {
		r = &receiverStats{ssrc: h.SSRC, clockRate: s.conf.ClockRate, base: s.start}
		s.recv[h.SSRC] = r
		s.recvList = append(s.recvList, h.SSRC)
	}
	r.update(h.SequenceNumber, h.Timestamp, arrival)
}

// OnRTPSent updates sender statistics. Call it for every RTP packet we send.
func (s *Session) OnRTPSent(h *rtp.Header, payloadLen int, at time.Time) {
	s.mu.Lock()
	s.send.update(h.Timestamp, payloadLen, at)
	s.mu.Unlock()
}

// RequestKeyframe asks the peer for a keyframe of mediaSSRC. It returns ErrRateLimited
// if a request for that source was sent less than KeyframeMinInterval ago.
func (s *Session) RequestKeyframe(mediaSSRC uint32, method KeyframeMethod) error {
	now := time.Now()
	s.mu.Lock()
	if last, ok := s.lastKF[mediaSSRC]; ok && now.Sub(last) < s.conf.KeyframeMinInterval {
		s.mu.Unlock()
		return ErrRateLimited
	}
	s.lastKF[mediaSSRC] = now
	var fb rtcp.Packet
	switch method {
	case KeyframeFIR:
		// Each new request gets the next sequence number (RFC 5104 §4.3.1.2).
		seq := s.firSeq[mediaSSRC] + 1
		s.firSeq[mediaSSRC] = seq
		fb = &rtcp.FullIntraRequest{
			SenderSSRC: s.conf.SSRC,
			FIR:        []rtcp.FIREntry{{SSRC: mediaSSRC, SequenceNumber: seq}},
		}
	default:
		fb = &rtcp.PictureLossIndication{SenderSSRC: s.conf.SSRC, MediaSSRC: mediaSSRC}
	}
	s.mu.Unlock()

	// Feedback goes in a compound packet led by a report (RFC 4585 §3.1).
	pkts := append(s.buildReport(now), fb)
	return s.tr.WriteRTCP(pkts)
}

// SendReport sends an SR or RR right away.
func (s *Session) SendReport() error {
	return s.tr.WriteRTCP(s.buildReport(time.Now()))
}

// buildReport returns SR (if we are sending) or RR, followed by SDES CNAME (RFC 3550 §6.1).
func (s *Session) buildReport(now time.Time) []rtcp.Packet {
	s.mu.Lock()
	reports := make([]rtcp.ReceptionReport, 0, min(len(s.recvList), maxReceptionReports))
	for _, ssrc := range s.recvList {
		if len(reports) == maxReceptionReports {
			break
		}
		reports = append(reports, s.recv[ssrc].report(now))
	}
	// We count as a sender if we sent RTP within the last two report intervals (RFC 3550 §6.3.8).
	isSender := s.send.packets > 0 && now.Sub(s.send.lastWall) < 2*s.conf.ReportInterval
	var first rtcp.Packet
	if isSender {
		first = &rtcp.SenderReport{
			SSRC:        s.conf.SSRC,
			NTPTime:     ToNTP(now),
			RTPTime:     s.send.rtpTimeAt(now, s.conf.ClockRate),
			PacketCount: s.send.packets,
			OctetCount:  s.send.octets,
			Reports:     reports,
		}
	} else {
		first = &rtcp.ReceiverReport{SSRC: s.conf.SSRC, Reports: reports}
	}
	s.mu.Unlock()

	return []rtcp.Packet{
		first,
		&rtcp.SourceDescription{Chunks: []rtcp.SourceDescriptionChunk{{
			Source: s.conf.SSRC,
			Items:  []rtcp.SourceDescriptionItem{{Type: rtcp.SDESCNAME, Text: s.conf.CNAME}},
		}}},
	}
}

func (s *Session) reportLoop() {
	defer s.wg.Done()
	t := time.NewTicker(s.conf.ReportInterval)
	defer t.Stop()
	for {
		select {
		case <-s.done:
			return
		case <-t.C:
			if err := s.SendReport(); err != nil {
				s.log.Debugw("cannot send RTCP report", "error", err)
			}
		}
	}
}

func (s *Session) readLoop() {
	defer s.wg.Done()
	for {
		pkts, err := s.tr.ReadRTCP()
		if err != nil {
			select {
			case <-s.done:
			default:
				s.log.Debugw("RTCP read loop stopped", "error", err)
			}
			return
		}
		s.HandlePackets(pkts)
	}
}

// HandlePackets processes incoming RTCP packets. It is called by the read loop,
// and is exported for callers that receive RTCP through another path.
func (s *Session) HandlePackets(pkts []rtcp.Packet) {
	h := s.conf.Handlers
	now := time.Now()
	for _, p := range pkts {
		switch p := p.(type) {
		case *rtcp.SenderReport:
			s.mu.Lock()
			if r := s.recv[p.SSRC]; r != nil {
				r.lastSR = middleNTP(p.NTPTime)
				r.lastSRAt = now
			}
			s.mu.Unlock()
			s.reportBlocks(p.Reports)
		case *rtcp.ReceiverReport:
			s.reportBlocks(p.Reports)
		case *rtcp.PictureLossIndication:
			if h.OnKeyframeRequest != nil {
				h.OnKeyframeRequest(p.MediaSSRC, KeyframePLI)
			}
		case *rtcp.FullIntraRequest:
			if h.OnKeyframeRequest != nil {
				for _, e := range p.FIR {
					h.OnKeyframeRequest(e.SSRC, KeyframeFIR)
				}
			}
		case *rtcp.TransportLayerNack:
			if h.OnNACK != nil {
				var seqs []uint16
				for _, n := range p.Nacks {
					seqs = append(seqs, n.PacketList()...)
				}
				h.OnNACK(p.MediaSSRC, seqs)
			}
		case *rtcp.ReceiverEstimatedMaximumBitrate:
			if h.OnREMB != nil {
				h.OnREMB(p.Bitrate, p.SSRCs)
			}
		case *TMMB:
			if p.Format == FormatTMMBR {
				s.handleTMMBR(p)
			}
		case *rtcp.Goodbye:
			if h.OnBye != nil {
				h.OnBye(p.Sources)
			}
		}
	}
}

func (s *Session) reportBlocks(reports []rtcp.ReceptionReport) {
	cb := s.conf.Handlers.OnReceptionReport
	if cb == nil {
		return
	}
	for _, r := range reports {
		if r.SSRC == s.conf.SSRC {
			cb(r)
		}
	}
}

func (s *Session) handleTMMBR(p *TMMB) {
	var notify []TMMBEntry
	for _, e := range p.Entries {
		if e.SSRC != s.conf.SSRC {
			continue
		}
		// We accept the request, so the requester owns the bounding set (RFC 5104 §4.2.2).
		notify = append(notify, TMMBEntry{SSRC: p.SenderSSRC, Bitrate: e.Bitrate, Overhead: e.Overhead})
		if cb := s.conf.Handlers.OnBitrateLimit; cb != nil {
			cb(e.SSRC, e.Bitrate)
		}
	}
	if len(notify) == 0 {
		return
	}
	pkts := append(s.buildReport(time.Now()), &TMMB{Format: FormatTMMBN, SenderSSRC: s.conf.SSRC, Entries: notify})
	if err := s.tr.WriteRTCP(pkts); err != nil {
		s.log.Debugw("cannot send TMMBN", "error", err)
	}
}
