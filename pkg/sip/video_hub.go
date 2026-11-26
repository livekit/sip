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
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"

	"github.com/livekit/protocol/auth"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
	lksdk "github.com/livekit/server-sdk-go/v2"

	"github.com/livekit/sip/pkg/videomix"
)

// hubKeyframeInterval rate-limits keyframe requests a hub sends to one room publisher.
const hubKeyframeInterval = time.Second

// videoHubTarget identifies the room a hub composes.
type videoHubTarget struct {
	WsURL     string
	Room      string
	APIKey    string
	APISecret string
	NodeID    string
}

func (t videoHubTarget) key() string { return t.WsURL + "|" + t.Room }

// videoHubs is the registry of composition hubs on this node: one per room, shared by every SIP
// call in that room that receives composed video.
type videoHubs struct {
	mu   sync.Mutex
	hubs map[string]*videoHub

	// newMixer and connect are replaced in tests.
	newMixer func(videomix.Config) (videomix.Mixer, error)
	connect  func(h *videoHub) (hubRoom, error)
}

// hubRoom is the hub's LiveKit connection.
type hubRoom interface {
	Disconnect()
}

var defaultVideoHubs = &videoHubs{
	newMixer: videomix.New,
	connect:  connectHubRoom,
}

// acquire returns the hub of a room, creating it on first use, and a release function.
// The mixer is created right away, so outputs can be added at once (black until inputs arrive);
// the room connection is made in the background so call setup does not wait for it.
func (r *videoHubs) acquire(log logger.Logger, target videoHubTarget, mconf videomix.Config) (*videoHub, func(), error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.hubs == nil {
		r.hubs = make(map[string]*videoHub)
	}
	key := target.key()
	h := r.hubs[key]
	if h == nil {
		mconf.Log = log
		mixer, err := r.newMixer(mconf)
		if err != nil {
			return nil, nil, err
		}
		h = &videoHub{
			log:    log.WithComponent("video-hub").WithValues("room", target.Room),
			target: target,
			mixer:  mixer,
			tracks: make(map[string]*hubTrack),
			done:   make(chan struct{}),
		}
		r.hubs[key] = h
		go h.run(r.connect)
	}
	h.refs++
	var once sync.Once
	release := func() { once.Do(func() { r.release(key, h) }) }
	return h, release, nil
}

func (r *videoHubs) release(key string, h *videoHub) {
	r.mu.Lock()
	h.refs--
	last := h.refs == 0
	if last && r.hubs[key] == h {
		delete(r.hubs, key)
	}
	r.mu.Unlock()
	if last {
		h.close()
	}
}

func (r *videoHubs) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.hubs)
}

// hubPub is the part of *lksdk.RemoteTrackPublication the hub keeps.
type hubPub interface {
	SID() string
	SetVideoQuality(livekit.VideoQuality) error
}

// hubTrack is a room video track fed to the mixer.
type hubTrack struct {
	pub    hubPub
	kind   videomix.InputKind
	muted  bool
	lastKF time.Time
	pli    func() // asks the publisher for a keyframe; set once the track is fed
}

// videoHub composes one room's video: a hidden subscriber feeding a videomix.Mixer.
type videoHub struct {
	log    logger.Logger
	target videoHubTarget
	mixer  videomix.Mixer
	refs   int // guarded by videoHubs.mu

	mu     sync.Mutex
	room   hubRoom
	tracks map[string]*hubTrack // by track SID
	closed bool
	done   chan struct{}
}

func (h *videoHub) run(connect func(*videoHub) (hubRoom, error)) {
	room, err := connect(h)
	h.mu.Lock()
	defer h.mu.Unlock()
	if err != nil {
		h.log.Warnw("cannot join room for video composition", err)
		return
	}
	if h.closed {
		room.Disconnect()
		return
	}
	h.room = room
	h.log.Infow("video composition joined room")
}

func (h *videoHub) close() {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	h.closed = true
	room := h.room
	h.mu.Unlock()
	close(h.done)
	if room != nil {
		room.Disconnect()
	}
	h.mixer.Close()
	h.log.Infow("video composition stopped")
}

// hubToken is a join token for the hub's hidden, subscribe-only participant.
func hubToken(t videoHubTarget) (string, error) {
	grant := &auth.VideoGrant{RoomJoin: true, Room: t.Room, Hidden: true}
	grant.SetCanPublish(false)
	grant.SetCanPublishData(false)
	grant.SetCanSubscribe(true)
	return auth.NewAccessToken(t.APIKey, t.APISecret).
		SetIdentity(fmt.Sprintf("sip-video-%s", t.NodeID)).
		SetName("SIP video").
		SetVideoGrant(grant).
		SetValidFor(24 * time.Hour).
		ToJWT()
}

