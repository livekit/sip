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
	"encoding/json"
	"sync/atomic"
	"testing"
	"time"

	sipgo "github.com/emiago/sipgo/sip"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/rpc"
	"github.com/livekit/sip/pkg/stats"
	"github.com/livekit/sipgo/sip"
	"github.com/stretchr/testify/require"
)

func dialogTestURI(t *testing.T, s string) sip.Uri {
	t.Helper()
	var u sip.Uri
	require.NoError(t, sipgo.ParseUri(s, &u))
	return u
}

func TestDialogRouteSet(t *testing.T) {
	hs := []sip.Header{
		sip.NewHeader("Record-Route", "<sip:proxy-a.example.com;lr>, <sip:proxy-b.example.com;lr>"),
		sip.NewHeader("Record-Route", "<sip:10.0.0.1:5060;transport=tcp;lr>"),
	}
	require.Equal(t, []string{
		"sip:proxy-a.example.com;lr", "sip:proxy-b.example.com;lr", "sip:10.0.0.1:5060;transport=tcp;lr",
	}, routeSet(hs, false))
	require.Equal(t, []string{
		"sip:10.0.0.1:5060;transport=tcp;lr", "sip:proxy-b.example.com;lr", "sip:proxy-a.example.com;lr",
	}, routeSet(hs, true))
	require.Nil(t, routeSet(nil, true))
}

func TestInboundDialog(t *testing.T) {
	invite := sip.NewRequest(sip.INVITE, dialogTestURI(t, "sip:+15550100@sip.example.com"))
	invite.AppendHeader(sip.NewHeader("Record-Route", "<sip:edge.example.com;lr>"))
	invite.AppendHeader(sip.NewHeader("Record-Route", "<sip:10.0.0.1:5060;lr>"))
	invite.AppendHeader(&sip.ContactHeader{Address: dialogTestURI(t, "sip:carrier-ua@198.51.100.7:5060")})
	invite.SetBody([]byte("remote-offer"))
	from := &sip.FromHeader{Address: dialogTestURI(t, "sip:+15550111@carrier.example.com"), Params: sip.NewParams()}
	from.Params.Add("tag", "remote-tag")
	to := &sip.ToHeader{Address: dialogTestURI(t, "sip:+15550100@sip.example.com"), Params: sip.NewParams()}
	to.Params.Add("tag", "local-tag")

	c := &sipInbound{
		id:         "local-tag",
		tag:        "remote-tag",
		sipCallID:  "call-1",
		invite:     invite,
		inviteCSeq: 7,
		from:       from,
		to:         to,
		// This side's own Contact: it must not become the remote target.
		contact:         &sip.ContactHeader{Address: dialogTestURI(t, "sip:192.0.2.10:5060")},
		nextRequestCSeq: 8,
	}
	require.Nil(t, c.Dialog(), "no dialog before the answer")

	c.inviteOk = sip.NewResponseFromRequest(invite, sip.StatusOK, "OK", []byte("local-answer"))
	c.lastSDP = []byte("local-answer")
	d := c.Dialog()
	require.NotZero(t, d.Version)
	require.Equal(t, &Dialog{
		Version:       d.Version,
		State:         DialogConfirmed,
		Direction:     livekit.SIPCallDirection_SCD_INBOUND,
		CallID:        "call-1",
		LocalTag:      "local-tag",
		RemoteTag:     "remote-tag",
		LocalURI:      "sip:+15550100@sip.example.com",
		RemoteURI:     "sip:+15550111@carrier.example.com",
		RemoteTarget:  "sip:carrier-ua@198.51.100.7:5060",
		RouteSet:      []string{"sip:edge.example.com;lr", "sip:10.0.0.1:5060;lr"},
		NextLocalCSeq: 8,
		RemoteCSeq:    7,
		LocalSDP:      []byte("local-answer"),
		RemoteSDP:     []byte("remote-offer"),
	}, d)

	// The snapshot is a copy.
	d.LocalSDP[0] = 'X'
	require.Equal(t, []byte("local-answer"), c.lastSDP)

	// Without a Contact in the INVITE, requests go to the From address.
	c.invite.RemoveHeader("Contact")
	require.Equal(t, "sip:+15550111@carrier.example.com", c.Dialog().RemoteTarget)

	// An INVITE without an offer takes the remote SDP from the ACK.
	c.invite.SetBody(nil)
	c.remoteSDP = nil
	ack := sip.NewRequest(sip.ACK, dialogTestURI(t, "sip:+15550100@sip.example.com"))
	ack.SetBody([]byte("remote-late-offer"))
	c.ack.Store(ack)
	require.Equal(t, []byte("remote-late-offer"), c.Dialog().RemoteSDP)
	c.invite.SetBody([]byte("remote-offer"))

	c.acceptedReinvite(nil, 9, []byte("remote-reoffer"))
	prev := d.Version
	target := c.Dialog().RemoteTarget
	d = c.Dialog()
	require.Greater(t, d.Version, prev)
	require.Equal(t, uint32(9), d.RemoteCSeq)
	require.Equal(t, []byte("remote-reoffer"), d.RemoteSDP)
	require.Equal(t, target, d.RemoteTarget, "a re-INVITE without a Contact keeps the target")

	// A re-INVITE from another server of the remote side moves the target.
	c.acceptedReinvite(dialogTestReinvite(t, "sip:+15550100@198.51.100.7:5070"), 10, nil)
	d = c.Dialog()
	require.Equal(t, uint32(10), d.RemoteCSeq)
	require.Equal(t, []byte("remote-reoffer"), d.RemoteSDP)
	require.Equal(t, "sip:+15550100@198.51.100.7:5070", d.RemoteTarget)

	// The next request of this side goes to the new target, by the route set.
	bye := sip.NewRequest(sip.BYE, c.invite.Recipient)
	dest, fallback := c.setTarget(bye)
	require.Equal(t, "sip:+15550100@198.51.100.7:5070", bye.Recipient.String())
	require.Equal(t, "edge.example.com:5060", dest)
	require.Empty(t, fallback)

	// A delayed re-INVITE, older than the last one, changes nothing.
	c.acceptedReinvite(dialogTestReinvite(t, "sip:+15550100@198.51.100.9:5070"), 9, []byte("remote-old-offer"))
	d = c.Dialog()
	require.Equal(t, uint32(10), d.RemoteCSeq)
	require.Equal(t, []byte("remote-reoffer"), d.RemoteSDP)
	require.Equal(t, "sip:+15550100@198.51.100.7:5070", d.RemoteTarget)
}

