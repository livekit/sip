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

	"github.com/livekit/sip/pkg/config"
	"github.com/livekit/sip/pkg/videomix"
)

type fakeMixer struct {
	closed atomic.Bool
}

func (m *fakeMixer) AddInput(string, videomix.Codec) (videomix.Input, error) { return nil, nil }
func (m *fakeMixer) RemoveInput(string)                                     {}
func (m *fakeMixer) AddOutput(spec videomix.OutputSpec, _ func(*rtp.Packet)) (videomix.Output, error) {
	return nil, nil
}
func (m *fakeMixer) Stats() videomix.Stats { return videomix.Stats{} }
func (m *fakeMixer) Close()                { m.closed.Store(true) }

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
	require.Eventually(t, func() bool { mu.Lock(); defer mu.Unlock(); return rooms[0].disconnected.Load() || rooms[1].disconnected.Load() }, time.Second, 5*time.Millisecond)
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
	assert.Equal(t, VideoLayoutSpeaker, videoOptions(conf, nil).Layout, "default")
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
