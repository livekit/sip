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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/rtp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/livekit/protocol/auth"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
	lksdk "github.com/livekit/server-sdk-go/v2"

	"github.com/livekit/sip/pkg/config"
	"github.com/livekit/sip/pkg/videomix"
)

type fakeMixer struct {
	closed atomic.Bool

	mu       sync.Mutex
	hidden   map[string]bool
	people   map[string]videomix.Participant
	speakers []string
}

func (m *fakeMixer) SetParticipant(p videomix.Participant) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.people == nil {
		m.people = make(map[string]videomix.Participant)
	}
	m.people[p.Identity] = p
}

func (m *fakeMixer) RemoveParticipant(identity string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.people, identity)
}

func (m *fakeMixer) SetActiveSpeakers(ids []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.speakers = ids
}

// ShownParticipants: every person and camera fits on the grid.
func (m *fakeMixer) ShownParticipants() map[string]bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[string]bool)
	for id, p := range m.people {
		if p.Person || p.Camera {
			out[id] = true
		}
	}
	return out
}

func (m *fakeMixer) participant(identity string) (videomix.Participant, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.people[identity]
	return p, ok
}

func (m *fakeMixer) AddInput(string, videomix.InputInfo) (videomix.Input, error) { return nil, nil }
func (m *fakeMixer) RemoveInput(string)                                          {}
func (m *fakeMixer) SetInputVisible(id string, visible bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.hidden == nil {
		m.hidden = make(map[string]bool)
	}
	m.hidden[id] = !visible
}
func (m *fakeMixer) isHidden(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.hidden[id]
}
func (m *fakeMixer) AddOutput(videomix.OutputSpec, videomix.View, func(*rtp.Packet)) (videomix.Output, error) {
	return fakeOutput{}, nil
}

type fakeOutput struct{}

func (fakeOutput) Spec() videomix.OutputSpec { return videomix.OutputSpec{} }
func (fakeOutput) RequestKeyframe()          {}
func (fakeOutput) Close()                    {}
func (m *fakeMixer) Stats() videomix.Stats   { return videomix.Stats{} }
func (m *fakeMixer) Close()                  { m.closed.Store(true) }

type fakeHubRoom struct{ disconnected atomic.Bool }

func (r *fakeHubRoom) Disconnect() { r.disconnected.Store(true) }

func TestVideoHubsShareAndRelease(t *testing.T) {
	var (
		mu     sync.Mutex
		mixers []*fakeMixer
		rooms  []*fakeHubRoom
	)
	hubs := &videoHubs{
		newMixer: func(videomix.Config) (videomix.Mixer, error) {
			mu.Lock()
			defer mu.Unlock()
			m := &fakeMixer{}
			mixers = append(mixers, m)
			return m, nil
		},
		connect: func(*videoHub) (hubRoom, error) {
			mu.Lock()
			defer mu.Unlock()
			r := &fakeHubRoom{}
			rooms = append(rooms, r)
			return r, nil
		},
	}
	log := logger.NewTestLogger(t)
	roomA := videoHubTarget{WsURL: "ws://lk", Room: "a"}
	roomB := videoHubTarget{WsURL: "ws://lk", Room: "b"}

	h1, rel1, err := hubs.acquire(log, roomA, videomix.Config{})
	require.NoError(t, err)
	h2, rel2, err := hubs.acquire(log, roomA, videomix.Config{})
	require.NoError(t, err)
	assert.Same(t, h1, h2, "calls in one room share a hub")
	_, rel3, err := hubs.acquire(log, roomB, videomix.Config{})
	require.NoError(t, err)
	assert.Equal(t, 2, hubs.count())

	require.Eventually(t, func() bool { mu.Lock(); defer mu.Unlock(); return len(rooms) == 2 }, time.Second, 5*time.Millisecond)

	rel1()
	rel1() // idempotent
	assert.False(t, mixers[0].closed.Load(), "still used by the second call")
	rel2()
	assert.True(t, mixers[0].closed.Load(), "last call closes the hub")
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return rooms[0].disconnected.Load() || rooms[1].disconnected.Load()
	}, time.Second, 5*time.Millisecond)
	assert.Equal(t, 1, hubs.count())

	rel3()
	assert.Equal(t, 0, hubs.count())
}