func connectHubRoom(h *videoHub) (hubRoom, error) {
	token, err := hubToken(h.target)
	if err != nil {
		return nil, err
	}
	cb := &lksdk.RoomCallback{
		ParticipantCallback: lksdk.ParticipantCallback{
			OnTrackPublished: func(pub *lksdk.RemoteTrackPublication, rp *lksdk.RemoteParticipant) {
				h.trackPublished(pub)
			},
			OnTrackMuted: func(pub lksdk.TrackPublication, _ lksdk.Participant) {
				h.trackMuted(pub.SID(), true)
			},
			OnTrackUnmuted: func(pub lksdk.TrackPublication, _ lksdk.Participant) {
				h.trackMuted(pub.SID(), false)
			},
			OnTrackSubscribed: func(track *webrtc.TrackRemote, pub *lksdk.RemoteTrackPublication, rp *lksdk.RemoteParticipant) {
				go h.feed(track, pub, rp)
			},
			OnTrackUnpublished: func(pub *lksdk.RemoteTrackPublication, rp *lksdk.RemoteParticipant) {
				h.trackGone(pub.SID())
			},
			OnTrackUnsubscribed: func(track *webrtc.TrackRemote, pub *lksdk.RemoteTrackPublication, rp *lksdk.RemoteParticipant) {
				h.trackGone(pub.SID())
			},
		},
	}
	room, err := lksdk.ConnectToRoomWithToken(h.target.WsURL, token, cb, lksdk.WithAutoSubscribe(false))
	if err != nil {
		return nil, err
	}
	for _, rp := range room.GetRemoteParticipants() {
		for _, pub := range rp.TrackPublications() {
			if rpub, ok := pub.(*lksdk.RemoteTrackPublication); ok {
				h.trackPublished(rpub)
			}
		}
	}
	return room, nil
}

// composableCodec returns the mixer codec and kind of a room track. ok is false if it is not composed:
// only camera and screen share video in H.264, VP8 or VP9 is.
func composableCodec(kind lksdk.TrackKind, source livekit.TrackSource, mime string) (videomix.Codec, videomix.InputKind, bool) {
	if kind != lksdk.TrackKindVideo {
		return "", 0, false
	}
	var ik videomix.InputKind
	switch source {
	case livekit.TrackSource_CAMERA:
		ik = videomix.InputCamera
	case livekit.TrackSource_SCREEN_SHARE:
		ik = videomix.InputScreen
	default:
		return "", 0, false
	}
	switch strings.ToLower(mime) {
	case "video/h264":
		return videomix.CodecH264, ik, true
	case "video/vp8":
		return videomix.CodecVP8, ik, true
	case "video/vp9":
		return videomix.CodecVP9, ik, true
	}
	return "", 0, false
}

func (h *videoHub) trackPublished(pub *lksdk.RemoteTrackPublication) {
	_, kind, ok := composableCodec(pub.Kind(), pub.Source(), pub.MimeType())
	if !ok {
		return
	}
	h.mu.Lock()
	if h.closed || h.tracks[pub.SID()] != nil {
		h.mu.Unlock()
		return
	}
	h.tracks[pub.SID()] = &hubTrack{pub: pub, kind: kind, muted: pub.IsMuted()}
	h.mu.Unlock()
	if err := pub.SetSubscribed(true); err != nil {
		h.log.Warnw("cannot subscribe to room video", err, "trackID", pub.SID())
	}
	h.updateQuality()
}

// trackMuted shows or hides a track when its publisher turns it off or on.
func (h *videoHub) trackMuted(sid string, muted bool) {
	h.mu.Lock()
	t := h.tracks[sid]
	if t == nil || t.muted == muted {
		h.mu.Unlock()
		return
	}
	t.muted = muted
	pli := t.pli
	h.mu.Unlock()
	h.mixer.SetInputVisible(sid, !muted)
	if !muted && pli != nil {
		pli() // the decoder resumes at a keyframe
	}
	h.updateQuality()
}

func (h *videoHub) trackGone(sid string) {
	h.mu.Lock()
	_, ok := h.tracks[sid]
	delete(h.tracks, sid)
	h.mu.Unlock()
	if ok {
		h.mixer.RemoveInput(sid)
		h.updateQuality()
	}
}

