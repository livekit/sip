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
	"strings"
	"sync"
	"time"

	"github.com/pion/rtp"

	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
	lksdk "github.com/livekit/server-sdk-go/v2"

	"github.com/livekit/sip/pkg/videomix"
)

// defaultSpeakerDwell is the minimum time between active-speaker switches, so short interjections
// do not make the picture flap.
const defaultSpeakerDwell = 2 * time.Second

// compositeLinger is how long a composed picture stays subscribed after the forwarder switched
// away from it, so cameras turned off and on, a share stopped and restarted, or speakers taking
// turns do not restart it each time.
const compositeLinger = 30 * time.Second

// Forwarder sources of composed pictures, next to room track SIDs (which never start with NUL).
const (
	// compositeSourceID is the room without this call's own video: only the share while
	// someone shares, else the cameras that are on, else black.
	compositeSourceID = "\x00composite"
	soloSourcePrefix  = "\x00solo:"
)

// soloSourceID is the forwarder source of one room camera, transcoded.
func soloSourceID(sid string) string { return soloSourcePrefix + sid }

func isComposedSource(id string) bool { return strings.HasPrefix(id, "\x00") }

// composedView is the view a composed source shows. The starter fills in the call's identity
// to leave out of a view that is not solo.
func composedView(id string) videomix.View {
	if sid, ok := strings.CutPrefix(id, soloSourcePrefix); ok {
		return videomix.View{Solo: sid}
	}
	return videomix.View{}
}

// remoteVideoPub is the part of *lksdk.RemoteTrackPublication the video selector uses.
type remoteVideoPub interface {
	SID() string
	MimeType() string
	Source() livekit.TrackSource
	IsMuted() bool
	SetSubscribed(bool) error
	SetVideoQuality(livekit.VideoQuality) error
}

// compositeStarter subscribes to a composed picture of the room. A view that is not solo leaves
// out this call's own video. Packets go to onPacket until stop is called.
type compositeStarter func(view videomix.View, onPacket func(*rtp.Packet)) (requestKeyframe func(), stop func(), err error)

// composedSub is a running subscription to a composed picture.
type composedSub struct {
	kf     func()
	stop   func()
	linger *time.Timer
}

type roomVideoTrack struct {
	pub         remoteVideoPub
	identity    string
	source      livekit.TrackSource
	forwardable bool // an H.264 camera, sent without transcoding
	composable  bool // a camera the room compositor can decode (H.264, VP8, VP9)
	muted       bool
	subscribed  bool
	pli         func() // asks the publisher for a keyframe; set once subscribed
}

// roomVideoOut chooses what the SIP endpoint sees and feeds it to the forwarder.
//
// It follows the active speaker among cameras that are on. Cameras published in H.264 are
// forwarded without transcoding; at most the current and the incoming one are subscribed.
// When composition is available, a VP8 or VP9 camera is shown transcoded (a solo view of the
// room compositor), and the room's composed picture is shown while someone shares their
// screen (it then shows only the share) and when no camera is on (black).
type roomVideoOut struct {
	log     logger.Logger
	fw      *videoForwarder
	quality livekit.VideoQuality
	dwell   time.Duration
	linger  time.Duration
	now     func() time.Time

	mu       sync.Mutex
	tracks   map[string]*roomVideoTrack // by track SID
	order    []string                   // track SIDs in publish order
	speakers []string                   // participant identities, most recent speaker first
	target   string                     // camera track SID, or compositeSourceID, we want on screen
	switched time.Time                  // last time target changed
	timer    *time.Timer
	closed   bool
	// post holds calls into the forwarder and the SDK, queued under mu and run by unlock.
	// They call back into roomVideoOut, so they must not run while mu is held.
	post []func()

	// gridWhenGroup shows the composed picture while 3 or more people are in the room (this call
	// and at least 2 in people): layout auto. In a 1:1 call the other side's camera is forwarded.
	gridWhenGroup bool
	people        map[string]bool // identities of remote SIP/H.323 endpoints and WebRTC users

	// Composed pictures, used only when startComposite is set, by forwarder source ID.
	// compMu serializes starting and stopping them; comps is guarded by mu.
	startComposite compositeStarter
	compMu         sync.Mutex
	comps          map[string]*composedSub
}

