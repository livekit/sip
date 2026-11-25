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
	"net"
	"sync"
	"testing"
	"time"

	"github.com/pion/rtcp"
	"github.com/pion/rtp"
	"github.com/pion/srtp/v3"
	"github.com/stretchr/testify/require"

	"github.com/livekit/protocol/logger"
)

func TestIsRTCP(t *testing.T) {
	pli, err := (&rtcp.PictureLossIndication{SenderSSRC: 1, MediaSSRC: 2}).Marshal()
	require.NoError(t, err)
	require.True(t, IsRTCP(pli))

	pkt, err := (&rtp.Packet{Header: rtp.Header{Version: 2, PayloadType: 96, SSRC: 5}, Payload: []byte{1, 2, 3}}).Marshal()
	require.NoError(t, err)
	require.False(t, IsRTCP(pkt))

	// Marker bit set with a low dynamic payload type is still RTP (byte 1 = 0x80|96 = 224).
	pkt[1] = 0x80 | 96
	require.False(t, IsRTCP(pkt))
	require.False(t, IsRTCP([]byte{0x80}))
}

func TestDemuxer(t *testing.T) {
	a, b := net.Pipe()
	d := NewDemuxer(b)

	rtpPkt, _ := (&rtp.Packet{Header: rtp.Header{Version: 2, PayloadType: 96, SequenceNumber: 7, SSRC: 5}, Payload: []byte{9}}).Marshal()
	rtcpPkt, _ := rtcp.Marshal([]rtcp.Packet{&rtcp.ReceiverReport{SSRC: 1}})

	go func() {
		_, _ = a.Write(rtcpPkt)
		_, _ = a.Write(rtpPkt)
	}()

	buf := make([]byte, 1500)
	n, err := d.RTP().Read(buf)
	require.NoError(t, err)
	require.Equal(t, rtpPkt, buf[:n])

	n, err = d.RTCP().Read(buf)
	require.NoError(t, err)
	require.Equal(t, rtcpPkt, buf[:n])

	// Read deadline.
	require.NoError(t, d.RTP().SetReadDeadline(time.Now().Add(10*time.Millisecond)))
	_, err = d.RTP().Read(buf)
	require.Error(t, err)

	// The underlying connection closes only after both sides close.
	require.NoError(t, d.RTP().Close())
	select {
	case <-d.done:
		t.Fatal("closed too early")
	default:
	}
	require.NoError(t, d.RTCP().Close())
	select {
	case <-d.done:
	case <-time.After(time.Second):
		t.Fatal("underlying connection not closed")
	}
}

func TestTMMBRoundTrip(t *testing.T) {
	in := &TMMB{Format: FormatTMMBR, SenderSSRC: 11, Entries: []TMMBEntry{
		{SSRC: 22, Bitrate: 1_500_000, Overhead: 40},
		{SSRC: 33, Bitrate: 64_000, Overhead: 0},
	}}
	b, err := rtcp.Marshal([]rtcp.Packet{&rtcp.ReceiverReport{SSRC: 11}, in})
	require.NoError(t, err)

	pkts, err := Unmarshal(b)
	require.NoError(t, err)
	require.Len(t, pkts, 2)
	out, ok := pkts[1].(*TMMB)
	require.True(t, ok, "got %T", pkts[1])
	require.Equal(t, FormatTMMBR, out.Format)
	require.Equal(t, uint32(11), out.SenderSSRC)
	require.Len(t, out.Entries, 2)
	// 1.5 Mbps does not fit 17 bits; encoding rounds down by at most one mantissa step.
	require.LessOrEqual(t, out.Entries[0].Bitrate, uint64(1_500_000))
	require.Greater(t, out.Entries[0].Bitrate, uint64(1_499_000))
	require.Equal(t, uint16(40), out.Entries[0].Overhead)
	require.Equal(t, uint64(64_000), out.Entries[1].Bitrate)
}

func TestReceiverStatsLossAndWrap(t *testing.T) {
	base := time.Now()
	s := &receiverStats{ssrc: 1, clockRate: 90000, base: base}
	// 65530..65535, 0..9 with 3 lost, across the 16-bit wrap.
	seq := uint16(65530)
	for i := 0; i < 16; i++ {
		if seq != 2 && seq != 3 && seq != 4 {
			s.update(seq, uint32(i)*3000, base.Add(time.Duration(i)*33*time.Millisecond))
		}
		seq++
	}
	r := s.report(base.Add(time.Second))
	require.Equal(t, uint32(1<<16+9), r.LastSequenceNumber)
	require.Equal(t, uint32(3), r.TotalLost)
	require.Equal(t, uint8(3*256/16), r.FractionLost)

	// The next interval has no loss.
	for i := 0; i < 10; i++ {
		s.update(seq, 0, base)
		seq++
	}
	r = s.report(base.Add(2 * time.Second))
	require.Equal(t, uint8(0), r.FractionLost)
	require.Equal(t, uint32(3), r.TotalLost)
}

