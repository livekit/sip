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
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/pion/rtp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"

	"github.com/livekit/sip/pkg/videomix"
)

type sentRTP struct {
	h       rtp.Header
	payload []byte
}

type fakeVideoOut struct {
	mu   sync.Mutex
	sent []sentRTP
}

func (o *fakeVideoOut) WriteRTP(h *rtp.Header, payload []byte) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.sent = append(o.sent, sentRTP{h: *h, payload: slices.Clone(payload)})
	return nil
}

func (o *fakeVideoOut) packets() []sentRTP {
	o.mu.Lock()
	defer o.mu.Unlock()
	return slices.Clone(o.sent)
}

var (
	testKeyframe = []byte{0x65, 0x88} // IDR slice
	testDelta    = []byte{0x41, 0x9a} // non-IDR slice
	testSPS      = []byte{0x67, 0x42, 0xe0, 0x1f}
)

func vpkt(seq uint16, ts uint32, payload []byte) *rtp.Packet {
	return &rtp.Packet{Header: rtp.Header{Version: 2, SequenceNumber: seq, Timestamp: ts, SSRC: 1234}, Payload: payload}
}

type keyframeLog struct {
	mu  sync.Mutex
	ids []string
}

func (k *keyframeLog) request(id string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.ids = append(k.ids, id)
}

func (k *keyframeLog) list() []string {
	k.mu.Lock()
	defer k.mu.Unlock()
	return slices.Clone(k.ids)
}

func TestVideoForwarderSwitchesAtKeyframe(t *testing.T) {
	out := &fakeVideoOut{}
	kf := &keyframeLog{}
	var switches [][2]string
	fw := newVideoForwarder(out, kf.request, func(prev, cur string) { switches = append(switches, [2]string{prev, cur}) })
	now := time.Unix(1000, 0)
	fw.now = func() time.Time { return now }

	fw.SetSource("A")
	assert.Equal(t, []string{"A"}, kf.list(), "keyframe requested for the new source")

	// Nothing is sent until A's keyframe.
	require.NoError(t, fw.WriteRTP("A", vpkt(500, 9000, testDelta)))
	assert.Empty(t, out.packets())
	require.NoError(t, fw.WriteRTP("A", vpkt(501, 12000, testKeyframe)))
	require.NoError(t, fw.WriteRTP("A", vpkt(502, 15000, testDelta)))
	require.Len(t, out.packets(), 2)
	assert.Equal(t, [][2]string{{"", "A"}}, switches)

	// Packets of other sources are dropped.
	require.NoError(t, fw.WriteRTP("B", vpkt(7000, 1_000_000, testDelta)))
	assert.Len(t, out.packets(), 2)

	// Switch to B: A keeps playing until B's keyframe arrives.
	now = now.Add(100 * time.Millisecond)
	fw.SetSource("B")
	assert.Equal(t, []string{"A", "B"}, kf.list())
	require.NoError(t, fw.WriteRTP("B", vpkt(7001, 1_003_000, testDelta)))
	require.NoError(t, fw.WriteRTP("A", vpkt(503, 18000, testDelta)))
	require.Len(t, out.packets(), 3, "A still forwarded while B has no keyframe")

	now = now.Add(40 * time.Millisecond)
	// B's keyframe starts with SPS (STAP-A or a single NAL): the switch happens here.
	require.NoError(t, fw.WriteRTP("B", vpkt(7002, 1_006_000, testSPS)))
	require.NoError(t, fw.WriteRTP("B", vpkt(7003, 1_006_000, testKeyframe)))
	require.NoError(t, fw.WriteRTP("A", vpkt(504, 21000, testDelta)))
	pkts := out.packets()
	require.Len(t, pkts, 5, "A dropped after the switch")
	assert.Equal(t, [][2]string{{"", "A"}, {"A", "B"}}, switches)

	// One continuous stream: sequence numbers follow on, timestamps move forward by the elapsed time.
	for i := 1; i < len(pkts); i++ {
		assert.Equal(t, pkts[i-1].h.SequenceNumber+1, pkts[i].h.SequenceNumber, "packet %d", i)
	}
	assert.Equal(t, uint32(18000+40*90), pkts[3].h.Timestamp, "40 ms after A's last frame")
	assert.Equal(t, pkts[3].h.Timestamp, pkts[4].h.Timestamp, "same frame keeps the same timestamp")
}