func TestOutboundDialog(t *testing.T) {
	from := &sip.FromHeader{Address: dialogTestURI(t, "sip:+15550111@sip.example.com"), Params: sip.NewParams()}
	from.Params.Add("tag", "local-tag")
	to := &sip.ToHeader{Address: dialogTestURI(t, "sip:+15550100@carrier.example.com"), Params: sip.NewParams()}
	reqURI := dialogTestURI(t, "sip:+15550100@carrier.example.com")

	invite := sip.NewRequest(sip.INVITE, reqURI)
	invite.AppendHeader(&sip.CSeqHeader{SeqNo: 2, MethodName: sip.INVITE})
	callID := sip.CallIDHeader("call-2")
	invite.AppendHeader(&callID)
	invite.SetBody([]byte("local-offer"))
	ok := sip.NewResponseFromRequest(invite, sip.StatusOK, "OK", []byte("remote-answer"))
	// The response lists the route from the remote side's end; the caller
	// uses it reversed.
	ok.AppendHeader(sip.NewHeader("Record-Route", "<sip:far-proxy.example.com;lr>"))
	ok.AppendHeader(sip.NewHeader("Record-Route", "<sip:10.0.0.1:5060;lr>"))
	ok.AppendHeader(&sip.ContactHeader{Address: dialogTestURI(t, "sip:callee@203.0.113.9:5060")})

	c := &sipOutbound{
		id:       "local-tag",
		tag:      "remote-tag",
		uri:      &reqURI,
		from:     from,
		to:       to,
		invite:   invite,
		nextCSeq: 1,
	}
	require.Nil(t, c.Dialog(), "no dialog before the answer")

	c.inviteOk = ok
	d := c.Dialog()
	require.NotZero(t, d.Version)
	require.Equal(t, &Dialog{
		Version:       d.Version,
		State:         DialogConfirmed,
		Direction:     livekit.SIPCallDirection_SCD_OUTBOUND,
		CallID:        "call-2",
		LocalTag:      "local-tag",
		RemoteTag:     "remote-tag",
		LocalURI:      "sip:+15550111@sip.example.com",
		RemoteURI:     "sip:+15550100@carrier.example.com",
		RemoteTarget:  "sip:callee@203.0.113.9:5060",
		RouteSet:      []string{"sip:10.0.0.1:5060;lr", "sip:far-proxy.example.com;lr"},
		NextLocalCSeq: 3,
		LocalSDP:      []byte("local-offer"),
		RemoteSDP:     []byte("remote-answer"),
	}, d)

	c.RecordInvite(5)
	target := c.Dialog().RemoteTarget
	c.acceptedReinvite(nil, []byte("remote-reoffer"), []byte("local-reanswer"))
	d = c.Dialog()
	require.Equal(t, uint32(5), d.RemoteCSeq)
	require.Equal(t, []byte("remote-reoffer"), d.RemoteSDP)
	require.Equal(t, []byte("local-reanswer"), d.LocalSDP)
	require.Equal(t, target, d.RemoteTarget, "a re-INVITE without a Contact keeps the target")

	// A re-INVITE from another server of the remote side moves the target.
	c.acceptedReinvite(dialogTestReinvite(t, "sip:+15550100@198.51.100.7:5070"), nil, nil)
	require.Equal(t, "sip:+15550100@198.51.100.7:5070", c.Dialog().RemoteTarget)

	// The next request of this side goes to the new target, by the route set.
	bye := sip.NewRequest(sip.BYE, dialogTestURI(t, "sip:callee@203.0.113.9:5060"))
	bye.AppendHeader(&sip.RouteHeader{Address: dialogTestURI(t, "sip:10.0.0.1:5060;lr")})
	c.useRemoteTarget(bye)
	require.Equal(t, "sip:+15550100@198.51.100.7:5070", bye.Recipient.String())
	require.Equal(t, "10.0.0.1:5060", bye.Destination())

	// Without a route set, the new target is also the next hop.
	bye = sip.NewRequest(sip.BYE, dialogTestURI(t, "sip:callee@203.0.113.9:5060"))
	c.useRemoteTarget(bye)
	require.Equal(t, "198.51.100.7:5070", bye.Destination())

	// A re-INVITE that repeats the address of the target keeps the next hop.
	c.remoteTarget = "sip:callee-2@203.0.113.9"
	bye = sip.NewRequest(sip.BYE, dialogTestURI(t, "sip:callee@203.0.113.9:5060"))
	bye.SetDestination("192.0.2.50:5061")
	c.useRemoteTarget(bye)
	require.Equal(t, "sip:callee-2@203.0.113.9", bye.Recipient.String())
	require.Equal(t, "192.0.2.50:5061", bye.Destination())
}