// unlock releases mu, then runs the calls queued while it was held.
func (v *roomVideoOut) unlock() {
	post := v.post
	v.post = nil
	v.mu.Unlock()
	for _, fn := range post {
		fn()
	}
}

// later queues fn to run once mu is released.
// REQUIRES: v.mu held.
func (v *roomVideoOut) later(fn func()) {
	v.post = append(v.post, fn)
}

// newRoomVideoOut creates the selector. composite may be nil when composition is unavailable:
// only H.264 cameras are then shown, screen shares are not, and the last picture stays when
// no camera is on.
func newRoomVideoOut(log logger.Logger, out videoRTPWriter, quality livekit.VideoQuality, composite compositeStarter) *roomVideoOut {
	v := &roomVideoOut{
		log:            log.WithComponent("video-out"),
		quality:        quality,
		dwell:          defaultSpeakerDwell,
		linger:         compositeLinger,
		now:            time.Now,
		tracks:         make(map[string]*roomVideoTrack),
		people:         make(map[string]bool),
		comps:          make(map[string]*composedSub),
		startComposite: composite,
	}
	v.fw = newVideoForwarder(out, v.requestKeyframe, v.onSwitched)
	return v
}

// isForwardable reports whether a room track can be sent to SIP without transcoding.
func isForwardable(pub remoteVideoPub) bool {
	return pub.Source() == livekit.TrackSource_CAMERA && strings.EqualFold(pub.MimeType(), "video/h264")
}

// addTrack registers a published room video track: cameras and screen shares.
func (v *roomVideoOut) addTrack(pub remoteVideoPub, identity string) {
	src := pub.Source()
	if src != livekit.TrackSource_CAMERA && src != livekit.TrackSource_SCREEN_SHARE {
		return
	}
	fwd := isForwardable(pub)
	_, kind, composable := composableCodec(lksdk.TrackKindVideo, src, pub.MimeType())
	composable = composable && kind == videomix.InputCamera
	if !fwd {
		v.log.Debugw("room video track is only shown transcoded",
			"trackID", pub.SID(), "participant", identity, "mime", pub.MimeType(), "source", src.String())
	}
	v.mu.Lock()
	defer v.unlock()
	sid := pub.SID()
	if v.closed || v.tracks[sid] != nil {
		return
	}
	v.tracks[sid] = &roomVideoTrack{pub: pub, identity: identity, source: src, forwardable: fwd, composable: composable, muted: pub.IsMuted()}
	v.order = append(v.order, sid)
	v.selectLocked()
}

// setMuted records a track's publisher turning it off or on.
func (v *roomVideoOut) setMuted(sid string, muted bool) {
	v.mu.Lock()
	defer v.unlock()
	t := v.tracks[sid]
	if v.closed || t == nil || t.muted == muted {
		return
	}
	t.muted = muted
	v.log.Debugw("room video muted", "trackID", sid, "participant", t.identity, "muted", muted)
	v.selectLocked()
}

// removeTrack forgets an unpublished track.
func (v *roomVideoOut) removeTrack(sid string) {
	v.mu.Lock()
	defer v.unlock()
	v.removeLocked(sid)
}

// groupLocked reports whether 3 or more people are in the room: this call and 2 others.
// REQUIRES: v.mu held.
func (v *roomVideoOut) groupLocked() bool { return len(v.people) >= 2 }

// participantJoined records a participant in the room. Those that count are people: SIP/H.323
// endpoints and WebRTC users, not agents, egress or ingress.
func (v *roomVideoOut) participantJoined(identity string, counts bool) {
	if !counts {
		return
	}
	v.mu.Lock()
	defer v.unlock()
	if v.closed || v.people[identity] {
		return
	}
	v.people[identity] = true
	if v.gridWhenGroup && len(v.people) == 2 {
		v.log.Infow("3 or more people in the room: sending the grid", "participant", identity)
	}
	v.selectLocked()
}