func TestReceiverStatsJitter(t *testing.T) {
	base := time.Now()
	s := &receiverStats{ssrc: 1, clockRate: 90000, base: base}
	// Perfectly paced packets: no jitter.
	for i := 0; i < 50; i++ {
		s.update(uint16(i), uint32(i)*3000, base.Add(time.Duration(i)*time.Second/30))
	}
	require.Less(t, s.jitter, 2.0)
	// Every other packet arrives 10 ms late: jitter rises.
	for i := 50; i < 100; i++ {
		late := time.Duration(0)
		if i%2 == 0 {
			late = 10 * time.Millisecond
		}
		s.update(uint16(i), uint32(i)*3000, base.Add(time.Duration(i)*time.Second/30+late))
	}
	require.Greater(t, s.jitter, 400.0) // ~900 units per 10ms swing at 90kHz, smoothed
}

func TestToNTP(t *testing.T) {
	ts := time.Date(2026, 1, 1, 0, 0, 0, 500_000_000, time.UTC)
	ntp := ToNTP(ts)
	require.Equal(t, uint64(ts.Unix()+ntpEpochOffset), ntp>>32)
	require.InDelta(t, float64(1<<31), float64(uint32(ntp)), 2)
}

// memTransport records written packets and feeds incoming ones.
type memTransport struct {
	mu      sync.Mutex
	written [][]rtcp.Packet
	in      chan []rtcp.Packet
	closed  chan struct{}
	once    sync.Once
}

func newMemTransport() *memTransport {
	return &memTransport{in: make(chan []rtcp.Packet, 10), closed: make(chan struct{})}
}

func (m *memTransport) WriteRTCP(pkts []rtcp.Packet) error {
	// Round-trip through the wire format to catch marshal bugs.
	b, err := rtcp.Marshal(pkts)
	if err != nil {
		return err
	}
	out, err := Unmarshal(b)
	if err != nil {
		return err
	}
	m.mu.Lock()
	m.written = append(m.written, out)
	m.mu.Unlock()
	return nil
}

func (m *memTransport) ReadRTCP() ([]rtcp.Packet, error) {
	select {
	case p := <-m.in:
		return p, nil
	case <-m.closed:
		return nil, net.ErrClosed
	}
}

func (m *memTransport) Close() error {
	m.once.Do(func() { close(m.closed) })
	return nil
}

func (m *memTransport) last() []rtcp.Packet {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.written) == 0 {
		return nil
	}
	return m.written[len(m.written)-1]
}

func TestSessionKeyframeRequests(t *testing.T) {
	tr := newMemTransport()
	s := NewSession(tr, Config{SSRC: 100, ClockRate: 90000, KeyframeMinInterval: 50 * time.Millisecond, Log: logger.GetLogger()})

	require.NoError(t, s.RequestKeyframe(200, KeyframeFIR))
	pkts := tr.last()
	require.Len(t, pkts, 3, "compound: RR, SDES, FIR")
	require.IsType(t, &rtcp.ReceiverReport{}, pkts[0])
	require.IsType(t, &rtcp.SourceDescription{}, pkts[1])
	fir := pkts[2].(*rtcp.FullIntraRequest)
	require.Equal(t, uint32(100), fir.SenderSSRC)
	require.Equal(t, []rtcp.FIREntry{{SSRC: 200, SequenceNumber: 1}}, fir.FIR)

	// Too soon: rate limited.
	require.ErrorIs(t, s.RequestKeyframe(200, KeyframeFIR), ErrRateLimited)
	// A different source is not limited.
	require.NoError(t, s.RequestKeyframe(300, KeyframePLI))
	pli := tr.last()[2].(*rtcp.PictureLossIndication)
	require.Equal(t, uint32(300), pli.MediaSSRC)

	time.Sleep(60 * time.Millisecond)
	require.NoError(t, s.RequestKeyframe(200, KeyframeFIR))
	fir = tr.last()[2].(*rtcp.FullIntraRequest)
	require.Equal(t, uint8(2), fir.FIR[0].SequenceNumber, "FIR sequence number increments per new request")
}

func TestSessionSenderReport(t *testing.T) {
	tr := newMemTransport()
	s := NewSession(tr, Config{SSRC: 100, CNAME: "call-1", ClockRate: 90000})

	now := time.Now()
	s.OnRTPReceived(&rtp.Header{SSRC: 7, SequenceNumber: 1, Timestamp: 0}, now)
	s.OnRTPReceived(&rtp.Header{SSRC: 7, SequenceNumber: 3, Timestamp: 6000}, now)
	s.OnRTPSent(&rtp.Header{SSRC: 100, Timestamp: 90000}, 1000, now)
	s.OnRTPSent(&rtp.Header{SSRC: 100, Timestamp: 93000}, 500, now)

	require.NoError(t, s.SendReport())
	pkts := tr.last()
	sr, ok := pkts[0].(*rtcp.SenderReport)
	require.True(t, ok, "we sent RTP recently, so this is an SR; got %T", pkts[0])
	require.Equal(t, uint32(2), sr.PacketCount)
	require.Equal(t, uint32(1500), sr.OctetCount)
	require.GreaterOrEqual(t, sr.RTPTime, uint32(93000))
	require.Len(t, sr.Reports, 1)
	require.Equal(t, uint32(7), sr.Reports[0].SSRC)
	require.Equal(t, uint32(1), sr.Reports[0].TotalLost)

	sdes := pkts[1].(*rtcp.SourceDescription)
	require.Equal(t, "call-1", sdes.Chunks[0].Items[0].Text)
}