func TestVideoForwarderRewritesHeaders(t *testing.T) {
	out := &fakeVideoOut{}
	fw := newVideoForwarder(out, nil, nil)
	fw.SetSource("A")

	p := vpkt(1, 100, testKeyframe)
	p.Marker = true
	require.NoError(t, p.SetExtension(1, []byte{1, 2}))
	p.CSRC = []uint32{9}
	require.NoError(t, fw.WriteRTP("A", p))
	// Padding-only probes from the SFU are not forwarded.
	require.NoError(t, fw.WriteRTP("A", vpkt(2, 100, nil)))

	pkts := out.packets()
	require.Len(t, pkts, 1)
	h := pkts[0].h
	assert.False(t, h.Extension)
	assert.Empty(t, h.Extensions)
	assert.Empty(t, h.CSRC)
	assert.True(t, h.Marker, "marker bit kept")
}

func TestVideoForwarderRetriesKeyframe(t *testing.T) {
	kf := &keyframeLog{}
	fw := newVideoForwarder(&fakeVideoOut{}, kf.request, nil)
	now := time.Unix(1000, 0)
	fw.now = func() time.Time { return now }

	fw.SetSource("A")
	require.NoError(t, fw.WriteRTP("A", vpkt(1, 0, testDelta)))
	assert.Len(t, kf.list(), 1, "no retry yet")
	now = now.Add(keyframeRetryInterval)
	require.NoError(t, fw.WriteRTP("A", vpkt(2, 3000, testDelta)))
	assert.Equal(t, []string{"A", "A"}, kf.list(), "retried after the interval")

	// A keyframe request from the SIP endpoint goes to the source in use.
	fw.RequestKeyframe()
	assert.Equal(t, []string{"A", "A", "A"}, kf.list())
}

func TestVideoForwarderStop(t *testing.T) {
	out := &fakeVideoOut{}
	var switches [][2]string
	fw := newVideoForwarder(out, nil, func(prev, cur string) { switches = append(switches, [2]string{prev, cur}) })
	fw.SetSource("A")
	require.NoError(t, fw.WriteRTP("A", vpkt(1, 0, testKeyframe)))
	fw.SetSource("")
	require.NoError(t, fw.WriteRTP("A", vpkt(2, 3000, testDelta)))
	assert.Len(t, out.packets(), 1)
	assert.Equal(t, [][2]string{{"", "A"}, {"A", ""}}, switches)
}

// fakeVideoPub is a room video publication.
type fakeVideoPub struct {
	sid    string
	mime   string
	source livekit.TrackSource
	muted  bool

	mu         sync.Mutex
	subscribed bool
	quality    livekit.VideoQuality
}

func (p *fakeVideoPub) SID() string                 { return p.sid }
func (p *fakeVideoPub) MimeType() string            { return p.mime }
func (p *fakeVideoPub) Source() livekit.TrackSource { return p.source }
func (p *fakeVideoPub) IsMuted() bool               { return p.muted }

func (p *fakeVideoPub) SetSubscribed(v bool) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.subscribed = v
	return nil
}

func (p *fakeVideoPub) SetVideoQuality(q livekit.VideoQuality) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.quality = q
	return nil
}

func (p *fakeVideoPub) isSubscribed() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.subscribed
}

func camera(sid string) *fakeVideoPub {
	return &fakeVideoPub{sid: sid, mime: "video/H264", source: livekit.TrackSource_CAMERA}
}

