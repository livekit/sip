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
)

// defaultSpeakerDwell is the minimum time between active-speaker switches, so short interjections
// do not make the picture flap.
const defaultSpeakerDwell = 2 * time.Second

// compositeLinger is how long the composed picture stays subscribed after the forwarder switched
// away from it, so cameras turned off and on, or a share stopped and restarted, do not churn it.
const compositeLinger = 30 * time.Second

// compositeSourceID is the forwarder source of the composed picture, next to room track SIDs.
const compositeSourceID = "\x00composite"

// remoteVideoPub is the part of *lksdk.RemoteTrackPublication the video selector uses.
type remoteVideoPub interface {
	SID() string
	MimeType() string
	Source() livekit.TrackSource
	IsMuted() bool
	SetSubscribed(bool) error
	SetVideoQuality(livekit.VideoQuality) error
}

// compositeStarter subscribes to the room's composed picture (which leaves out this call's own
// video). Packets go to onPacket until stop is called.
type compositeStarter func(onPacket func(*rtp.Packet)) (requestKeyframe func(), stop func(), err error)

type roomVideoTrack struct {
	pub         remoteVideoPub
	identity    string
	source      livekit.TrackSource
	forwardable bool // an H.264 camera, sent without transcoding
	muted       bool
	subscribed  bool
	pli         func() // asks the publisher for a keyframe; set once subscribed
}