func TestVideoHubConnectAfterClose(t *testing.T) {
	gate := make(chan struct{})
	room := &fakeHubRoom{}
	hubs := &videoHubs{
		newMixer: func(videomix.Config) (videomix.Mixer, error) { return &fakeMixer{}, nil },
		connect: func(*videoHub) (hubRoom, error) {
			<-gate // the room join is slow
			return room, nil
		},
	}
	_, release, err := hubs.acquire(logger.NewTestLogger(t), videoHubTarget{WsURL: "ws://lk", Room: "a"}, videomix.Config{})
	require.NoError(t, err)
	release() // the call ended before the hub joined
	close(gate)
	require.Eventually(t, room.disconnected.Load, time.Second, 5*time.Millisecond, "a late join is undone")
}

func TestHubToken(t *testing.T) {
	token, err := hubToken(videoHubTarget{Room: "meeting", APIKey: "key", APISecret: "secretsecretsecretsecretsecret12", NodeID: "node1"})
	require.NoError(t, err)
	v, err := auth.ParseAPIToken(token)
	require.NoError(t, err)
	_, claims, err := v.Verify("secretsecretsecretsecretsecret12")
	require.NoError(t, err)
	assert.Equal(t, "sip-video-node1", claims.Identity)
	g := claims.Video
	require.NotNil(t, g)
	assert.True(t, g.RoomJoin)
	assert.Equal(t, "meeting", g.Room)
	assert.True(t, g.Hidden, "invisible to other participants")
	assert.False(t, g.GetCanPublish())
	assert.True(t, g.GetCanSubscribe())
}

func TestCompositeSpec(t *testing.T) {
	cases := []struct {
		name string
		conf VideoConfig
		w, h int
		kbps int
		pm   int
	}{
		{"Cisco 1080p-capable", VideoConfig{Params: H264Params{ProfileLevelID: "428016", MaxFS: 8160, PacketizationMode: 1}, PeerBitrate: 6_000_000}, 1280, 720, 2048, 1},
		{"level 3.1, 768k link", VideoConfig{Params: H264Params{ProfileLevelID: "42e01f", PacketizationMode: 1}, PeerBitrate: 768_000}, 1280, 720, 768, 1},
		{"level 2.2", VideoConfig{Params: H264Params{ProfileLevelID: "428016"}}, 768, 432, 2048, 0},
		{"level 2.1", VideoConfig{Params: H264Params{ProfileLevelID: "428015"}}, 320, 180, 2048, 0},
		{"CIF", VideoConfig{Params: H264Params{ProfileLevelID: "42800d"}}, 320, 180, 2048, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := compositeSpec(&c.conf, 2048)
			assert.Equal(t, videomix.OutputSpec{Width: c.w, Height: c.h, BitrateKbps: c.kbps, PacketizationMode: c.pm}, s)
		})
	}
	assert.Equal(t, livekit.VideoQuality_HIGH, gridQuality(1))
	assert.Equal(t, livekit.VideoQuality_MEDIUM, gridQuality(4))
	assert.Equal(t, livekit.VideoQuality_LOW, gridQuality(9))
}

func TestVideoLayoutConfig(t *testing.T) {
	conf := &config.Config{}
	conf.Video.Enabled = true
	assert.Equal(t, VideoLayoutAuto, videoOptions(conf, nil).Layout, "default")
	conf.Video.Layout = "grid"
	conf.Video.Composite.Width = 960
	conf.Video.Composite.HWAccel = "vaapi"
	o := videoOptions(conf, nil)
	assert.Equal(t, VideoLayoutGrid, o.Layout)
	assert.Equal(t, 960, o.Mixer.Width)
	assert.Equal(t, videomix.HWAccelVAAPI, o.Mixer.HWAccel)
	conf.Video.Layout = "bogus"
	assert.Equal(t, VideoLayoutSpeaker, videoOptions(conf, nil).Layout)
}

func TestConnectCompositeWithoutGStreamer(t *testing.T) {
	if videomix.Available() {
		t.Skip("built with the gst tag")
	}
	_, err := connectComposite(logger.NewTestLogger(t), nil, nil, nil)
	assert.ErrorIs(t, err, videomix.ErrUnavailable, "callers fall back to forwarding")
}