func TestUseRefreshedTarget(t *testing.T) {
	for name, tc := range map[string]struct {
		target string
		want   string
		moved  bool
	}{
		"no target":      {"", "sip:ua@198.51.100.7:5060", false},
		"invalid target": {"sip:", "sip:ua@198.51.100.7:5060", false},
		"same address":   {"sip:ua-2@198.51.100.7", "sip:ua-2@198.51.100.7", false},
		"another port":   {"sip:ua@198.51.100.7:5070", "sip:ua@198.51.100.7:5070", true},
		"another host":   {"sip:ua@198.51.100.9:5060", "sip:ua@198.51.100.9:5060", true},
	} {
		t.Run(name, func(t *testing.T) {
			req := sip.NewRequest(sip.BYE, dialogTestURI(t, "sip:ua@198.51.100.7:5060"))
			require.Equal(t, tc.moved, useRefreshedTarget(req, tc.target))
			require.Equal(t, tc.want, req.Recipient.String())
		})
	}
}

// dialogTestReinvite is a re-INVITE with the given Contact.
func dialogTestReinvite(t *testing.T, contact string) *sip.Request {
	t.Helper()
	req := sip.NewRequest(sip.INVITE, dialogTestURI(t, "sip:+15550111@sip.example.com"))
	req.AppendHeader(&sip.ContactHeader{Address: dialogTestURI(t, contact)})
	return req
}