func TestRoomVideoOutFollowsSpeaker(t *testing.T) {
	out := &fakeVideoOut{}
	vo := newRoomVideoOut(logger.NewTestLogger(t), out, livekit.VideoQuality_MEDIUM, nil)
	now := time.Unix(1000, 0)
	vo.now = func() time.Time { return now }
	vo.dwell = time.Hour // dwell is exercised separately; here switches are immediate when time moves on
	defer vo.close()

	alice, bob := camera("TR_alice"), camera("TR_bob")
	vp8 := &fakeVideoPub{sid: "TR_carol", mime: "video/VP8", source: livekit.TrackSource_CAMERA}
	screen := &fakeVideoPub{sid: "TR_share", mime: "video/H264", source: livekit.TrackSource_SCREEN_SHARE}

	vo.addTrack(alice, "alice")
	vo.addTrack(vp8, "carol")
	vo.addTrack(screen, "alice")
	vo.addTrack(bob, "bob")

	// The first forwardable track is shown until someone speaks.
	assert.True(t, alice.isSubscribed())
	assert.Equal(t, livekit.VideoQuality_MEDIUM, alice.quality)
	assert.False(t, bob.isSubscribed())
	assert.False(t, vp8.isSubscribed(), "VP8 needs transcoding")
	assert.False(t, screen.isSubscribed(), "screen share is not camera video")
	_, pending := vo.fw.Current()
	assert.Equal(t, "TR_alice", pending)

	var pliMu sync.Mutex
	plis := map[string]int{}
	pli := func(sid string) func() {
		return func() { pliMu.Lock(); plis[sid]++; pliMu.Unlock() }
	}
	vo.trackSubscribed("TR_alice", pli("TR_alice"))
	pliMu.Lock()
	assert.Equal(t, 1, plis["TR_alice"], "keyframe asked as soon as the pending track is subscribed")
	pliMu.Unlock()
	require.NoError(t, vo.fw.WriteRTP("TR_alice", vpkt(1, 0, testKeyframe)))

	// Bob speaks, past the dwell time.
	now = now.Add(2 * time.Hour)
	vo.activeSpeakers([]string{"bob"})
	assert.True(t, bob.isSubscribed())
	vo.trackSubscribed("TR_bob", pli("TR_bob"))
	cur, pending := vo.fw.Current()
	assert.Equal(t, "TR_alice", cur, "alice stays until bob's keyframe")
	assert.Equal(t, "TR_bob", pending)

	require.NoError(t, vo.fw.WriteRTP("TR_bob", vpkt(50, 0, testKeyframe)))
	cur, _ = vo.fw.Current()
	assert.Equal(t, "TR_bob", cur)
	assert.False(t, alice.isSubscribed(), "previous speaker unsubscribed after the switch")

	// A keyframe request from the SIP endpoint reaches bob's publisher.
	vo.fw.RequestKeyframe()
	pliMu.Lock()
	assert.Equal(t, 2, plis["TR_bob"])
	pliMu.Unlock()

	// Bob leaves: back to alice.
	vo.removeParticipant("bob")
	assert.True(t, alice.isSubscribed())
	_, pending = vo.fw.Current()
	assert.Equal(t, "TR_alice", pending)

	// Alice unpublishes: nothing left to show.
	vo.removeTrack("TR_alice")
	cur, pending = vo.fw.Current()
	assert.Empty(t, cur)
	assert.Empty(t, pending)
}