func TestSessionHandlesFeedback(t *testing.T) {
	tr := newMemTransport()
	var (
		mu        sync.Mutex
		keyframes []KeyframeMethod
		limit     uint64
		rr        []rtcp.ReceptionReport
	)
	s := NewSession(tr, Config{SSRC: 100, ClockRate: 90000, Handlers: Handlers{
		OnKeyframeRequest: func(ssrc uint32, m KeyframeMethod) {
			mu.Lock()
			defer mu.Unlock()
			require.Equal(t, uint32(100), ssrc)
			keyframes = append(keyframes, m)
		},
		OnBitrateLimit: func(ssrc uint32, bps uint64) {
			mu.Lock()
			defer mu.Unlock()
			limit = bps
		},
		OnReceptionReport: func(r rtcp.ReceptionReport) {
			mu.Lock()
			defer mu.Unlock()
			rr = append(rr, r)
		},
	}})
	s.Start()
	defer s.Close()

	tr.in <- []rtcp.Packet{
		&rtcp.ReceiverReport{SSRC: 7, Reports: []rtcp.ReceptionReport{{SSRC: 100, FractionLost: 12}, {SSRC: 999}}},
		&rtcp.PictureLossIndication{SenderSSRC: 7, MediaSSRC: 100},
		&rtcp.FullIntraRequest{SenderSSRC: 7, FIR: []rtcp.FIREntry{{SSRC: 100, SequenceNumber: 4}}},
		&TMMB{Format: FormatTMMBR, SenderSSRC: 7, Entries: []TMMBEntry{{SSRC: 100, Bitrate: 768_000, Overhead: 40}}},
	}

	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(keyframes) == 2 && limit != 0
	}, time.Second, 5*time.Millisecond)

	mu.Lock()
	require.Equal(t, []KeyframeMethod{KeyframePLI, KeyframeFIR}, keyframes)
	require.Equal(t, uint64(768_000), limit)
	require.Len(t, rr, 1, "only report blocks about our SSRC")
	require.Equal(t, uint8(12), rr[0].FractionLost)
	mu.Unlock()

	// TMMBR is acknowledged with TMMBN naming the requester as owner.
	require.Eventually(t, func() bool {
		pkts := tr.last()
		return len(pkts) == 3
	}, time.Second, 5*time.Millisecond)
	tmmbn, ok := tr.last()[2].(*TMMB)
	require.True(t, ok)
	require.Equal(t, FormatTMMBN, tmmbn.Format)
	require.Equal(t, uint32(7), tmmbn.Entries[0].SSRC)
	require.Equal(t, uint64(768_000), tmmbn.Entries[0].Bitrate)
}

func TestSessionCloseSendsBye(t *testing.T) {
	tr := newMemTransport()
	s := NewSession(tr, Config{SSRC: 100, ClockRate: 90000})
	s.Start()
	require.NoError(t, s.Close())
	pkts := tr.last()
	bye, ok := pkts[len(pkts)-1].(*rtcp.Goodbye)
	require.True(t, ok)
	require.Equal(t, []uint32{100}, bye.Sources)
}

func TestSRTCPTransport(t *testing.T) {
	keyA := []byte("0123456789abcdef")
	saltA := []byte("0123456789abcd")
	keyB := []byte("fedcba9876543210")
	saltB := []byte("dcba9876543210")
	profile := srtp.ProtectionProfileAes128CmHmacSha1_80

	a, b := net.Pipe()
	ta, err := NewSRTCPTransport(a, &srtp.Config{Profile: profile, Keys: srtp.SessionKeys{
		LocalMasterKey: keyA, LocalMasterSalt: saltA, RemoteMasterKey: keyB, RemoteMasterSalt: saltB,
	}})
	require.NoError(t, err)
	tb, err := NewSRTCPTransport(b, &srtp.Config{Profile: profile, Keys: srtp.SessionKeys{
		LocalMasterKey: keyB, LocalMasterSalt: saltB, RemoteMasterKey: keyA, RemoteMasterSalt: saltA,
	}})
	require.NoError(t, err)
	defer ta.Close()
	defer tb.Close()

	go func() {
		_ = ta.WriteRTCP([]rtcp.Packet{
			&rtcp.ReceiverReport{SSRC: 1},
			&rtcp.PictureLossIndication{SenderSSRC: 1, MediaSSRC: 2},
		})
	}()
	pkts, err := tb.ReadRTCP()
	require.NoError(t, err)
	require.Len(t, pkts, 2)
	require.Equal(t, uint32(2), pkts[1].(*rtcp.PictureLossIndication).MediaSSRC)
}