type dialogRecorder struct {
	StateHandler
	got []*Dialog
}

func (r *dialogRecorder) HandleDialog(d *Dialog) { r.got = append(r.got, d) }

func TestEmitDialog(t *testing.T) {
	rec := &dialogRecorder{StateHandler: NewRPCStateHandler(nil)}
	st := NewCallState(rec, nil)
	st.EmitDialog(&Dialog{Version: 4, CallID: "call-3"})
	st.EmitDialog(nil)
	require.Equal(t, []*Dialog{{Version: 4, CallID: "call-3"}}, rec.got)

	// A handler without HandleDialog is skipped, and a nil state is safe.
	require.NotPanics(t, func() {
		NewCallState(NewRPCStateHandler(nil), nil).EmitDialog(&Dialog{})
		(*CallState)(nil).EmitDialog(&Dialog{})
	})
}

// An answered inbound call reports its dialog once the ACK arrived.
func TestInboundCallReportsDialog(t *testing.T) {
	h := &recordingStateHandler{}
	st := NewServiceTest(t, &serviceTestConfig{GetStateHandler: h.GetStateHandler()})
	_, ic := st.CreateInboundCall(t)
	require.Eventually(t, func() bool { return len(h.Dialogs()) > 0 }, 5*time.Second, 10*time.Millisecond)

	d := h.Dialogs()[0]
	require.Equal(t, DialogConfirmed, d.State)
	require.Equal(t, livekit.SIPCallDirection_SCD_INBOUND, d.Direction)
	require.Equal(t, ic.cc.SIPCallID(), d.CallID)
	require.NotEmpty(t, d.LocalTag)
	require.NotEmpty(t, d.RemoteTag)
	require.NotEmpty(t, d.LocalSDP)
	require.NotEmpty(t, d.RemoteSDP)
}

// An answered outbound call reports its dialog once the ACK was sent.
func TestOutboundCallReportsDialog(t *testing.T) {
	req := MinimalCreateSIPParticipantRequest()
	states, h, tr := startOutboundCall(t, req)
	answerOutbound(t, h, tr, req.SipCallId)
	require.Eventually(t, func() bool { return len(states.Dialogs()) > 0 }, time.Second, 10*time.Millisecond)

	d := states.Dialogs()[0]
	require.Equal(t, DialogConfirmed, d.State)
	require.Equal(t, livekit.SIPCallDirection_SCD_OUTBOUND, d.Direction)
	require.Equal(t, tr.req.CallID().Value(), d.CallID)
	require.Equal(t, tr.req.CSeq().SeqNo+1, d.NextLocalCSeq)
	require.Equal(t, []byte(testMinimalSDP), d.RemoteSDP)
}

func TestDialogJSON(t *testing.T) {
	d := Dialog{
		Version:       3,
		State:         DialogConfirmed,
		Direction:     livekit.SIPCallDirection_SCD_INBOUND,
		CallID:        "call-1",
		LocalTag:      "local",
		RemoteTag:     "remote",
		LocalURI:      "sip:callee@example.com",
		RemoteURI:     "sip:caller@example.com",
		RemoteTarget:  "sip:caller@192.0.2.1:5060",
		RouteSet:      []string{"sip:192.0.2.2:5060;lr"},
		NextLocalCSeq: 7,
		RemoteCSeq:    2,
		LocalSDP:      []byte("v=0\r\n"),
		RemoteSDP:     []byte("v=1\r\n"),
	}
	const want = `{"version":3,"state":"confirmed","direction":1,` +
		`"call_id":"call-1","local_tag":"local","remote_tag":"remote",` +
		`"local_uri":"sip:callee@example.com","remote_uri":"sip:caller@example.com",` +
		`"remote_target":"sip:caller@192.0.2.1:5060","route_set":["sip:192.0.2.2:5060;lr"],` +
		`"next_local_cseq":7,"remote_cseq":2,"local_sdp":"dj0wDQo=","remote_sdp":"dj0xDQo="}`

	data, err := json.Marshal(d)
	require.NoError(t, err)
	require.Equal(t, want, string(data))

	var got Dialog
	require.NoError(t, json.Unmarshal([]byte(want), &got))
	require.Equal(t, d, got)
}

