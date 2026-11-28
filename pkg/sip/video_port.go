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
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"github.com/frostbyte73/core"
	"github.com/pion/rtp"
	psdp "github.com/pion/sdp/v3"
	psrtp "github.com/pion/srtp/v3"

	mrtcp "github.com/livekit/media-sdk/rtcp"
	mrtp "github.com/livekit/media-sdk/rtp"
	"github.com/livekit/media-sdk/sdp"
	"github.com/livekit/media-sdk/srtp"
	"github.com/livekit/protocol/logger"
)

const (
	videoMaxPacket    = 1500
	srtpReplayWindow  = 512 // keyframes arrive in large bursts that may be reordered
	videoPortAttempts = 50
)

// VideoWriter receives the SIP endpoint's video as RTP (SIP -> LiveKit).
type VideoWriter interface {
	WriteRTP(p *rtp.Packet) error
	Close() error
}

// VideoPort is the negotiated video stream of a call.
type VideoPort interface {
	// Config returns the negotiated video configuration.
	Config() *VideoConfig
	// Options returns the call's video options.
	Options() *VideoOptions
	// WriteInboundVideoTo sets where the SIP endpoint's video goes. It returns the previous writer.
	WriteInboundVideoTo(w VideoWriter) VideoWriter
	// RequestKeyframe asks the SIP endpoint for a keyframe. Requests are rate-limited.
	RequestKeyframe()
	// OnKeyframeRequest sets the callback for keyframe requests from the SIP endpoint.
	OnKeyframeRequest(fn func())
	// KeyframeRequested reports a keyframe request the SIP endpoint sent through signaling
	// (SIP INFO picture_fast_update, RFC 5168) rather than RTCP.
	KeyframeRequested()
	// SetSignalingKeyframeRequest sets how to ask the SIP endpoint for a keyframe through signaling
	// (SIP INFO). It is used when the endpoint negotiated no RTCP keyframe feedback.
	SetSignalingKeyframeRequest(fn func())
	// WriteRTP sends one RTP packet of video to the SIP endpoint (LiveKit -> SIP).
	// SSRC and payload type are rewritten to the negotiated ones.
	WriteRTP(h *rtp.Header, payload []byte) error
}

// listenRTPPair binds an even RTP port and the next odd port for RTCP (RFC 3550 §11).
// RTCP gets its own port unless the peer accepts a=rtcp-mux.
func listenRTPPair(portMin, portMax int) (*net.UDPConn, *net.UDPConn, error) {
	any4 := netip.AddrFrom4([4]byte{})
	for range videoPortAttempts {
		rtpConn, err := mrtp.ListenUDPEvenPortRange(portMin, portMax, any4)
		if err != nil {
			return nil, nil, err
		}
		port := rtpConn.LocalAddr().(*net.UDPAddr).Port
		rtcpConn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4zero, Port: port + 1})
		if err == nil {
			return rtpConn, rtcpConn, nil
		}
		_ = rtpConn.Close()
	}
	return nil, nil, mrtp.ErrListenFailed
}

type videoWriterBox struct{ w VideoWriter }

type videoPort struct {
	log         logger.Logger
	opts        *VideoOptions
	rtpConn     *udpConn
	rtcpConn    *udpConn
	localCrypto []srtp.Profile
	ssrc        uint32
	offer       *psdp.MediaDescription

	mu      sync.Mutex
	conf    *VideoConfig
	rtcp    *mrtcp.Session
	demux   *mrtcp.Demuxer
	encrypt *psrtp.Context

	wmu  sync.Mutex
	wbuf []byte
	ebuf []byte

	sink        atomic.Pointer[videoWriterBox]
	peerSSRC    atomic.Uint32
	onKeyframe  atomic.Pointer[func()]
	sigKeyframe atomic.Pointer[func()]
	// lastSigKeyframe is when SIP INFO last asked for a keyframe (UnixNano).
	lastSigKeyframe atomic.Int64

	closed core.Fuse
	wg     sync.WaitGroup
}

func newVideoPort(log logger.Logger, opts *MediaOptions) (*videoPort, error) {
	rtpConn, rtcpConn, err := listenRTPPair(opts.Ports.Start, opts.Ports.End)
	if err != nil {
		return nil, err
	}
	var localCrypto []srtp.Profile
	if opts.Encryption != sdp.EncryptionNone {
		// Separate keys from audio: each m-line has its own SDES keys (RFC 4568).
		localCrypto, err = srtp.DefaultProfiles()
		if err != nil {
			_ = rtpConn.Close()
			_ = rtcpConn.Close()
			return nil, err
		}
	}
	v := &videoPort{
		log:         log.WithComponent("video"),
		opts:        opts.Video,
		rtpConn:     newUDPConn(log, rtpConn, opts.SymmetricRTP),
		rtcpConn:    newUDPConn(log, rtcpConn, opts.SymmetricRTP),
		localCrypto: localCrypto,
		ssrc:        rand.Uint32(),
	}
	v.offer = buildVideoOffer(v.Port(), v.opts, v.localCrypto)
	return v, nil
}