// removeParticipant forgets every track of a participant that left.
func (v *roomVideoOut) removeParticipant(identity string) {
	v.mu.Lock()
	defer v.unlock()
	if v.people[identity] {
		delete(v.people, identity)
		if v.gridWhenGroup && len(v.people) == 1 {
			v.log.Infow("1:1 call: forwarding video", "left", identity)
		}
	}
	for _, sid := range slices.Clone(v.order) {
		if t := v.tracks[sid]; t != nil && t.identity == identity {
			v.removeLocked(sid)
		}
	}
	v.speakers = slices.DeleteFunc(v.speakers, func(s string) bool { return s == identity })
	v.selectLocked() // the room may be down to 1:1, with or without tracks
}

func (v *roomVideoOut) removeLocked(sid string) {
	if v.tracks[sid] == nil {
		return
	}
	delete(v.tracks, sid)
	v.order = slices.DeleteFunc(v.order, func(s string) bool { return s == sid })
	v.selectLocked() // a removed target is no longer a live camera, so it is replaced
}

// activeSpeakers updates the speaker order from the room's active-speaker event.
func (v *roomVideoOut) activeSpeakers(identities []string) {
	if len(identities) == 0 {
		return // silence: keep showing the last speaker
	}
	v.mu.Lock()
	defer v.unlock()
	if v.closed {
		return
	}
	// Speakers first, in the room's order (loudest first), then the previous order.
	order := slices.Clone(identities)
	for _, s := range v.speakers {
		if !slices.Contains(order, s) {
			order = append(order, s)
		}
	}
	v.speakers = order
	v.selectLocked()
}

// liveCameraLocked reports whether sid is a camera that is on and can be shown: forwarded,
// or transcoded when composition is available.
func (v *roomVideoOut) liveCameraLocked(sid string) bool {
	t := v.tracks[sid]
	return t != nil && !t.muted && (t.forwardable || (t.composable && v.startComposite != nil))
}

// sourceForLocked is the forwarder source that shows target: the camera itself when it can be
// forwarded, else its solo view.
func (v *roomVideoOut) sourceForLocked(target string) string {
	if t := v.tracks[target]; t != nil && !t.forwardable {
		return soloSourceID(target)
	}
	return target
}

// selectLocked decides what the endpoint should see:
//   - while anyone shares their screen, the composed picture (it shows only the share);
//   - with gridWhenGroup (layout auto), while 3 or more people are in the room, the composed picture;
//   - else the camera of the most recent speaker that has one on;
//   - else the current camera if still on, or the first camera that is on;
//   - else the composed picture (black).
//
// H.264 cameras are forwarded, others transcoded. Without composition, only H.264 cameras are
// shown, shares are ignored, and the last picture stays when no camera is on.
// REQUIRES: v.mu held.
func (v *roomVideoOut) selectLocked() {
	if v.closed {
		return
	}
	canCompose := v.startComposite != nil
	want := ""
	if canCompose && (v.sharingLocked() || v.gridWhenGroup && v.groupLocked()) {
		want = compositeSourceID
	}
	if want == "" {
		for _, identity := range v.speakers {
			if sid := v.cameraOfLocked(identity); sid != "" {
				want = sid
				break
			}
		}
	}
	if want == "" && v.liveCameraLocked(v.target) {
		return // nobody with video on spoke; keep the current picture
	}
	if want == "" {
		for _, sid := range v.order {
			if v.liveCameraLocked(sid) {
				want = sid
				break
			}
		}
	}
	if want == "" {
		if !canCompose {
			if v.target != "" && v.tracks[v.target] == nil {
				// The shown track is gone and nothing replaces it.
				v.target = ""
				v.later(func() { v.fw.SetSource("") })
			}
			return
		}
		want = compositeSourceID
	}
	if want == v.target {
		return
	}
	now := v.now()
	// The dwell time only holds back a switch between two cameras that are both on.
	if want != compositeSourceID && v.liveCameraLocked(v.target) {
		if wait := v.dwell - now.Sub(v.switched); wait > 0 {
			// Too soon after the last switch: re-evaluate when the dwell time is over.
			if v.timer == nil {
				v.timer = time.AfterFunc(wait, func() {
					v.mu.Lock()
					defer v.unlock()
					v.timer = nil
					v.selectLocked()
				})
			}
			return
		}
	}
	v.switchLocked(want, now)
}