func TestRoomVideoOutDwell(t *testing.T) {
	vo := newRoomVideoOut(logger.NewTestLogger(t), &fakeVideoOut{}, livekit.VideoQuality_HIGH, nil)
	vo.dwell = 500 * time.Millisecond
	defer vo.close()

	alice, bob := camera("TR_alice"), camera("TR_bob")
	vo.addTrack(alice, "alice")
	vo.addTrack(bob, "bob")
	vo.activeSpeakers([]string{"alice"})

	// Bob speaks right after the first switch: held back by the dwell time, then applied.
	vo.activeSpeakers([]string{"bob"})
	assert.False(t, bob.isSubscribed(), "too soon")
	require.Eventually(t, func() bool {
		_, pending := vo.fw.Current()
		return pending == "TR_bob"
	}, 2*time.Second, 5*time.Millisecond, "applied once the dwell time is over")
	assert.True(t, bob.isSubscribed())

	// Silence keeps the current speaker.
	vo.activeSpeakers(nil)
	_, pending := vo.fw.Current()
	assert.Equal(t, "TR_bob", pending)
}

func TestVideoQualityFor(t *testing.T) {
	conf := func(plid string, maxFS int, bps uint64) *VideoConfig {
		return &VideoConfig{Params: H264Params{ProfileLevelID: plid, MaxFS: maxFS}, PeerBitrate: bps}
	}
	assert.Equal(t, livekit.VideoQuality_HIGH, videoQualityFor(conf("42e01f", 0, 0)), "level 3.1 = 720p")
	assert.Equal(t, livekit.VideoQuality_HIGH, videoQualityFor(conf("428016", 8160, 6_000_000)), "Cisco: level 2.2 raised by max-fs")
	assert.Equal(t, livekit.VideoQuality_MEDIUM, videoQualityFor(conf("428016", 0, 0)), "level 2.2 = 720x576")
	assert.Equal(t, livekit.VideoQuality_MEDIUM, videoQualityFor(conf("42e01f", 0, 512_000)), "bandwidth-limited")
	assert.Equal(t, livekit.VideoQuality_LOW, videoQualityFor(conf("42e00d", 0, 0)), "level 1.3 = CIF")
	assert.Equal(t, livekit.VideoQuality_LOW, videoQualityFor(conf("42e01f", 0, 128_000)))
}

// fakeComposite stands in for the room's composed pictures.
type fakeComposite struct {
	mu       sync.Mutex
	starts   int
	stops    int
	running  map[videomix.View]bool
	onPacket map[videomix.View]func(*rtp.Packet)
}

func (c *fakeComposite) start(view videomix.View, onPacket func(*rtp.Packet)) (func(), func(), error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.running == nil {
		c.running = make(map[videomix.View]bool)
		c.onPacket = make(map[videomix.View]func(*rtp.Packet))
	}
	c.starts++
	c.running[view] = true
	c.onPacket[view] = onPacket
	return func() {}, func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.stops++
		delete(c.running, view)
	}, nil
}

func (c *fakeComposite) isRunning(view videomix.View) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.running[view]
}

// viewKeyframe sends a keyframe of one composed picture.
func (c *fakeComposite) viewKeyframe(view videomix.View, seq uint16) {
	c.mu.Lock()
	fn := c.onPacket[view]
	c.mu.Unlock()
	fn(vpkt(seq, uint32(seq)*3000, testKeyframe))
}

func (c *fakeComposite) counts() (starts, stops int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.starts, c.stops
}

// keyframe sends a keyframe of the room picture, so a pending switch to it takes effect.
func (c *fakeComposite) keyframe(seq uint16) { c.viewKeyframe(videomix.View{}, seq) }

func pending(vo *roomVideoOut) string {
	_, p := vo.fw.Current()
	return p
}

func current(vo *roomVideoOut) string {
	c, _ := vo.fw.Current()
	return c
}

