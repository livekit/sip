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
	"context"
	"slices"
	"strings"
	"sync/atomic"

	esip "github.com/emiago/sipgo/sip"
	"google.golang.org/protobuf/proto"

	"github.com/livekit/protocol/livekit"
	"github.com/livekit/sipgo/sip"
)

// Dialog is the state of an established SIP dialog (RFC 3261 section 12),
// with the session descriptions currently in use. It holds what a user agent
// needs to send a new request within the dialog, such as a re-INVITE that
// changes the media address, or a BYE.
type Dialog struct {
	// Version increases with each snapshot. Snapshots can reach the handler
	// out of order; a snapshot with a lower Version than one already handled
	// is stale.
	Version   uint64                   `json:"version"`
	State     DialogState              `json:"state"`
	Direction livekit.SIPCallDirection `json:"direction"`

	// CallID is the SIP Call-ID.
	CallID string `json:"call_id"`
	// LocalTag and RemoteTag identify the dialog together with the Call-ID.
	// The local tag is the From tag of this side's requests.
	LocalTag  string `json:"local_tag"`
	RemoteTag string `json:"remote_tag"`
	// LocalURI and RemoteURI are the From and To URIs of this side's
	// requests, without tags.
	LocalURI  string `json:"local_uri"`
	RemoteURI string `json:"remote_uri"`
	// RemoteTarget is the remote side's Contact URI: the Request-URI of
	// this side's requests. It is the Contact of the INVITE or of its
	// answer, or of the last re-INVITE this side accepted.
	RemoteTarget string `json:"remote_target"`
	// RouteSet is the dialog's route set in the order this side's requests
	// use it: the first entry is the next hop.
	RouteSet []string `json:"route_set"`

	// NextLocalCSeq is the lowest CSeq a new request from this side may use.
	// Requests sent after the snapshot raise it, so a user agent that sends
	// from a snapshot should start well above it.
	NextLocalCSeq uint32 `json:"next_local_cseq"`
	// RemoteCSeq is the highest CSeq of the remote side's INVITEs: the one
	// that created the dialog and the re-INVITEs this side accepted.
	RemoteCSeq uint32 `json:"remote_cseq"`

	// LocalSDP and RemoteSDP are the last session descriptions each side sent.
	LocalSDP  []byte `json:"local_sdp"`
	RemoteSDP []byte `json:"remote_sdp"`
}

// DialogState is the state of a dialog (RFC 3261 section 12).
type DialogState string

const (
	// DialogConfirmed: a 2xx answered the INVITE that created the dialog.
	DialogConfirmed DialogState = "confirmed"
)

// dialogVersion orders the dialog snapshots of all calls: a later snapshot
// has a higher Version.
var dialogVersion atomic.Uint64

// DialogHandler is an optional extension of StateHandler. When the handler
// returned by GetStateHandler implements it, CallState sends it a snapshot of
// the call's dialog when the call is established, and again after each
// re-INVITE this side accepts.
//
// The first snapshot comes when the call is answered and is in its room. An
// inbound call that asks for a PIN is answered before the prompt, so its
// first snapshot comes after the prompt, when the call has joined its room;
// a call that ends during the prompt sends none.
//
// Snapshots can reach the handler out of order; a handler that keeps the
// dialog should drop a snapshot with a lower Version than one it already has.
//
// Like the StateHandler methods, it is called while CallState holds its
// internal mutex: implementations must not block and must not call back into
// the same CallState. The Dialog is a copy the handler may keep.
type DialogHandler interface {
	HandleDialog(d *Dialog)
}

// ByeHandler is an optional extension of StateHandler. A call asks it before
// it sends the BYE that ends an established dialog. If AllowBye returns
// false, the call ends on this side only: it releases its media and its
// room, and sends nothing to the remote side.
//
// A user agent needs this when the dialog moved to another user agent, for
// example with a re-INVITE that carried a new Contact: its BYE would end a
// session that continues elsewhere.
//
// info is a copy of the call's state, with the disconnect reason. The end
// of the call waits for AllowBye.
type ByeHandler interface {
	AllowBye(ctx context.Context, info *livekit.SIPCallInfo) bool
}