func (v *roomVideoOut) sharingLocked() bool {
	for _, sid := range v.order {
		if t := v.tracks[sid]; t.source == livekit.TrackSource_SCREEN_SHARE && !t.muted {
			return true
		}
	}
	return false
}

// cameraOfLocked returns the camera of a participant, if it is on and can be shown.
func (v *roomVideoOut) cameraOfLocked(identity string) string {
	for _, sid := range v.order {
		if t := v.tracks[sid]; t.identity == identity && v.liveCameraLocked(sid) {
			return sid
		}
	}
	return ""
}

// switchLocked subscribes to what shows target and points the forwarder at it.
// REQUIRES: v.mu held.
func (v *roomVideoOut) switchLocked(target string, now time.Time) {
	v.target = target
	v.switched = now
	src := v.sourceForLocked(target)
	if isComposedSource(src) {
		identity := ""
		if t := v.tracks[target]; t != nil {
			identity = t.identity
		}
		v.later(func() {
			if err := v.ensureComposite(src); err != nil {
				v.log.Warnw("cannot send transcoded room video to SIP", err, "source", composedView(src).String())
				return
			}
			if identity != "" {
				v.log.Infow("switching SIP video", "trackID", target, "participant", identity, "transcoded", true)
			} else {
				v.log.Infow("switching SIP video to the composed picture")
			}
			v.fw.SetSource(src)
		})
		return
	}
	t := v.tracks[target]
	if t == nil {
		return
	}
	subscribe := !t.subscribed
	t.subscribed = true
	pub, quality, identity := t.pub, v.quality, t.identity
	v.later(func() {
		if subscribe {
			if err := pub.SetSubscribed(true); err != nil {
				v.log.Warnw("cannot subscribe to room video", err, "trackID", target)
				return
			}
		}
		if err := pub.SetVideoQuality(quality); err != nil {
			v.log.Debugw("cannot set video quality", "trackID", target, "error", err)
		}
		v.log.Infow("switching SIP video", "trackID", target, "participant", identity)
		v.fw.SetSource(target)
	})
}

// ensureComposite starts a composed picture if it is not running, and cancels a pending stop.
func (v *roomVideoOut) ensureComposite(src string) error {
	v.compMu.Lock()
	defer v.compMu.Unlock()
	v.mu.Lock()
	c, closed := v.comps[src], v.closed
	if c != nil && c.linger != nil {
		c.linger.Stop()
		c.linger = nil
	}
	v.mu.Unlock()
	if c != nil || closed {
		return nil
	}
	kf, stop, err := v.startComposite(composedView(src), func(p *rtp.Packet) {
		_ = v.fw.WriteRTP(src, p)
	})
	if err != nil {
		return err
	}
	v.mu.Lock()
	if v.closed {
		v.mu.Unlock()
		stop()
		return nil
	}
	v.comps[src] = &composedSub{kf: kf, stop: stop}
	v.mu.Unlock()
	return nil
}

// lingerLocked stops a composed picture after the linger time, unless it is shown again.
// REQUIRES: v.mu held.
func (v *roomVideoOut) lingerLocked(src string) {
	c := v.comps[src]
	if c == nil || c.linger != nil {
		return
	}
	c.linger = time.AfterFunc(v.linger, func() { v.stopCompositeIfUnused(src) })
}