func TestRoomVideoOutCameraOffAndScreenShare(t *testing.T) {
	comp := &fakeComposite{}
	vo := newRoomVideoOut(logger.NewTestLogger(t), &fakeVideoOut{}, livekit.VideoQuality_HIGH, comp.start)
	now := time.Unix(1000, 0)
	vo.now = func() time.Time { return now }
	vo.dwell = time.Hour
	vo.linger = 50 * time.Millisecond
	defer vo.close()

	alice, bob := camera("TR_alice"), camera("TR_bob")
	vo.addTrack(alice, "alice")
	vo.addTrack(bob, "bob")
	require.NoError(t, vo.fw.WriteRTP("TR_alice", vpkt(1, 0, testKeyframe)))
	now = now.Add(2 * time.Hour)
	vo.activeSpeakers([]string{"bob"})
	require.NoError(t, vo.fw.WriteRTP("TR_bob", vpkt(1, 0, testKeyframe)))
	require.Equal(t, "TR_bob", current(vo))

	// Bob turns his camera off: alice, whose camera is on, is shown right away (no dwell).
	vo.setMuted("TR_bob", true)
	assert.Equal(t, "TR_alice", pending(vo))
	assert.True(t, alice.isSubscribed())
	require.NoError(t, vo.fw.WriteRTP("TR_alice", vpkt(2, 3000, testKeyframe)))
	assert.Equal(t, "TR_alice", current(vo))

	// Bob is still the latest speaker, but with his camera off he is not chosen.
	vo.activeSpeakers([]string{"bob"})
	assert.Equal(t, "TR_alice", current(vo))
	assert.Empty(t, pending(vo))

	// Every camera off: the composed picture (black) replaces the frozen camera.
	vo.setMuted("TR_alice", true)
	assert.Equal(t, compositeSourceID, pending(vo))
	starts, _ := comp.counts()
	assert.Equal(t, 1, starts)
	comp.keyframe(1)
	assert.Equal(t, compositeSourceID, current(vo))

	// Alice turns her camera back on: shown again at once.
	vo.setMuted("TR_alice", false)
	assert.Equal(t, "TR_alice", pending(vo))
	require.NoError(t, vo.fw.WriteRTP("TR_alice", vpkt(3, 6000, testKeyframe)))
	assert.Equal(t, "TR_alice", current(vo))
	require.Eventually(t, func() bool { _, stops := comp.counts(); return stops == 1 }, time.Second, 5*time.Millisecond,
		"the composed picture stops after lingering unused")

	// A screen share takes over immediately, through the composed picture.
	share := &fakeVideoPub{sid: "TR_share", mime: "video/VP9", source: livekit.TrackSource_SCREEN_SHARE}
	vo.addTrack(share, "bob")
	assert.Equal(t, compositeSourceID, pending(vo))
	assert.False(t, share.isSubscribed(), "the hub decodes the share, not the forwarder")
	starts, _ = comp.counts()
	assert.Equal(t, 2, starts)
	comp.keyframe(2)
	assert.Equal(t, compositeSourceID, current(vo))

	// Speakers do not interrupt the share.
	vo.setMuted("TR_bob", false)
	vo.activeSpeakers([]string{"bob"})
	assert.Equal(t, compositeSourceID, current(vo))
	assert.Empty(t, pending(vo))

	// The share stops: back to the speaker's camera.
	vo.removeTrack("TR_share")
	assert.Equal(t, "TR_bob", pending(vo))
}

func TestRoomVideoOutCameraOffWithoutComposition(t *testing.T) {
	vo := newRoomVideoOut(logger.NewTestLogger(t), &fakeVideoOut{}, livekit.VideoQuality_HIGH, nil)
	now := time.Unix(1000, 0)
	vo.now = func() time.Time { return now }
	vo.dwell = time.Hour
	defer vo.close()

	alice, bob := camera("TR_alice"), camera("TR_bob")
	bob.muted = true // joined with the camera off
	vo.addTrack(alice, "alice")
	vo.addTrack(bob, "bob")
	require.NoError(t, vo.fw.WriteRTP("TR_alice", vpkt(1, 0, testKeyframe)))
	vo.activeSpeakers([]string{"bob"})
	assert.Equal(t, "TR_alice", current(vo), "a speaker with the camera off is not shown")
	assert.False(t, bob.isSubscribed())

	now = now.Add(2 * time.Hour) // past the dwell time between two cameras that are on
	vo.setMuted("TR_bob", false)
	assert.Equal(t, "TR_bob", pending(vo), "turned on, the latest speaker is shown")

	// All cameras off and nothing to compose: the last picture stays.
	vo.setMuted("TR_alice", true)
	vo.setMuted("TR_bob", true)
	assert.Equal(t, "TR_bob", pending(vo))

	share := &fakeVideoPub{sid: "TR_share", mime: "video/H264", source: livekit.TrackSource_SCREEN_SHARE}
	vo.addTrack(share, "alice")
	assert.False(t, share.isSubscribed(), "shares need composition")
}

