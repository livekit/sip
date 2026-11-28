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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
	"github.com/livekit/sipgo/sip"

	"github.com/livekit/sip/pkg/config"
	"github.com/livekit/sip/pkg/registrar"
)

func TestCallerStatusFor(t *testing.T) {
	assert.Equal(t, sip.StatusBusyHere, callerStatusFor([]int{408, 486}), "any busy device: busy")
	assert.Equal(t, sip.StatusBusyHere, callerStatusFor([]int{603}), "declined: busy")
	assert.Equal(t, sip.StatusTemporarilyUnavailable, callerStatusFor([]int{408, 487}))
	assert.Equal(t, sip.StatusTemporarilyUnavailable, callerStatusFor(nil))
}

func TestPBXIdentity(t *testing.T) {
	assert.Equal(t, "sip_1001_abcdefgh", pbxIdentity("1001", "SCL_abcdefghijk"))
	assert.Equal(t, "sip_1001_xy", pbxIdentity("1001", "xy"))
	assert.NotEqual(t, pbxIdentity("1001", "SCL_aaaaaaaa1"), pbxIdentity("1001", "SCL_bbbbbbbb1"),
		"two calls of one extension get distinct identities")
}

func sipSelf(src string) func(b *registrar.Binding) bool {
	return func(b *registrar.Binding) bool { return b.IsSIP() && b.Received == src }
}

func newPBXTestManager(t *testing.T) *callManager {
	t.Helper()
	conf := &config.Config{
		ApiKey: "key", ApiSecret: "secret-secret-secret-secret-secret", WsUrl: "ws://localhost:7880",
		Registrar: config.RegistrarConfig{Enabled: true, Domain: "crc.daakia.ai"},
	}
	require.NoError(t, conf.Registrar.ApplyDefaultsForTest())
	reg, err := registrar.New(conf.Registrar, "NE_test", conf.ApiSecret, registrar.NewMemStore(), logger.GetLogger())
	require.NoError(t, err)
	return &callManager{conf: conf, registrar: reg, log: logger.GetLogger()}
}

func TestPBXDispatch(t *testing.T) {
	cm := newPBXTestManager(t)
	caller := registrar.Caller{Extension: "1001", DisplayName: "Room A"}
	bindings := []*registrar.Binding{{Contact: "sip:1002@192.168.1.20", Received: "203.0.113.20:5060"}}
	p := cm.newPBXCall(logger.GetLogger(), caller, "1002", bindings, sipSelf("203.0.113.9:5060"), "SCL_callerid1234")
	assert.Equal(t, "ext-1001", p.room, "the caller's room")

	d, err := p.dispatch()
	require.NoError(t, err)
	assert.Equal(t, DispatchAccept, d.Result)
	assert.Equal(t, "ext-1001", d.Room.RoomName)
	assert.Equal(t, "ws://localhost:7880", d.Room.WsUrl)
	assert.Equal(t, "sip_1001_callerid", d.Room.Participant.Identity)
	assert.Equal(t, "Room A (1001)", d.Room.Participant.Name)
	assert.Equal(t, "1002", d.Room.Participant.Attributes[AttrPBXCallee])
	assert.Equal(t, livekit.SIPStatusCode_SIP_STATUS_TEMPORARILY_UNAVAILABLE, d.RingingTimeoutStatus)
	assert.Greater(t, d.RingingTimeout, 45*time.Second, "the callee legs time out first")
	assert.Empty(t, d.Room.Token, "the room connection signs a SIP participant token itself")
}

func TestPBXCallingOwnExtension(t *testing.T) {
	cm := newPBXTestManager(t)
	caller := registrar.Caller{Extension: "1001"}
	desk := &registrar.Binding{Contact: "sip:1001@192.168.1.9", Received: "203.0.113.9:5060"}
	phone := &registrar.Binding{Contact: "sip:1001@10.0.0.5", Received: "198.51.100.5:5060"}
	p := cm.newPBXCall(logger.GetLogger(), caller, "1001", []*registrar.Binding{desk, phone}, sipSelf("203.0.113.9:5060"), "SCL_x")
	assert.Equal(t, []*registrar.Binding{phone}, p.bindings, "the calling device does not ring itself")

	// An H.323 endpoint calling its own extension: its other devices, SIP and H.323, ring.
	poly := &registrar.Binding{Protocol: registrar.ProtocolH323, DeviceID: "ep1", Received: "203.0.113.9:1719"}
	other := &registrar.Binding{Protocol: registrar.ProtocolH323, DeviceID: "ep2", Received: "203.0.113.9:1719"}
	p = cm.newPBXCall(logger.GetLogger(), caller, "1001", []*registrar.Binding{desk, poly, other}, func(b *registrar.Binding) bool {
		return b.Protocol == registrar.ProtocolH323 && b.DeviceID == "ep1"
	}, "SCL_y")
	assert.Equal(t, []*registrar.Binding{desk, other}, p.bindings)
}

func TestPBXAllLegsFail(t *testing.T) {
	cm := newPBXTestManager(t)
	p := cm.newPBXCall(logger.GetLogger(), registrar.Caller{Extension: "1001"}, "1002", nil, nil, "SCL_x")
	a, b := &pbxLeg{cancel: func() {}}, &pbxLeg{cancel: func() {}}
	p.legs = []*pbxLeg{a, b}
	p.legFailed(a, 408)
	select {
	case <-p.failed:
		t.Fatal("one device is still ringing")
	default:
	}
	p.legFailed(b, 486)
	assert.Equal(t, sip.StatusBusyHere, <-p.failed)

	// No device left to ring (e.g. calling yourself from your only device): busy.
	p = cm.newPBXCall(logger.GetLogger(), registrar.Caller{Extension: "1001"}, "1002", nil, nil, "SCL_y")
	p.ring(t.Context(), func() {})
	assert.Equal(t, sip.StatusBusyHere, <-p.failed)
}

func TestApplyInviteResponseKeepsPinnedDestination(t *testing.T) {
	newReq := func() *sip.Request {
		uri := sip.Uri{Scheme: "sip", User: "1002", Host: "192.168.1.20", Port: 5060}
		req := sip.NewRequest(sip.INVITE, uri)
		req.SetDestination("203.0.113.20:41234")
		return req
	}
	res := func(contact string) *sip.Response {
		r := sip.NewResponse(200, "OK")
		var c sip.ContactHeader
		c.Address = sip.Uri{Scheme: "sip", User: "1002", Host: contact, Port: 5060}
		r.AppendHeader(&c)
		return r
	}

	req := newReq()
	applyInviteResponse(req, res("192.168.1.21"), "203.0.113.20:41234")
	assert.Equal(t, "203.0.113.20:41234", req.Destination(), "a private Contact is unreachable: keep the observed address")

	req = newReq()
	applyInviteResponse(req, res("192.168.1.21"), "")
	assert.Equal(t, "192.168.1.21:5060", req.Destination(), "without a pinned address the Contact is used, as before")
}