// gridQuality picks the simulcast layer for n tiles in a grid: one tile fills the picture,
// up to four share it at half size, more get quarter-size tiles.
func gridQuality(n int) livekit.VideoQuality {
	switch {
	case n <= 1:
		return livekit.VideoQuality_HIGH
	case n <= 4:
		return livekit.VideoQuality_MEDIUM
	default:
		return livekit.VideoQuality_LOW
	}
}

// trackQualities picks the simulcast layer of each track: a visible screen share is shown
// alone at full size, hiding the cameras, which then only need their smallest layer.
// Otherwise cameras get the layer for the grid size of the visible cameras.
func trackQualities(tracks map[string]*hubTrack) map[string]livekit.VideoQuality {
	sharing, cams := false, 0
	for _, t := range tracks {
		switch {
		case t.muted:
		case t.kind == videomix.InputScreen:
			sharing = true
		default:
			cams++
		}
	}
	camQ := gridQuality(cams)
	if sharing {
		camQ = livekit.VideoQuality_LOW
	}
	out := make(map[string]livekit.VideoQuality, len(tracks))
	for sid, t := range tracks {
		if t.kind == videomix.InputScreen {
			out[sid] = livekit.VideoQuality_HIGH
		} else {
			out[sid] = camQ
		}
	}
	return out
}

func (h *videoHub) updateQuality() {
	h.mu.Lock()
	qs := trackQualities(h.tracks)
	pubs := make(map[string]hubPub, len(h.tracks))
	for sid, t := range h.tracks {
		pubs[sid] = t.pub
	}
	h.mu.Unlock()
	for sid, p := range pubs {
		_ = p.SetVideoQuality(qs[sid])
	}
}

// feed decodes a subscribed room track into the mixer until the track ends.
func (h *videoHub) feed(track *webrtc.TrackRemote, pub *lksdk.RemoteTrackPublication, rp *lksdk.RemoteParticipant) {
	codec, kind, ok := composableCodec(pub.Kind(), pub.Source(), track.Codec().MimeType)
	if !ok {
		return
	}
	sid := pub.SID()
	in, err := h.mixer.AddInput(sid, videomix.InputInfo{Owner: rp.Identity(), Kind: kind, Codec: codec})
	if err != nil {
		h.log.Warnw("cannot compose room video", err, "trackID", sid)
		return
	}
	ssrc := track.SSRC()
	pli := func() {
		h.mu.Lock()
		t := h.tracks[sid]
		now := time.Now()
		if t == nil || now.Sub(t.lastKF) < hubKeyframeInterval {
			h.mu.Unlock()
			return
		}
		t.lastKF = now
		h.mu.Unlock()
		rp.WritePLI(ssrc)
	}
	h.mu.Lock()
	muted := false
	if t := h.tracks[sid]; t != nil {
		t.pli = pli
		muted = t.muted
	}
	h.mu.Unlock()
	if muted {
		h.mixer.SetInputVisible(sid, false)
	}
	pli() // the decoder starts at a keyframe

	buf := make([]byte, videoMaxPacket)
	var (
		pkt     rtp.Packet
		lastSeq uint16
		haveSeq bool
	)
	for {
		n, _, err := track.Read(buf)
		if err != nil {
			return
		}
		if pkt.Unmarshal(buf[:n]) != nil || len(pkt.Payload) == 0 {
			continue
		}
		if haveSeq {
			if d := pkt.SequenceNumber - lastSeq; d > 1 && d < 0x8000 {
				pli() // loss corrupts the decoded picture until the next keyframe
			}
		}
		lastSeq, haveSeq = pkt.SequenceNumber, true
		_ = in.WriteRTP(&pkt)
	}
}

// compositeSpec maps what a SIP endpoint negotiated to a mixer output.
func compositeSpec(conf *VideoConfig, maxKbps int) videomix.OutputSpec {
	fs := conf.Params.MaxFS
	if fs == 0 {
		fs = h264LevelMaxFS[conf.Params.Level()]
	}
	var w, h int
	switch {
	case fs >= 3600: // 1280x720 = 3600 macroblocks
		w, h = 1280, 720
	case fs >= 1296: // 768x432
		w, h = 768, 432
	case fs >= 920: // 640x368 (360 rounded up to whole macroblocks)
		w, h = 640, 360
	default:
		w, h = 320, 180
	}
	kbps := maxKbps
	if conf.PeerBitrate > 0 {
		kbps = min(kbps, int(conf.PeerBitrate/1000))
	}
	return videomix.OutputSpec{Width: w, Height: h, BitrateKbps: kbps, PacketizationMode: conf.Params.PacketizationMode}
}
