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

	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
)

// defaultSpeakerDwell is the minimum time between active-speaker switches, so short interjections
// do not make the picture flap.
const defaultSpeakerDwell = 2 * time.Second

// remoteVideoPub is the part of *lksdk.RemoteTrackPublication the video selector uses.
type remoteVideoPub interface {
	SID() string
	MimeType() string
	Source() livekit.TrackSource
	SetSubscribed(bool) error
	SetVideoQuality(livekit.VideoQuality) error
}

type roomVideoTrack struct {
	pub        remoteVideoPub
	identity   string
	subscribed bool
	pli        func() // asks the publisher for a keyframe; set once subscribed
}

// roomVideoOut chooses which room video track the SIP endpoint sees and feeds it to the forwarder.
//
// It follows the active speaker. Only camera tracks published in H.264 are candidates, since they
// can be forwarded without transcoding. At most the current and the incoming track are subscribed.
type roomVideoOut struct {
	log     logger.Logger
	fw      *videoForwarder
	quality livekit.VideoQuality
	dwell   time.Duration
	now     func() time.Time

	mu       sync.Mutex
	tracks   map[string]*roomVideoTrack // by track SID
	order    []string                   // track SIDs in publish order
	speakers []string                   // participant identities, most recent speaker first
	target   string                     // track SID we want on screen
	switched time.Time                  // last time target changed
	timer    *time.Timer
	closed   bool
	// post holds calls into the forwarder and the SDK, queued under mu and run by unlock.
	// They call back into roomVideoOut, so they must not run while mu is held.
	post []func()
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

func newRoomVideoOut(log logger.Logger, out videoRTPWriter, quality livekit.VideoQuality) *roomVideoOut {
	v := &roomVideoOut{
		log:     log.WithComponent("video-out"),
		quality: quality,
		dwell:   defaultSpeakerDwell,
		now:     time.Now,
		tracks:  make(map[string]*roomVideoTrack),
	}
	v.fw = newVideoForwarder(out, v.requestKeyframe, v.onSwitched)
	return v
}

// isForwardable reports whether a room track can be sent to SIP without transcoding.
func isForwardable(pub remoteVideoPub) bool {
	return pub.Source() == livekit.TrackSource_CAMERA && strings.EqualFold(pub.MimeType(), "video/h264")
}

// addTrack registers a published room video track.
func (v *roomVideoOut) addTrack(pub remoteVideoPub, identity string) {
	if !isForwardable(pub) {
		v.log.Debugw("room video track cannot be forwarded to SIP without transcoding",
			"trackID", pub.SID(), "participant", identity, "mime", pub.MimeType(), "source", pub.Source().String())
		return
	}
	v.mu.Lock()
	defer v.unlock()
	sid := pub.SID()
	if v.closed || v.tracks[sid] != nil {
		return
	}
	v.tracks[sid] = &roomVideoTrack{pub: pub, identity: identity}
	v.order = append(v.order, sid)
	if v.target == "" {
		v.selectLocked()
	}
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
	if cur, pending := v.fw.Current(); cur == sid || pending == sid || v.target == sid {
		v.target = ""
		v.selectLocked()
		if v.target == "" {
			v.later(func() { v.fw.SetSource("") })
		}
	}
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

// selectLocked picks the track for the most recent speaker that has one, else the first published track.
// REQUIRES: v.mu held.
func (v *roomVideoOut) selectLocked() {
	want := ""
	for _, identity := range v.speakers {
		if sid := v.trackOfLocked(identity); sid != "" {
			want = sid
			break
		}
	}
	if want == "" {
		if v.target != "" && v.tracks[v.target] != nil {
			return // nobody with video spoke; keep the current picture
		}
		if len(v.order) > 0 {
			want = v.order[0]
		}
	}
	if want == "" || want == v.target {
		return
	}
	now := v.now()
	if v.target != "" && v.tracks[v.target] != nil {
		if wait := v.dwell - now.Sub(v.switched); wait > 0 {
			// Too soon after the last switch: re-evaluate when the dwell time is over.
			if v.timer == nil {
				v.timer = time.AfterFunc(wait, func() {
					v.mu.Lock()
					defer v.unlock()
					v.timer = nil
					if !v.closed {
						v.selectLocked()
					}
				})
			}
			return
		}
	}
	v.switchLocked(want, now)
}

func (v *roomVideoOut) trackOfLocked(identity string) string {
	for _, sid := range v.order {
		if t := v.tracks[sid]; t != nil && t.identity == identity {
			return sid
		}
	}
	return ""
}

// switchLocked subscribes to the new track and points the forwarder at it.
// REQUIRES: v.mu held.
func (v *roomVideoOut) switchLocked(sid string, now time.Time) {
	t := v.tracks[sid]
	if t == nil {
		return
	}
	v.target = sid
	v.switched = now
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

// onSwitched runs when the forwarder starts sending a new track: the previous one is no longer needed.
func (v *roomVideoOut) onSwitched(prev, cur string) {
	if prev == "" || prev == cur {
		return
	}
	v.mu.Lock()
	defer v.unlock()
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
	if t := v.tracks[sid]; t != nil {
		pli = t.pli
	}
	v.mu.Unlock()
	if pli != nil {
		pli()
	}
}

func (v *roomVideoOut) close() {
	v.mu.Lock()
	defer v.unlock()
	v.closed = true
	if v.timer != nil {
		v.timer.Stop()
		v.timer = nil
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