func (v *videoPort) Port() int {
	return v.rtpConn.LocalAddr().(*net.UDPAddr).Port
}

// offerMedia returns our m=video for an offer.
func (v *videoPort) offerMedia() *psdp.MediaDescription {
	return v.offer
}

// answerMedia answers an offered m=video. If video is already running (re-INVITE), the running
// configuration is kept and only the answer is rebuilt.
func (v *videoPort) answerMedia(sess *psdp.SessionDescription, m *psdp.MediaDescription, enc sdp.Encryption) (*psdp.MediaDescription, *VideoConfig) {
	answer, conf, err := answerVideo(sess, m, v.Port(), v.opts, enc, v.localCrypto)
	if err != nil {
		v.log.Infow("rejecting video", "reason", err)
		return nil, nil
	}
	return answer, conf
}

// applyAnswer reads the peer's answer to our m=video offer.
func (v *videoPort) applyAnswer(sess *psdp.SessionDescription, m *psdp.MediaDescription, enc sdp.Encryption) *VideoConfig {
	conf, err := applyVideoAnswer(sess, m, enc, v.localCrypto)
	if err != nil {
		v.log.Infow("ignoring video answer", "reason", err)
		return nil
	}
	return conf
}

func (v *videoPort) Options() *VideoOptions { return v.opts }

func (v *videoPort) Config() *VideoConfig {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.conf
}

func (v *videoPort) started() bool {
	return v.Config() != nil
}

// start begins sending and receiving with the negotiated configuration.
// Video is started once per call; later re-negotiations keep the running stream.
func (v *videoPort) start(conf *VideoConfig) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.closed.IsBroken() {
		return errors.New("video port closed")
	}
	if v.conf != nil {
		return nil
	}

	var decrypt *psrtp.Context
	if c := conf.Crypto; c != nil {
		var err error
		v.encrypt, err = psrtp.CreateContext(c.Keys.LocalMasterKey, c.Keys.LocalMasterSalt, c.Profile, c.LocalOptions...)
		if err != nil {
			return err
		}
		ropts := append([]psrtp.ContextOption{psrtp.SRTPReplayProtection(srtpReplayWindow)}, c.RemoteOptions...)
		decrypt, err = psrtp.CreateContext(c.Keys.RemoteMasterKey, c.Keys.RemoteMasterSalt, c.Profile, ropts...)
		if err != nil {
			return err
		}
	}

	v.rtpConn.SetDst(conf.Remote)
	var rtpIn, rtcpConn net.Conn = v.rtpConn, v.rtcpConn
	if conf.RTCPMux {
		v.demux = mrtcp.NewDemuxer(v.rtpConn)
		rtpIn, rtcpConn = v.demux.RTP(), v.demux.RTCP()
	} else {
		v.rtcpConn.SetDst(conf.RemoteRTCP)
	}

	var tr mrtcp.Transport
	if conf.Crypto != nil {
		var err error
		tr, err = mrtcp.NewSRTCPTransport(rtcpConn, conf.Crypto)
		if err != nil {
			return err
		}
	} else {
		tr = mrtcp.NewTransport(rtcpConn)
	}
	v.rtcp = mrtcp.NewSession(tr, mrtcp.Config{
		SSRC:                v.ssrc,
		ClockRate:           h264ClockRate,
		ReportInterval:      v.opts.reportInterval(),
		KeyframeMinInterval: v.opts.keyframeMinInterval(),
		Log:                 v.log,
		Handlers: mrtcp.Handlers{
			OnKeyframeRequest: func(ssrc uint32, method mrtcp.KeyframeMethod) {
				if fn := v.onKeyframe.Load(); fn != nil {
					(*fn)()
				}
			},
			OnBitrateLimit: func(ssrc uint32, bps uint64) {
				v.log.Debugw("peer limits video bitrate", "bps", bps)
			},
		},
	})
	v.conf = conf
	v.rtcp.Start()

	v.wg.Add(1)
	go v.readLoop(rtpIn, decrypt, conf.receivePT(), newH264Passthrough(conf.Params.SPropParameterSets))

	v.log.Infow("video started",
		"payloadType", conf.PayloadType,
		"profileLevelID", conf.Params.ProfileLevelID,
		"packetizationMode", conf.Params.PacketizationMode,
		"remote", conf.Remote.String(),
		"remoteRTCP", conf.RemoteRTCP.String(),
		"rtcpMux", conf.RTCPMux,
		"srtp", conf.Crypto != nil,
		"fir", conf.Feedback.FIR,
		"pli", conf.Feedback.PLI,
		"peerBitrate", conf.PeerBitrate,
		"peerDirection", conf.PeerDirection.String(),
	)
	return nil
}