func TestRoomVideoOutTranscodesVP8Speaker(t *testing.T) {
	comp := &fakeComposite{}
	vo := newRoomVideoOut(logger.NewTestLogger(t), &fakeVideoOut{}, livekit.VideoQuality_HIGH, comp.start)
	now := time.Unix(1000, 0)
	vo.now = func() time.Time { return now }
	vo.dwell = time.Hour
	vo.linger = 50 * time.Millisecond
	defer vo.close()

	alice := camera("TR_alice")
	carol := &fakeVideoPub{sid: "TR_carol", mime: "video/VP8", source: livekit.TrackSource_CAMERA}
	dave := &fakeVideoPub{sid: "TR_dave", mime: "video/VP9", source: livekit.TrackSource_CAMERA}
	vo.addTrack(alice, "alice")
	vo.addTrack(carol, "carol")
	vo.addTrack(dave, "dave")
	require.NoError(t, vo.fw.WriteRTP("TR_alice", vpkt(1, 0, testKeyframe)))
	require.Equal(t, "TR_alice", current(vo))

	// Carol (VP8) speaks: her camera is shown transcoded, through a solo view.
	now = now.Add(2 * time.Hour)
	vo.activeSpeakers([]string{"carol"})
	carolView := videomix.View{Solo: "TR_carol"}
	assert.Equal(t, soloSourceID("TR_carol"), pending(vo))
	assert.True(t, comp.isRunning(carolView))
	assert.False(t, carol.isSubscribed(), "the hub decodes it, not the forwarder")
	comp.viewKeyframe(carolView, 1)
	assert.Equal(t, soloSourceID("TR_carol"), current(vo))
	assert.False(t, alice.isSubscribed(), "the forwarded camera is released")

	// Dave (VP9) speaks: another solo view; carol's lingers, then stops.
	now = now.Add(2 * time.Hour)
	vo.activeSpeakers([]string{"dave"})
	daveView := videomix.View{Solo: "TR_dave"}
	comp.viewKeyframe(daveView, 1)
	assert.Equal(t, soloSourceID("TR_dave"), current(vo))
	require.Eventually(t, func() bool { return !comp.isRunning(carolView) }, time.Second, 5*time.Millisecond)

	// Back to alice (H.264): forwarded again, no transcoding.
	now = now.Add(2 * time.Hour)
	vo.activeSpeakers([]string{"alice"})
	assert.Equal(t, "TR_alice", pending(vo))
	require.NoError(t, vo.fw.WriteRTP("TR_alice", vpkt(2, 3000, testKeyframe)))
	assert.Equal(t, "TR_alice", current(vo))
	require.Eventually(t, func() bool { return !comp.isRunning(daveView) }, time.Second, 5*time.Millisecond)

	// Dave turns his camera off while speaking: not chosen.
	vo.setMuted("TR_dave", true)
	now = now.Add(2 * time.Hour)
	vo.activeSpeakers([]string{"dave"})
	assert.Equal(t, "TR_alice", current(vo))
	assert.Empty(t, pending(vo))
}