// roomVideoOut chooses what the SIP endpoint sees and feeds it to the forwarder.
//
// It follows the active speaker among cameras that are on. Only cameras published in H.264 are
// forwarded, since they need no transcoding; at most the current and the incoming one are
// subscribed. When composition is available, the room's composed picture is shown instead
// while someone shares their screen (it then shows only the share), and when no forwardable
// camera is on (it then shows the other cameras, or black).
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
	target   string                     // track SID (or compositeSourceID) we want on screen
	switched time.Time                  // last time target changed
	timer    *time.Timer
	closed   bool
	// post holds calls into the forwarder and the SDK, queued under mu and run by unlock.
	// They call back into roomVideoOut, so they must not run while mu is held.
	post []func()

	// The composed picture, used only when startComposite is set. compMu serializes starting
	// and stopping it; the fields are guarded by mu.
	startComposite compositeStarter
	compMu         sync.Mutex
	compKF         func()
	compStop       func()
	compTimer      *time.Timer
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
// screen shares are then not shown, and the last picture stays when no camera is on.
func newRoomVideoOut(log logger.Logger, out videoRTPWriter, quality livekit.VideoQuality, composite compositeStarter) *roomVideoOut {
	v := &roomVideoOut{
		log:            log.WithComponent("video-out"),
		quality:        quality,
		dwell:          defaultSpeakerDwell,
		linger:         compositeLinger,
		now:            time.Now,
		tracks:         make(map[string]*roomVideoTrack),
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
	if !fwd {
		v.log.Debugw("room video track is only shown composed",
			"trackID", pub.SID(), "participant", identity, "mime", pub.MimeType(), "source", src.String())
	}
	v.mu.Lock()
	defer v.unlock()
	sid := pub.SID()
	if v.closed || v.tracks[sid] != nil {
		return
	}
	v.tracks[sid] = &roomVideoTrack{pub: pub, identity: identity, source: src, forwardable: fwd, muted: pub.IsMuted()}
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

// removeParticipant forgets every track of a participant that left.
func (v *roomVideoOut) removeParticipant(identity string) {
	v.mu.Lock()
	defer v.unlock()
	for _, sid := range slices.Clone(v.order) {
		if t := v.tracks[sid]; t != nil && t.identity == identity {
			v.removeLocked(sid)
		}
	}
	v.speakers = slices.DeleteFunc(v.speakers, func(s string) bool { return s == identity })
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

// liveCameraLocked reports whether sid is a forwardable camera that is on.
func (v *roomVideoOut) liveCameraLocked(sid string) bool {
	t := v.tracks[sid]
	return t != nil && t.forwardable && !t.muted
}

// selectLocked decides what the endpoint should see:
//   - while anyone shares their screen, the composed picture (it shows only the share);
//   - else the camera of the most recent speaker that has one on;
//   - else the current camera if still on, or the first camera that is on;
//   - else the composed picture (other cameras, or black).
//
// Without composition, shares are ignored and the last picture stays when no camera is on.
// REQUIRES: v.mu held.
func (v *roomVideoOut) selectLocked() {
	if v.closed {
		return
	}
	canCompose := v.startComposite != nil
	want := ""
	if canCompose && v.sharingLocked() {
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

// cameraOfLocked returns the forwardable camera of a participant, if it is on.
func (v *roomVideoOut) cameraOfLocked(identity string) string {
	for _, sid := range v.order {
		if t := v.tracks[sid]; t.identity == identity && v.liveCameraLocked(sid) {
			return sid
		}
	}
	return ""
}

// switchLocked subscribes to the new source and points the forwarder at it.
// REQUIRES: v.mu held.
func (v *roomVideoOut) switchLocked(sid string, now time.Time) {
	v.target = sid
	v.switched = now
	if sid == compositeSourceID {
		v.later(func() {
			if err := v.ensureComposite(); err != nil {
				v.log.Warnw("cannot send composed room video to SIP", err)
				return
			}
			v.log.Infow("switching SIP video to the composed picture")
			v.fw.SetSource(compositeSourceID)
		})
		return
	}
	t := v.tracks[sid]
	if t == nil {
		return
	}
	subscribe := !t.subscribed
	t.subscribed = true
	pub, quality, identity := t.pub, v.quality, t.identity
	v.later(func() {
		if subscribe {
			if err := pub.SetSubscribed(true); err != nil {
				v.log.Warnw("cannot subscribe to room video", err, "trackID", sid)
				return
			}
		}
		if err := pub.SetVideoQuality(quality); err != nil {
			v.log.Debugw("cannot set video quality", "trackID", sid, "error", err)
		}
		v.log.Infow("switching SIP video", "trackID", sid, "participant", identity)
		v.fw.SetSource(sid)
	})
}

// ensureComposite starts the composed picture if it is not running, and cancels a pending stop.
func (v *roomVideoOut) ensureComposite() error {
	v.compMu.Lock()
	defer v.compMu.Unlock()
	v.mu.Lock()
	if v.compTimer != nil {
		v.compTimer.Stop()
		v.compTimer = nil
	}
	running, closed := v.compStop != nil, v.closed
	v.mu.Unlock()
	if running || closed {
		return nil
	}
	kf, stop, err := v.startComposite(func(p *rtp.Packet) {
		_ = v.fw.WriteRTP(compositeSourceID, p)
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
	v.compKF, v.compStop = kf, stop
	v.mu.Unlock()
	return nil
}

// lingerCompositeLocked stops the composed picture after the linger time, unless it is shown again.
// REQUIRES: v.mu held.
func (v *roomVideoOut) lingerCompositeLocked() {
	if v.compStop == nil || v.compTimer != nil {
		return
	}
	v.compTimer = time.AfterFunc(v.linger, v.stopCompositeIfUnused)
}

func (v *roomVideoOut) stopCompositeIfUnused() {
	v.compMu.Lock()
	defer v.compMu.Unlock()
	v.mu.Lock()
	v.compTimer = nil
	cur, pending := v.fw.Current()
	if v.target == compositeSourceID || cur == compositeSourceID || pending == compositeSourceID {
		v.mu.Unlock()
		return
	}
	stop := v.compStop
	v.compStop, v.compKF = nil, nil
	v.mu.Unlock()
	if stop != nil {
		stop()
		v.log.Debugw("stopped composed room video")
	}
}

// onSwitched runs when the forwarder starts sending a new source: the previous one is no longer needed.
func (v *roomVideoOut) onSwitched(prev, cur string) {
	if prev == "" || prev == cur {
		return
	}
	v.mu.Lock()
	defer v.unlock()
	if prev == compositeSourceID {
		if v.target != compositeSourceID {
			v.lingerCompositeLocked()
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
	if sid == compositeSourceID {
		pli = v.compKF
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
	if v.compTimer != nil {
		v.compTimer.Stop()
		v.compTimer = nil
	}
	stop := v.compStop
	v.compStop, v.compKF = nil, nil
	v.unlock()
	if stop != nil {
		stop()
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