func TestComposableCodec(t *testing.T) {
	video := lksdk.TrackKindVideo
	for _, c := range []struct {
		source livekit.TrackSource
		mime   string
		codec  videomix.Codec
		kind   videomix.InputKind
	}{
		{livekit.TrackSource_CAMERA, "video/H264", videomix.CodecH264, videomix.InputCamera},
		{livekit.TrackSource_CAMERA, "video/VP8", videomix.CodecVP8, videomix.InputCamera},
		{livekit.TrackSource_SCREEN_SHARE, "video/VP9", videomix.CodecVP9, videomix.InputScreen},
		{livekit.TrackSource_SCREEN_SHARE, "video/h264", videomix.CodecH264, videomix.InputScreen},
	} {
		codec, kind, ok := composableCodec(video, c.source, c.mime)
		assert.True(t, ok, c.mime)
		assert.Equal(t, c.codec, codec)
		assert.Equal(t, c.kind, kind)
	}
	_, _, ok := composableCodec(video, livekit.TrackSource_CAMERA, "video/AV1")
	assert.False(t, ok, "no AV1 decoder")
	_, _, ok = composableCodec(lksdk.TrackKindAudio, livekit.TrackSource_MICROPHONE, "audio/opus")
	assert.False(t, ok)
	_, _, ok = composableCodec(video, livekit.TrackSource_SCREEN_SHARE_AUDIO, "video/H264")
	assert.False(t, ok)
}

func TestTrackNeeds(t *testing.T) {
	cam := func(owner string) *hubTrack { return &hubTrack{owner: owner, kind: videomix.InputCamera} }
	tracks := map[string]*hubTrack{"a": cam("pa"), "b": cam("pb")}
	grid := map[videomix.View]int{{Exclude: "poly"}: 1}
	shown := map[string]bool{"pa": true, "pb": true}

	assert.Empty(t, trackNeeds(tracks, nil, shown), "no view: nothing subscribed")
	assert.Equal(t, map[string]livekit.VideoQuality{"a": livekit.VideoQuality_MEDIUM, "b": livekit.VideoQuality_MEDIUM}, trackNeeds(tracks, grid, shown))

	// Only cameras of participants on a tile are decoded.
	assert.Equal(t, map[string]livekit.VideoQuality{"a": livekit.VideoQuality_HIGH}, trackNeeds(tracks, grid, map[string]bool{"pa": true}),
		"pb has no tile: not decoded, and pa's camera alone fills the picture")

	tracks["b"].muted = true
	assert.Equal(t, livekit.VideoQuality_HIGH, trackNeeds(tracks, grid, shown)["a"], "one camera on fills the picture")

	tracks["s"] = &hubTrack{owner: "pc", kind: videomix.InputScreen}
	q := trackNeeds(tracks, grid, shown)
	assert.Equal(t, livekit.VideoQuality_HIGH, q["s"], "the share is shown full size")
	assert.Equal(t, livekit.VideoQuality_LOW, q["a"], "cameras are hidden while sharing")

	tracks["s"].muted = true
	assert.Equal(t, livekit.VideoQuality_HIGH, trackNeeds(tracks, grid, shown)["a"], "a paused share does not hide cameras")

	// A solo view needs only its track, at full size.
	solo := map[videomix.View]int{{Solo: "b"}: 1}
	assert.Equal(t, map[string]livekit.VideoQuality{"b": livekit.VideoQuality_HIGH}, trackNeeds(tracks, solo, shown))
	both := map[videomix.View]int{{Solo: "b"}: 1, {Exclude: "poly"}: 2}
	assert.Equal(t, livekit.VideoQuality_HIGH, trackNeeds(tracks, both, shown)["b"], "the larger need wins")
	assert.Len(t, trackNeeds(tracks, both, shown), 3)
}