func (v *roomVideoOut) stopCompositeIfUnused(src string) {
	v.compMu.Lock()
	defer v.compMu.Unlock()
	v.mu.Lock()
	c := v.comps[src]
	if c == nil {
		v.mu.Unlock()
		return
	}
	c.linger = nil
	cur, pending := v.fw.Current()
	if v.sourceForLocked(v.target) == src || cur == src || pending == src {
		v.mu.Unlock()
		return
	}
	delete(v.comps, src)
	v.mu.Unlock()
	c.stop()
	v.log.Debugw("stopped transcoded room video", "source", composedView(src).String())
}

// onSwitched runs when the forwarder starts sending a new source: the previous one is no longer needed.
func (v *roomVideoOut) onSwitched(prev, cur string) {
	if prev == "" || prev == cur {
		return
	}
	v.mu.Lock()
	defer v.unlock()
	if isComposedSource(prev) {
		if v.sourceForLocked(v.target) != prev {
			v.lingerLocked(prev)
		}
		return
	}
	t := v.tracks[prev]
	if t == nil || !t.subscribed || prev == v.target {
		return
	}
	t.subscribed = false
	t.pli = nil
	pub := t.pub
	v.later(func() {
		if err := pub.SetSubscribed(false); err != nil {
			v.log.Debugw("cannot unsubscribe from room video", "trackID", prev, "error", err)
		}
	})
}

// trackSubscribed records how to ask a subscribed track for keyframes.
func (v *roomVideoOut) trackSubscribed(sid string, pli func()) {
	v.mu.Lock()
	t := v.tracks[sid]
	if t != nil {
		t.pli = pli
	}
	v.mu.Unlock()
	if t == nil {
		return
	}
	// The forwarder may already be waiting for this track's keyframe.
	if _, pending := v.fw.Current(); pending == sid {
		pli()
	}
}

func (v *roomVideoOut) requestKeyframe(sid string) {
	v.mu.Lock()
	var pli func()
	if isComposedSource(sid) {
		if c := v.comps[sid]; c != nil {
			pli = c.kf
		}
	} else if t := v.tracks[sid]; t != nil {
		pli = t.pli
	}
	v.mu.Unlock()
	if pli != nil {
		pli()
	}
}

func (v *roomVideoOut) close() {
	v.compMu.Lock()
	defer v.compMu.Unlock()
	v.mu.Lock()
	v.closed = true
	if v.timer != nil {
		v.timer.Stop()
		v.timer = nil
	}
	comps := v.comps
	v.comps = make(map[string]*composedSub)
	v.unlock()
	for _, c := range comps {
		if c.linger != nil {
			c.linger.Stop()
		}
		c.stop()
	}
}

// h264LevelMaxFS is the maximum frame size in macroblocks per H.264 level (ITU-T H.264 Table A-1).
var h264LevelMaxFS = map[byte]int{
	10: 99, 11: 396, 12: 396, 13: 396, 20: 396, 21: 792, 22: 1620,
	30: 1620, 31: 3600, 32: 5120, 40: 8192, 41: 8192, 42: 8704, 50: 22080, 51: 36864, 52: 36864,
}

// videoQualityFor picks the simulcast layer to forward to a SIP endpoint from what it can receive:
// its max-fs (or level) and bandwidth. LiveKit layers are roughly 720p, 360p and 180p.
func videoQualityFor(conf *VideoConfig) livekit.VideoQuality {
	fs := conf.Params.MaxFS
	if fs == 0 {
		fs = h264LevelMaxFS[conf.Params.Level()]
	}
	br := conf.PeerBitrate
	switch {
	case fs >= 3600 && (br == 0 || br >= 1_000_000): // 1280x720
		return livekit.VideoQuality_HIGH
	case fs >= 900 && (br == 0 || br >= 300_000): // 640x360
		return livekit.VideoQuality_MEDIUM
	default:
		return livekit.VideoQuality_LOW
	}
}