// AllowBye asks the handler whether the call may send its BYE. Without a
// handler that decides, it may.
func (s *CallState) AllowBye(ctx context.Context) bool {
	if s == nil {
		return true
	}
	s.mu.Lock()
	h, ok := s.handler.(ByeHandler)
	info := proto.CloneOf(s.callInfo)
	s.mu.Unlock()
	return !ok || h.AllowBye(ctx, info)
}

// EmitDialog sends the dialog to the handler, if it takes dialogs. A nil
// dialog is dropped.
func (s *CallState) EmitDialog(d *Dialog) {
	if s == nil || d == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if h, ok := s.handler.(DialogHandler); ok {
		h.HandleDialog(d)
	}
}

// routeSet renders Record-Route headers as URIs in the order this side's
// requests use them: the callee keeps the order of the request that created
// the dialog, the caller reverses the order of the response (RFC 3261
// sections 12.1.1 and 12.1.2).
func routeSet(hs []sip.Header, reverse bool) []string {
	var out []string
	for _, h := range hs {
		if rr, ok := h.(*sip.RecordRouteHeader); ok {
			out = append(out, rr.Address.String())
			continue
		}
		// A header that lists several routes, separated by commas.
		for _, v := range strings.Split(h.Value(), ",") {
			v = strings.TrimSpace(v)
			if i := strings.IndexByte(v, '<'); i >= 0 {
				v = v[i+1:]
				if j := strings.IndexByte(v, '>'); j >= 0 {
					v = v[:j]
				}
			}
			if v != "" {
				out = append(out, v)
			}
		}
	}
	if reverse {
		slices.Reverse(out)
	}
	return out
}

// Dialog returns the dialog of an inbound call, nil before this side answered.
func (c *sipInbound) Dialog() *Dialog {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.invite == nil || c.inviteOk == nil {
		return nil
	}
	// The version is taken under the lock that every change to the dialog
	// holds, so a snapshot of a later state gets a higher version.
	d := &Dialog{
		Version:       dialogVersion.Add(1),
		State:         DialogConfirmed,
		Direction:     livekit.SIPCallDirection_SCD_INBOUND,
		CallID:        c.sipCallID,
		LocalTag:      string(c.id),
		RemoteTag:     string(c.tag),
		RouteSet:      routeSet(c.invite.GetHeaders("Record-Route"), false),
		NextLocalCSeq: c.nextRequestCSeq,
		RemoteCSeq:    max(c.inviteCSeq, c.remoteCSeq),
		LocalSDP:      slices.Clone(c.lastSDP),
		RemoteSDP:     slices.Clone(c.invite.Body()),
	}
	if c.remoteSDP != nil {
		d.RemoteSDP = slices.Clone(c.remoteSDP)
	} else if len(d.RemoteSDP) == 0 {
		// An INVITE without an offer: the remote side's SDP came in the ACK.
		if ack := c.ack.Load(); ack != nil {
			d.RemoteSDP = slices.Clone(ack.Body())
		}
	}
	if c.to != nil {
		d.LocalURI = c.to.Address.String()
	}
	if c.from != nil {
		d.RemoteURI = c.from.Address.String()
	}
	// The remote target is the Contact of the INVITE, or of a later
	// re-INVITE; c.contact is this side's own. Without a Contact, requests
	// go to the From address.
	if c.remoteTarget != "" {
		d.RemoteTarget = c.remoteTarget
	} else if h := c.invite.Contact(); h != nil {
		d.RemoteTarget = h.Address.String()
	} else if c.from != nil {
		d.RemoteTarget = c.from.Address.String()
	}
	return d
}

// established reports if this side accepted the INVITE and the dialog has
// not ended. drop clears both fields when the dialog ends.
func (c *sipInbound) established() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.invite != nil && c.inviteOk != nil
}

