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
		h = &videoHub{
			log:    log.WithComponent("video-hub").WithValues("room", target.Room),
			target: target,
			tracks: make(map[string]*hubTrack),
			people: make(map[string]hubPerson),
			views:  make(map[videomix.View]int),
			done:   make(chan struct{}),
		}
		mconf.Log = log
		// Who is on a grid tile decides which cameras are decoded.
		mconf.OnLayout = h.refresh
		mixer, err := r.newMixer(mconf)
		if err != nil {
			return nil, nil, err
		}
		h.mixer = mixer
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
	SetSubscribed(bool) error
	SetVideoQuality(livekit.VideoQuality) error
}

// hubTrack is a room video track fed to the mixer.
type hubTrack struct {
	pub        hubPub
	owner      string // identity of the publisher
	kind       videomix.InputKind
	muted      bool
	subscribed bool
	lastKF     time.Time
	pli        func() // asks the publisher for a keyframe; set while the track is fed
	feedGen    int    // counts feeds, so a stale feed does not remove its successor's input
}

// hubPerson is a room participant as the grid names it.
type hubPerson struct {
	name   string
	person bool // a SIP/H.323 endpoint or a WebRTC user: a tile even with the camera off
}

// videoHub composes one room's video: a hidden subscriber feeding a videomix.Mixer.
type videoHub struct {
	log    logger.Logger
	target videoHubTarget
	mixer  videomix.Mixer
	refs   int // guarded by videoHubs.mu

	mu     sync.Mutex
	room   hubRoom
	tracks map[string]*hubTrack  // by track SID
	people map[string]hubPerson  // room participants, by identity
	views  map[videomix.View]int // outputs per view; they decide which tracks are subscribed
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
		OnParticipantConnected: func(rp *lksdk.RemoteParticipant) {
			h.participantJoined(rp.Identity(), rp.Name(), countsForLayout(rp.Kind()))
		},
		OnParticipantDisconnected: func(rp *lksdk.RemoteParticipant) {
			h.participantLeft(rp.Identity())
		},
		OnActiveSpeakersChanged: func(ps []lksdk.Participant) {
			ids := make([]string, 0, len(ps))
			for _, p := range ps {
				ids = append(ids, p.Identity())
			}
			h.mixer.SetActiveSpeakers(ids)
		},
		ParticipantCallback: lksdk.ParticipantCallback{
			OnMetadataChanged: func(_ string, p lksdk.Participant) {
				// Participant updates carry name changes too.
				if rp, ok := p.(*lksdk.RemoteParticipant); ok {
					h.participantJoined(rp.Identity(), rp.Name(), countsForLayout(rp.Kind()))
				}
			},
			OnTrackPublished: func(pub *lksdk.RemoteTrackPublication, rp *lksdk.RemoteParticipant) {
				h.trackPublished(pub, rp.Identity())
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
		},
	}
	room, err := lksdk.ConnectToRoomWithToken(h.target.WsURL, token, cb, lksdk.WithAutoSubscribe(false))
	if err != nil {
		return nil, err
	}
	for _, rp := range room.GetRemoteParticipants() {
		h.participantJoined(rp.Identity(), rp.Name(), countsForLayout(rp.Kind()))
		for _, pub := range rp.TrackPublications() {
			if rpub, ok := pub.(*lksdk.RemoteTrackPublication); ok {
				h.trackPublished(rpub, rp.Identity())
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

// participantJoined records a participant, or its new name, for the grid.
func (h *videoHub) participantJoined(identity, name string, person bool) {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	h.people[identity] = hubPerson{name: name, person: person}
	p := h.participantLocked(identity)
	h.mu.Unlock()
	h.mixer.SetParticipant(p)
}

func (h *videoHub) participantLeft(identity string) {
	h.mu.Lock()
	delete(h.people, identity)
	h.mu.Unlock()
	h.mixer.RemoveParticipant(identity)
}

// participantLocked is a participant as the mixer sees it: Camera is set while one of its
// cameras is on.
// REQUIRES: h.mu held.
func (h *videoHub) participantLocked(identity string) videomix.Participant {
	pp := h.people[identity]
	p := videomix.Participant{Identity: identity, Name: pp.name, Person: pp.person}
	for _, t := range h.tracks {
		if t.owner == identity && t.kind == videomix.InputCamera && !t.muted {
			p.Camera = true
		}
	}
	return p
}

// cameraChanged tells the mixer that a participant's camera was published, turned on or off, or removed.
func (h *videoHub) cameraChanged(identity string) {
	if identity == "" {
		return
	}
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	_, known := h.people[identity]
	p := h.participantLocked(identity)
	h.mu.Unlock()
	if known || p.Camera {
		h.mixer.SetParticipant(p)
	}
}

func (h *videoHub) trackPublished(pub *lksdk.RemoteTrackPublication, owner string) {
	_, kind, ok := composableCodec(pub.Kind(), pub.Source(), pub.MimeType())
	if !ok {
		return
	}
	h.mu.Lock()
	if h.closed || h.tracks[pub.SID()] != nil {
		h.mu.Unlock()
		return
	}
	h.tracks[pub.SID()] = &hubTrack{pub: pub, owner: owner, kind: kind, muted: pub.IsMuted()}
	h.mu.Unlock()
	h.cameraChanged(owner)
	h.refresh()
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
	pli, owner := t.pli, t.owner
	h.mu.Unlock()
	h.mixer.SetInputVisible(sid, !muted)
	h.cameraChanged(owner)
	if !muted && pli != nil {
		pli() // the decoder resumes at a keyframe
	}
	h.refresh()
}

func (h *videoHub) trackGone(sid string) {
	h.mu.Lock()
	t, ok := h.tracks[sid]
	delete(h.tracks, sid)
	h.mu.Unlock()
	if ok {
		h.mixer.RemoveInput(sid)
		h.cameraChanged(t.owner)
		h.refresh()
	}
}

// addOutput subscribes a call to one of the hub's composed pictures. The hub decodes only the
// tracks its views show: every track for a grid, one track for a solo view.
func (h *videoHub) addOutput(spec videomix.OutputSpec, view videomix.View, onPacket func(*rtp.Packet)) (videomix.Output, error) {
	out, err := h.mixer.AddOutput(spec, view, onPacket)
	if err != nil {
		return nil, err
	}
	h.mu.Lock()
	h.views[view]++
	h.mu.Unlock()
	h.refresh()
	return &hubOutput{Output: out, h: h, view: view}, nil
}

type hubOutput struct {
	videomix.Output
	h    *videoHub
	view videomix.View
	once sync.Once
}

func (o *hubOutput) Close() {
	o.once.Do(func() {
		o.Output.Close()
		h := o.h
		h.mu.Lock()
		if h.views[o.view]--; h.views[o.view] <= 0 {
			delete(h.views, o.view)
		}
		h.mu.Unlock()
		h.refresh()
	})
}

// trackNeeds reports which tracks the views show, and their simulcast layers.
// A grid (any view that is not solo) needs the cameras of the participants on its tiles (shown)
// and every screen share: a visible share is shown alone at full size, hiding the cameras,
// which then only need their smallest layer; otherwise cameras get the layer for the number
// of cameras on tiles. A solo view needs its one track at full size.
func trackNeeds(tracks map[string]*hubTrack, views map[videomix.View]int, shown map[string]bool) map[string]livekit.VideoQuality {
	grid := false
	solo := make(map[string]bool)
	for v := range views {
		if v.Solo != "" {
			solo[v.Solo] = true
		} else {
			grid = true
		}
	}
	sharing, cams := false, 0
	for _, t := range tracks {
		switch {
		case t.muted:
		case t.kind == videomix.InputScreen:
			sharing = true
		case shown[t.owner]:
			cams++
		}
	}
	camQ := gridQuality(cams)
	if sharing {
		camQ = livekit.VideoQuality_LOW
	}
	out := make(map[string]livekit.VideoQuality, len(tracks))
	for sid, t := range tracks {
		switch {
		case solo[sid], grid && t.kind == videomix.InputScreen:
			out[sid] = livekit.VideoQuality_HIGH
		case grid && shown[t.owner]:
			out[sid] = camQ
		}
	}
	return out
}

// refresh subscribes to the tracks the views need, at the right layer, and unsubscribes the rest.
func (h *videoHub) refresh() {
	type change struct {
		pub     hubPub
		sub     bool // subscription changes
		quality livekit.VideoQuality
		need    bool
	}
	shown := h.mixer.ShownParticipants()
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	needs := trackNeeds(h.tracks, h.views, shown)
	changes := make([]change, 0, len(h.tracks))
	for sid, t := range h.tracks {
		q, need := needs[sid]
		c := change{pub: t.pub, quality: q, need: need, sub: need != t.subscribed}
		t.subscribed = need
		changes = append(changes, c)
	}
	h.mu.Unlock()
	for _, c := range changes {
		if c.sub {
			if err := c.pub.SetSubscribed(c.need); err != nil {
				h.log.Warnw("cannot change room video subscription", err, "trackID", c.pub.SID(), "subscribe", c.need)
				continue
			}
		}
		if c.need {
			_ = c.pub.SetVideoQuality(c.quality)
		}
	}
}

// gridQuality picks the simulcast layer for n cameras on a grid: one fills the picture, up to
// four share it at half size, more get tiles of a third or less.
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
	muted, gen := false, 0
	if t := h.tracks[sid]; t != nil {
		t.pli = pli
		muted = t.muted
		t.feedGen++
		gen = t.feedGen
	}
	h.mu.Unlock()
	if muted {
		h.mixer.SetInputVisible(sid, false)
	}
	// When the track is unsubscribed (no view shows it) the read fails: stop decoding it,
	// unless a newer subscription already replaced this feed.
	defer func() {
		h.mu.Lock()
		t := h.tracks[sid]
		current := t != nil && t.feedGen == gen
		if current {
			t.pli = nil
		}
		h.mu.Unlock()
		if current {
			h.mixer.RemoveInput(sid)
		}
	}()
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