// byeDenier is a state handler that refuses the BYE and keeps the call info
// it was asked with.
type byeDenier struct {
	*recordingStateHandler
	asked atomic.Pointer[livekit.SIPCallInfo]
}

func (h *byeDenier) AllowBye(_ context.Context, info *livekit.SIPCallInfo) bool {
	h.asked.Store(info)
	return false
}

// An outbound call whose handler refuses the BYE ends on this side only: no
// request goes to the remote side.
func TestOutboundCallEndsWithoutBye(t *testing.T) {
	req := MinimalCreateSIPParticipantRequest()
	states := &byeDenier{recordingStateHandler: &recordingStateHandler{}}
	h := NewTestSIP(t, TestSIPConfig{GetIOClient: func(string, *rpc.SIPCallObservability, *livekit.SIPCallInfo) StateHandler { return states }})
	go func() { _, _ = h.manager.CreateSIPParticipant(t.Context(), req) }()
	tr := h.WaitTransaction(t, time.Second, req.SipCallId, "")
	answerOutbound(t, h, tr, req.SipCallId)
	oc := activeCall(t, states.recordingStateHandler, h, req.SipCallId)
	require.NotNil(t, oc)

	oc.CloseWith(t.Context(), EndCall{
		Status: callDropped,
		Term:   stats.ClientError("duplicate-identity"),
		Reason: livekit.DisconnectReason_DUPLICATE_IDENTITY,
	})
	info := states.asked.Load()
	require.NotNil(t, info, "the handler was asked")
	require.Equal(t, livekit.DisconnectReason_DUPLICATE_IDENTITY, info.DisconnectReason)
	require.Equal(t, req.SipCallId, info.CallId)
	_, err := h.client.WaitTransactionTimeout(300*time.Millisecond, req.SipCallId, "")
	require.Error(t, err, "no BYE is sent")
	require.Nil(t, h.manager.getActiveCall(LocalTag(req.SipCallId)), "the call is closed")
	require.False(t, oc.cc.established())
}

// The same for an inbound call.
func TestInboundCallEndsWithoutBye(t *testing.T) {
	states := &byeDenier{recordingStateHandler: &recordingStateHandler{}}
	st := NewServiceTest(t, &serviceTestConfig{GetStateHandler: func(string, *rpc.SIPCallObservability, *livekit.SIPCallInfo) StateHandler { return states }})
	call, ic := st.CreateInboundCall(t)
	byes := call.RegisterRequestChannel(string(sip.BYE))
	t.Cleanup(func() { call.UnregisterRequestChannel(string(sip.BYE)) })
	require.Eventually(t, ic.started.IsBroken, 5*time.Second, 10*time.Millisecond)

	require.NoError(t, ic.EndCall(t.Context(), nil))
	require.Eventually(t, func() bool { return states.asked.Load() != nil }, 5*time.Second, 10*time.Millisecond)
	require.Equal(t, livekit.DisconnectReason_CLIENT_INITIATED, states.asked.Load().DisconnectReason)
	select {
	case <-byes:
		t.Fatal("a BYE was sent")
	case <-time.After(500 * time.Millisecond):
	}
	require.False(t, ic.cc.established())
}

// A handler that does not decide, and a nil state, allow the BYE.
func TestAllowByeDefault(t *testing.T) {
	require.True(t, NewCallState(NewRPCStateHandler(nil), nil).AllowBye(t.Context()))
	require.True(t, (*CallState)(nil).AllowBye(t.Context()))
}