func (o *VideoOptions) reportInterval() time.Duration {
	if o == nil || o.ReportInterval <= 0 {
		return 2 * time.Second
	}
	return o.ReportInterval
}

func (o *VideoOptions) keyframeMinInterval() time.Duration {
	if o == nil {
		return 0
	}
	return o.KeyframeMinInterval
}

func (v *videoPort) readLoop(in net.Conn, decrypt *psrtp.Context, pt uint8, pass *h264Passthrough) {
	defer v.wg.Done()
	var (
		buf      = make([]byte, videoMaxPacket+1)
		dbuf     []byte
		pkt      rtp.Packet
		out      []rtp.Packet
		lastSeq  uint16
		lastSSRC uint32
		haveSeq  bool
	)
	for {
		n, err := in.Read(buf)
		if err != nil {
			if !v.closed.IsBroken() {
				v.log.Debugw("video read loop stopped", "error", err)
			}
			return
		}
		if n > videoMaxPacket {
			continue
		}
		b := buf[:n]
		if mrtcp.IsRTCP(b) {
			continue // RTCP on the RTP port without rtcp-mux: ignore
		}
		if decrypt != nil {
			dbuf, err = decrypt.DecryptRTP(dbuf[:0], b, nil)
			if err != nil {
				continue
			}
			b = dbuf
		}
		if err := pkt.Unmarshal(b); err != nil || pkt.PayloadType != pt {
			continue
		}
		rtcpSess := v.rtcp
		rtcpSess.OnRTPReceived(&pkt.Header, time.Now())

		if pkt.SSRC != lastSSRC {
			lastSSRC = pkt.SSRC
			v.peerSSRC.Store(pkt.SSRC)
			haveSeq = false
		}
		if haveSeq {
			// Lost packets corrupt the picture until the next keyframe: ask for one right away.
			if d := pkt.SequenceNumber - lastSeq; d > 1 && d < 0x8000 {
				v.RequestKeyframe()
			}
		}
		if !haveSeq || pkt.SequenceNumber-lastSeq < 0x8000 {
			lastSeq = pkt.SequenceNumber
			haveSeq = true
		}

		box := v.sink.Load()
		if box == nil || box.w == nil {
			continue
		}
		out = pass.process(&pkt.Header, pkt.Payload, out)
		for i := range out {
			if err := box.w.WriteRTP(&out[i]); err != nil {
				v.log.Debugw("cannot forward video", "error", err)
				break
			}
		}
	}
}

func (v *videoPort) WriteInboundVideoTo(w VideoWriter) VideoWriter {
	var old *videoWriterBox
	if w == nil {
		old = v.sink.Swap(nil)
	} else {
		old = v.sink.Swap(&videoWriterBox{w: w})
		// A new consumer can only start decoding from a keyframe.
		v.RequestKeyframe()
	}
	if old == nil {
		return nil
	}
	return old.w
}

func (v *videoPort) KeyframeRequested() {
	if fn := v.onKeyframe.Load(); fn != nil {
		(*fn)()
	}
}

func (v *videoPort) SetSignalingKeyframeRequest(fn func()) {
	if fn == nil {
		v.sigKeyframe.Store(nil)
		return
	}
	v.sigKeyframe.Store(&fn)
}

// update applies a re-negotiated configuration to the running stream (re-INVITE).
// Destinations, direction (hold), bandwidth and feedback follow the new SDP. Codec, crypto and
// rtcp-mux changes would need a new stream, which is not supported: those are kept as they are.
// A nil conf means the peer removed or rejected video: we stop sending.
func (v *videoPort) update(conf *VideoConfig) {
	v.mu.Lock()
	defer v.mu.Unlock()
	cur := v.conf
	if cur == nil {
		return
	}
	next := *cur
	if conf == nil {
		next.PeerDirection = psdp.DirectionInactive
		v.conf = &next
		v.log.Infow("peer stopped video")
		return
	}
	if conf.PayloadType != cur.PayloadType || conf.RTCPMux != cur.RTCPMux || (conf.Crypto == nil) != (cur.Crypto == nil) {
		v.log.Infow("ignoring video codec or transport change in re-negotiation",
			"payloadType", conf.PayloadType, "rtcpMux", conf.RTCPMux, "srtp", conf.Crypto != nil)
	}
	next.PeerDirection = conf.PeerDirection
	next.PeerBitrate = conf.PeerBitrate
	next.Feedback = conf.Feedback
	if conf.Remote.IsValid() && conf.Remote != cur.Remote {
		next.Remote = conf.Remote
		v.rtpConn.SetDst(conf.Remote)
	}
	if !cur.RTCPMux && conf.RemoteRTCP.IsValid() && conf.RemoteRTCP != cur.RemoteRTCP {
		next.RemoteRTCP = conf.RemoteRTCP
		v.rtcpConn.SetDst(conf.RemoteRTCP)
	}
	if next.PeerDirection != cur.PeerDirection {
		v.log.Infow("video direction changed", "peerDirection", next.PeerDirection.String())
	}
	v.conf = &next
}