// acceptedReinvite records the CSeq, the SDP and the Contact of a re-INVITE
// this side accepted from the remote side. A re-INVITE that is not newer
// than the last one recorded changes nothing: its SDP and its Contact are
// already replaced.
func (c *sipInbound) acceptedReinvite(req *sip.Request, cseq uint32, sdp []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if cseq <= c.remoteCSeq {
		return
	}
	c.remoteCSeq = cseq
	if len(sdp) != 0 {
		c.remoteSDP = slices.Clone(sdp)
	}
	if target := refreshedTarget(req); target != "" {
		c.remoteTarget = target
	}
}

// refreshedTarget returns the Contact URI of a re-INVITE, which replaces the
// remote target of the dialog (RFC 3261 section 12.2.2), or "" without one.
// A remote side that moved, for example to another of its servers, is only
// reachable at the new target.
func refreshedTarget(req *sip.Request) string {
	if req == nil {
		return ""
	}
	if h := req.Contact(); h != nil && h.Address.Host != "" {
		return h.Address.String()
	}
	return ""
}

// useRefreshedTarget makes target, the Contact of the last accepted re-INVITE,
// the Request-URI of a request in the dialog (RFC 3261 section 12.2.1.1). It
// reports if the target is at another address than the Request-URI it
// replaces. Only then can the next hop of the request change: a re-INVITE
// that repeats the Contact is not a move.
func useRefreshedTarget(req *sip.Request, target string) (moved bool) {
	if target == "" {
		return false
	}
	var u sip.Uri
	if err := esip.ParseUri(target, &u); err != nil || u.Host == "" {
		return false
	}
	port := func(u *sip.Uri) int {
		if u.Port == 0 {
			return 5060
		}
		return u.Port
	}
	moved = !strings.EqualFold(u.Host, req.Recipient.Host) || port(&u) != port(&req.Recipient)
	req.Recipient = u
	return moved
}

// Dialog returns the dialog of an outbound call, nil before it was answered.
func (c *sipOutbound) Dialog() *Dialog {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.invite == nil || c.inviteOk == nil {
		return nil
	}
	d := &Dialog{
		Version:       dialogVersion.Add(1),
		State:         DialogConfirmed,
		Direction:     livekit.SIPCallDirection_SCD_OUTBOUND,
		CallID:        c.callID,
		LocalTag:      string(c.id),
		RemoteTag:     string(c.tag),
		RouteSet:      routeSet(c.inviteOk.GetHeaders("Record-Route"), true),
		NextLocalCSeq: max(c.nextCSeq, requestCSeq(c.invite)+1),
		RemoteCSeq:    c.latestInviteCSeq,
		LocalSDP:      slices.Clone(c.invite.Body()),
		RemoteSDP:     slices.Clone(c.inviteOk.Body()),
	}
	if c.localSDP != nil {
		d.LocalSDP = slices.Clone(c.localSDP)
	}
	if c.remoteSDP != nil {
		d.RemoteSDP = slices.Clone(c.remoteSDP)
	}
	if d.CallID == "" {
		if h := c.invite.CallID(); h != nil {
			d.CallID = h.Value()
		}
	}
	if c.from != nil {
		d.LocalURI = c.from.Address.String()
	}
	if c.to != nil {
		d.RemoteURI = c.to.Address.String()
	}
	if c.remoteTarget != "" {
		d.RemoteTarget = c.remoteTarget
	} else if h := c.inviteOk.Contact(); h != nil {
		d.RemoteTarget = h.Address.String()
	} else if c.uri != nil {
		d.RemoteTarget = c.uri.String()
	}
	return d
}

// established reports if the remote side accepted the INVITE and the dialog
// has not ended. drop clears both fields when the dialog ends.
func (c *sipOutbound) established() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.invite != nil && c.inviteOk != nil
}

// acceptedReinvite records the SDPs and the Contact of a re-INVITE this side
// accepted from the remote side: the SDP it sent and the one this side
// answered with. RecordInvite records its CSeq.
func (c *sipOutbound) acceptedReinvite(req *sip.Request, remote, local []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if target := refreshedTarget(req); target != "" {
		c.remoteTarget = target
	}
	if len(remote) != 0 {
		c.remoteSDP = slices.Clone(remote)
	}
	if len(local) != 0 {
		c.localSDP = slices.Clone(local)
	}
}