// TestRoomVideoOutAuto: layout auto forwards the other side's camera in a 1:1 call, whether that
// side is a SIP/H.323 endpoint or a WebRTC user, and sends the grid while 3 or more people are in
// the room. Agents, egress and ingress do not count.
func TestRoomVideoOutAuto(t *testing.T) {
	comp := &fakeComposite{}
	vo := newRoomVideoOut(logger.NewTestLogger(t), &fakeVideoOut{}, livekit.VideoQuality_HIGH, comp.start)
	vo.gridWhenGroup = true
	vo.linger = 50 * time.Millisecond
	defer vo.close()

	// 1:1 with another endpoint: its H.264 camera is forwarded, nothing is composed.
	poly := camera("TR_poly")
	vo.addTrack(poly, "sip_52798953")
	vo.participantJoined("sip_52798953", true)
	require.NoError(t, vo.fw.WriteRTP("TR_poly", vpkt(1, 0, testKeyframe)))
	require.Equal(t, "TR_poly", current(vo))
	starts, _ := comp.counts()
	require.Zero(t, starts)

	// An agent joins: still 1:1, still forwarded.
	vo.participantJoined("agent-1", false)
	assert.Empty(t, pending(vo))
	assert.Equal(t, "TR_poly", current(vo))

	// A browser user joins (camera off): 3 people, the grid.
	vo.participantJoined("alice", true)
	assert.Equal(t, compositeSourceID, pending(vo))
	comp.keyframe(1)
	assert.Equal(t, compositeSourceID, current(vo))

	// Speakers do not take the picture away from the grid while 3 people are there.
	vo.activeSpeakers([]string{"sip_52798953"})
	assert.Equal(t, compositeSourceID, current(vo))
	assert.Empty(t, pending(vo))

	// She leaves: 1:1 again, back to forwarding, and the grid stops after lingering.
	vo.removeParticipant("alice")
	assert.Equal(t, "TR_poly", pending(vo))
	require.NoError(t, vo.fw.WriteRTP("TR_poly", vpkt(2, 3000, testKeyframe)))
	assert.Equal(t, "TR_poly", current(vo))
	require.Eventually(t, func() bool { _, stops := comp.counts(); return stops == 1 }, time.Second, 5*time.Millisecond)
}

// TestRoomVideoOutAutoWebRTC1to1: an endpoint alone with one WebRTC user forwards that user's
// camera; a second endpoint joining makes 3 people and the grid.
func TestRoomVideoOutAutoWebRTC1to1(t *testing.T) {
	comp := &fakeComposite{}
	vo := newRoomVideoOut(logger.NewTestLogger(t), &fakeVideoOut{}, livekit.VideoQuality_HIGH, comp.start)
	vo.gridWhenGroup = true
	defer vo.close()

	vo.addTrack(camera("TR_alice"), "alice")
	vo.participantJoined("alice", true)
	require.NoError(t, vo.fw.WriteRTP("TR_alice", vpkt(1, 0, testKeyframe)))
	require.Equal(t, "TR_alice", current(vo))
	starts, _ := comp.counts()
	require.Zero(t, starts)

	// Another SIP/H.323 endpoint joins: the grid.
	vo.participantJoined("sip_100", true)
	assert.Equal(t, compositeSourceID, pending(vo))
}

// Without gridWhenGroup (layout speaker), a group changes nothing.
func TestRoomVideoOutSpeakerIgnoresGroups(t *testing.T) {
	comp := &fakeComposite{}
	vo := newRoomVideoOut(logger.NewTestLogger(t), &fakeVideoOut{}, livekit.VideoQuality_HIGH, comp.start)
	defer vo.close()
	vo.participantJoined("sip_52798953", true)
	vo.addTrack(camera("TR_poly"), "sip_52798953")
	require.NoError(t, vo.fw.WriteRTP("TR_poly", vpkt(1, 0, testKeyframe)))
	vo.participantJoined("alice", true)
	vo.participantJoined("bob", true)
	assert.Empty(t, pending(vo))
	assert.Equal(t, "TR_poly", current(vo))
}