func TestVideoHubSubscribesForViews(t *testing.T) {
	mixer := &fakeMixer{}
	h := &videoHub{
		log:    logger.NewTestLogger(t),
		mixer:  mixer,
		tracks: make(map[string]*hubTrack),
		views:  make(map[videomix.View]int),
		done:   make(chan struct{}),
	}
	h.people = make(map[string]hubPerson)
	a, b := camera("TR_a"), camera("TR_b")
	h.tracks["TR_a"] = &hubTrack{pub: a, owner: "pa", kind: videomix.InputCamera}
	h.tracks["TR_b"] = &hubTrack{pub: b, owner: "pb", kind: videomix.InputCamera}
	h.cameraChanged("pa")
	h.cameraChanged("pb")
	h.refresh()
	assert.False(t, a.isSubscribed(), "nothing is decoded without an output")

	solo, err := h.addOutput(videomix.OutputSpec{}, videomix.View{Solo: "TR_b"}, func(*rtp.Packet) {})
	require.NoError(t, err)
	assert.False(t, a.isSubscribed())
	assert.True(t, b.isSubscribed(), "a solo view decodes only its camera")

	grid, err := h.addOutput(videomix.OutputSpec{}, videomix.View{Exclude: "poly"}, func(*rtp.Packet) {})
	require.NoError(t, err)
	assert.True(t, a.isSubscribed(), "a grid decodes every camera")

	grid.Close()
	grid.Close() // idempotent
	assert.False(t, a.isSubscribed())
	assert.True(t, b.isSubscribed())
	solo.Close()
	assert.False(t, b.isSubscribed())
	assert.Empty(t, h.views)
}

func TestVideoHubTrackMuted(t *testing.T) {
	mixer := &fakeMixer{}
	h := &videoHub{
		log:    logger.NewTestLogger(t),
		mixer:  mixer,
		tracks: make(map[string]*hubTrack),
		people: make(map[string]hubPerson),
		views:  map[videomix.View]int{{}: 1},
		done:   make(chan struct{}),
	}
	h.participantJoined("alice", "Alice", true)
	pub := camera("TR_cam")
	plis := 0
	h.tracks["TR_cam"] = &hubTrack{pub: pub, owner: "alice", kind: videomix.InputCamera, pli: func() { plis++ }}

	h.trackMuted("TR_cam", true)
	assert.True(t, mixer.isHidden("TR_cam"), "a camera turned off leaves the picture")
	assert.Zero(t, plis)
	p, _ := mixer.participant("alice")
	assert.Equal(t, videomix.Participant{Identity: "alice", Name: "Alice", Person: true}, p, "her tile shows initials")

	h.trackMuted("TR_cam", false)
	assert.False(t, mixer.isHidden("TR_cam"))
	assert.Equal(t, 1, plis, "turned back on, it is decoded from a keyframe")
	assert.Equal(t, livekit.VideoQuality_HIGH, pub.quality)
	p, _ = mixer.participant("alice")
	assert.True(t, p.Camera)

	h.trackMuted("TR_unknown", true)
	assert.False(t, mixer.isHidden("TR_unknown"))
}

func TestVideoHubParticipants(t *testing.T) {
	mixer := &fakeMixer{}
	h := &videoHub{
		log:    logger.NewTestLogger(t),
		mixer:  mixer,
		tracks: make(map[string]*hubTrack),
		people: make(map[string]hubPerson),
		views:  map[videomix.View]int{{Exclude: "sip_61"}: 1},
		done:   make(chan struct{}),
	}
	h.participantJoined("sip_61", "Phone 61", true)
	h.participantJoined("bob", "Bob", true)
	h.participantJoined("agent", "Assistant", false)
	p, ok := mixer.participant("bob")
	require.True(t, ok)
	assert.Equal(t, videomix.Participant{Identity: "bob", Name: "Bob", Person: true}, p, "camera off")

	// The agent publishes a camera: Camera is set, and its camera is decoded.
	pub := camera("TR_agent")
	h.mu.Lock()
	h.tracks["TR_agent"] = &hubTrack{pub: pub, owner: "agent", kind: videomix.InputCamera}
	h.mu.Unlock()
	h.cameraChanged("agent")
	p, _ = mixer.participant("agent")
	assert.True(t, p.Camera)
	h.refresh()
	assert.True(t, pub.isSubscribed())

	// A rename updates the tile.
	h.participantJoined("bob", "Robert", true)
	p, _ = mixer.participant("bob")
	assert.Equal(t, "Robert", p.Name)

	h.participantLeft("bob")
	_, ok = mixer.participant("bob")
	assert.False(t, ok)
}
