// Copyright 2026 LiveKit, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package sip

import (
	"fmt"
	"math"
	"sync"
	"sync/atomic"

	msdk "github.com/livekit/media-sdk"
	"github.com/livekit/psrpc"
	lksdk "github.com/livekit/server-sdk-go/v2"
)

// CallController exposes methods that interact with the state of a call.
type CallController interface {
	ProjectID() string

	// TelephoneEvents reports whether the call negotiated RFC 4733 telephone
	// events. ok is false until the call has a negotiated SDP. A renegotiation
	// can change the answer.
	TelephoneEvents() (enabled, ok bool)

	// SetInboundAudioGain sets the gain of the caller's audio before any other
	// processing on its way to the room. 0 writes silence of the same length,
	// so the track keeps sending frames. The default is 1. A negative or NaN
	// gain returns an error and leaves the gain as it was.
	SetInboundAudioGain(gain float32) error

	// SetInboundDTMFOptions sets extra options for each keypad digit the call
	// publishes to the room.
	SetInboundDTMFOptions(opts []lksdk.DataPublishOption)

	// Value returns the value stored for key, or nil. Keys follow the
	// context.Value rules: use an unexported type of your own package.
	Value(key any) any

	// SetValue stores value for key for the life of the call. A nil value
	// deletes the key.
	SetValue(key, value any)

	// OnEnded registers fn to be invoked when the call ends. No-op if called
	// after the call has already ended. fn must not block.
	OnEnded(fn func())
}

// UpdateCall runs fn on the live call with the given ID, inbound or outbound,
// with the call's lock held. Returns NotFound if the call is not on this node
// or is ending, and otherwise the error from fn.
//
// REQUIRES: CallController must not be used outside of fn.
// REQUIRES: fn must not block. Wiring up the call's room audio waits for it.
func (s *Service) UpdateCall(callID string, fn func(CallController) error) error {
	return s.manager.UpdateCall(callID, fn)
}

func (cm *callManager) UpdateCall(callID string, fn func(CallController) error) error {
	cm.cmu.RLock()
	var ctl *callController
	if in := cm.byLocalTag[LocalTag(callID)]; in != nil {
		ctl = &in.ctl
	} else if out := cm.activeCalls[LocalTag(callID)]; out != nil {
		ctl = &out.ctl
	}
	cm.cmu.RUnlock()
	if ctl == nil {
		return psrpc.NewErrorf(psrpc.NotFound, "call %s not found", callID)
	}
	return ctl.update(fn)
}

// callController is the CallController state of one call. The zero value is
// ready once media is set.
type callController struct {
	projectID atomic.Pointer[string]
	// media returns the call's media port, or nil before it exists.
	media func() MediaPort

	// The DTMF path reads this for every digit, without mu, so that a digit
	// never waits for an UpdateCall.
	dtmfOpts atomic.Pointer[[]lksdk.DataPublishOption]

	mu      sync.Mutex
	closed  bool                  // guarded by mu
	values  map[any]any           // guarded by mu
	onEnded []func()              // guarded by mu
	gain    *float32              // guarded by mu; nil means the default of 1
	gainW   *msdk.PCM16GainWriter // guarded by mu; nil until the room track is wired up
}

var _ CallController = (*callControlLocked)(nil)

// callControlLocked is the CallController that UpdateCall hands out, while
// callControl.mu is held.
type callControlLocked struct {
	c *callController
}

func (c *callController) update(fn func(CallController) error) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return psrpc.NewErrorf(psrpc.NotFound, "call is ending")
	}
	return fn(&callControlLocked{c: c})
}

// close stops UpdateCall for the call and calls any previously-registered
// OnEnded callbacks.
func (c *callController) close() {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	c.values = nil
	onEnded := c.onEnded
	c.onEnded = nil
	c.mu.Unlock()
	for _, fn := range onEnded {
		fn()
	}
}

// wrapInboundAudio puts a gain writer in front of w, the caller's audio on its
// way to the room, with the gain last set by SetInboundAudioGain. The gain
// writer replaces any earlier one.
func (c *callController) wrapInboundAudio(w msdk.PCM16Writer) msdk.PCM16Writer {
	g := msdk.NewPCM16GainWriter(w)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gainW = g
	if c.gain != nil {
		// SetInboundAudioGain only stores a gain that SetGain accepts.
		_ = g.SetGain(*c.gain)
	}
	return g
}

// inboundDTMFOptions returns the options for a digit that arrives now.
func (c *callController) inboundDTMFOptions() []lksdk.DataPublishOption {
	if p := c.dtmfOpts.Load(); p != nil {
		return *p
	}
	return nil
}

func (c *callController) setProjectID(projectID string) {
	c.projectID.Store(&projectID)
}

func (l *callControlLocked) ProjectID() string {
	if p := l.c.projectID.Load(); p != nil {
		return *p
	}
	return ""
}

func (l *callControlLocked) TelephoneEvents() (enabled, ok bool) {
	if l.c.media == nil {
		return false, false
	}
	mp := l.c.media()
	if mp == nil {
		return false, false
	}
	conf := mp.NegotiatedAudio()
	if conf == nil {
		return false, false
	}
	d := conf.DTMF
	return d != nil && d.Type != 0, true
}

func (l *callControlLocked) SetInboundAudioGain(gain float32) error {
	// Check before storing: a gain stored while there is no gain writer yet is
	// applied later by wrapInboundAudio, which has no caller to report to.
	if gain < 0 || math.IsNaN(float64(gain)) {
		return fmt.Errorf("invalid gain %v: must be >= 0 and not NaN", gain)
	}
	if g := l.c.gainW; g != nil {
		if err := g.SetGain(gain); err != nil {
			return err
		}
	}
	l.c.gain = &gain
	return nil
}

func (l *callControlLocked) SetInboundDTMFOptions(opts []lksdk.DataPublishOption) {
	if len(opts) == 0 {
		l.c.dtmfOpts.Store(nil)
		return
	}
	opts = append([]lksdk.DataPublishOption(nil), opts...)
	l.c.dtmfOpts.Store(&opts)
}

func (l *callControlLocked) Value(key any) any {
	return l.c.values[key]
}

func (l *callControlLocked) SetValue(key, value any) {
	if value == nil {
		delete(l.c.values, key)
		return
	}
	if l.c.values == nil {
		l.c.values = make(map[any]any)
	}
	l.c.values[key] = value
}

func (l *callControlLocked) OnEnded(fn func()) {
	if fn == nil || l.c.closed {
		return
	}
	l.c.onEnded = append(l.c.onEnded, fn)
}