func (v *videoPort) OnKeyframeRequest(fn func()) {
	if fn == nil {
		v.onKeyframe.Store(nil)
		return
	}
	v.onKeyframe.Store(&fn)
}

// RequestKeyframe asks the SIP endpoint for a keyframe, using FIR if negotiated (Cisco prefers it),
// else PLI. Endpoints that negotiated neither usually still honour PLI.
func (v *videoPort) RequestKeyframe() {
	v.mu.Lock()
	conf, sess := v.conf, v.rtcp
	v.mu.Unlock()
	ssrc := v.peerSSRC.Load()
	if conf == nil || sess == nil {
		return
	}
	method := mrtcp.KeyframePLI
	if conf.Feedback.FIR {
		method = mrtcp.KeyframeFIR
	}
	if !conf.Feedback.FIR && !conf.Feedback.PLI {
		// No RTCP keyframe feedback negotiated: legacy endpoints (older Polycom, Tandberg, softphones)
		// expect SIP INFO picture_fast_update (RFC 5168). PLI is still sent below; most honour it anyway.
		v.signalingKeyframe()
	}
	if ssrc == 0 {
		return // no packets yet: RTCP feedback needs the endpoint's SSRC
	}
	switch err := sess.RequestKeyframe(ssrc, method); {
	case err == nil:
		v.log.Debugw("requested keyframe", "method", method.String(), "ssrc", ssrc)
	case errors.Is(err, mrtcp.ErrRateLimited):
	default:
		v.log.Debugw("cannot request keyframe", "error", err)
	}
}

// sigKeyframeMinInterval rate-limits SIP INFO keyframe requests, which cost a SIP transaction each.
const sigKeyframeMinInterval = time.Second

func (v *videoPort) signalingKeyframe() {
	fn := v.sigKeyframe.Load()
	if fn == nil {
		return
	}
	now := time.Now().UnixNano()
	last := v.lastSigKeyframe.Load()
	if now-last < int64(sigKeyframeMinInterval) || !v.lastSigKeyframe.CompareAndSwap(last, now) {
		return
	}
	(*fn)()
}

func (v *videoPort) WriteRTP(h *rtp.Header, payload []byte) error {
	v.mu.Lock()
	conf, sess, enc := v.conf, v.rtcp, v.encrypt
	v.mu.Unlock()
	if conf == nil {
		return errors.New("video not negotiated")
	}
	if !conf.PeerReceives() {
		return nil
	}
	hdr := *h
	hdr.SSRC = v.ssrc
	hdr.PayloadType = conf.PayloadType

	v.wmu.Lock()
	defer v.wmu.Unlock()
	size := hdr.MarshalSize() + len(payload)
	if cap(v.wbuf) < size {
		v.wbuf = make([]byte, size, max(size, videoMaxPacket))
	}
	b := v.wbuf[:size]
	n, err := hdr.MarshalTo(b)
	if err != nil {
		return err
	}
	copy(b[n:], payload)
	if enc != nil {
		// Reuse the encrypt buffer: this runs for every packet sent to the endpoint.
		v.ebuf, err = enc.EncryptRTP(v.ebuf[:0], b, &hdr)
		if err != nil {
			return err
		}
		b = v.ebuf
	}
	if _, err = v.rtpConn.Write(b); err != nil {
		return err
	}
	sess.OnRTPSent(&hdr, len(payload), time.Now())
	return nil
}

func (v *videoPort) Close() {
	v.closed.Once(func() {
		v.mu.Lock()
		sess, demux := v.rtcp, v.demux
		v.mu.Unlock()
		if sess != nil {
			_ = sess.Close() // sends BYE
		}
		_ = v.rtpConn.Close()
		_ = v.rtcpConn.Close()
		if demux != nil {
			_ = demux.Close()
		}
		v.wg.Wait()
		if err := v.rtpConn.unwrap().Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			v.log.Debugw("cannot close video RTP port", "error", err)
		}
		if err := v.rtcpConn.unwrap().Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			v.log.Debugw("cannot close video RTCP port", "error", err)
		}
		if box := v.sink.Swap(nil); box != nil && box.w != nil {
			_ = box.w.Close()
		}
	})
}

func (v *videoPort) String() string {
	return fmt.Sprintf("videoPort(%d)", v.Port())
}
