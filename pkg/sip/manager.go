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
	"errors"
	"log/slog"
	"sync"

	"github.com/frostbyte73/core"
	"github.com/hashicorp/golang-lru/v2/expirable"
	"golang.org/x/exp/maps"

	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
	"github.com/livekit/protocol/rpc"
	"github.com/livekit/sipgo/sip"
	"github.com/livekit/sipgo/transaction"
	"github.com/livekit/sipgo/transport"

	"github.com/livekit/sip/pkg/config"
	"github.com/livekit/sip/pkg/sealer"
	"github.com/livekit/sip/pkg/stats"
)

// CallManager coordinates the lifecycle of calls (signalling, media, teardown,
// etc.)
type CallManager interface {
	// Lifecycle
	Start(tr SIPTransport, cli *Client, sconf *ServiceConfig)
	SetHandler(handler Handler)
	ActiveCalls() ActiveCalls
	GetCallForwardingInfo(callID string, headers []string) (*CallForwardingInfo, error)
	Stop()

	// SIP Handlers
	HandleInvite(log *slog.Logger, req *sip.Request, tx sip.ServerTransaction)
	HandleAck(log *slog.Logger, req *sip.Request, tx sip.ServerTransaction)
	HandleCancel(log *slog.Logger, req *sip.Request, tx sip.ServerTransaction)
	HandleBye(log *slog.Logger, req *sip.Request, tx sip.ServerTransaction)
	HandleNotify(log *slog.Logger, req *sip.Request, tx sip.ServerTransaction)
	HandleOptions(log *slog.Logger, req *sip.Request, tx sip.ServerTransaction)
	HandleNoRoute(log *slog.Logger, req *sip.Request, tx sip.ServerTransaction)

	// RPC Handlers
	CreateSIPParticipant(ctx context.Context, req *rpc.InternalCreateSIPParticipantRequest) (*rpc.InternalCreateSIPParticipantResponse, error)
	TransferSIPParticipant(ctx context.Context, req *rpc.InternalTransferSIPParticipantRequest) (*rpc.InternalTransferSIPParticipantResponse, error)
}

// SIPTransport can send SIP messages.
type SIPTransport interface {
	transportLayer() *transport.Layer
	transactionLayer() *transaction.Layer
}

type callManager struct {
	log             logger.Logger
	mon             *stats.Monitor
	region          string
	tr              SIPTransport
	getStateHandler GetStateHandler
	getRoom         GetRoomFunc
	preferredRegion func(wsURL string) *livekit.RegionInfo
	sealer          sealer.Sealer

	closing            core.Fuse
	cmu                sync.RWMutex
	claimedIDs         map[LocalTag]*callClaim
	byLocalTag         map[LocalTag]*inboundCall
	activeCalls        map[LocalTag]*outboundCall
	provisionalInvites *expirable.LRU[[2]string, LocalTag]
	rejectedInvites    *expirable.LRU[[2]string, rejectedInviteResponse]

	infos struct {
		sync.Mutex
		byLocalTag *expirable.LRU[LocalTag, *inboundCallInfo]
	}

	handler Handler
	conf    *config.Config
	sconf   *ServiceConfig

	cli *Client

	res mediaRes

	mu               sync.Mutex // protects pendingTransfers
	pendingTransfers map[LocalTag]*PendingTransfer
}

var _ CallManager = (*callManager)(nil)

type CallManagerOption func(s *callManager)

func WithGetRoom(fn GetRoomFunc) CallManagerOption {
	return func(cm *callManager) {
		if fn != nil {
			cm.getRoom = fn
		}
	}
}

// WithPreferredRegion sets a function that returns the region to try first
// when SIP joins a room through wsURL. The function returns nil for no
// preference.
func WithPreferredRegion(fn func(wsURL string) *livekit.RegionInfo) CallManagerOption {
	return func(cm *callManager) {
		cm.preferredRegion = fn
	}
}

func (cm *callManager) withPreferredRegion(rconf RoomConfig) RoomConfig {
	if cm.preferredRegion != nil {
		wsURL := rconf.WsUrl
		if wsURL == "" {
			wsURL = cm.conf.WsUrl // as in Room.Connect
		}
		rconf.PreferredRegion = cm.preferredRegion(wsURL)
	}
	return rconf
}

// NewCallManager returns the default CallManager.
func NewCallManager(region string, conf *config.Config, log logger.Logger, mon *stats.Monitor, sealer sealer.Sealer, getStateHandler GetStateHandler, options ...CallManagerOption) (CallManager, error) {
	if sealer == nil {
		return nil, errors.New("no sealer provided")
	}
	return newCallManager(nil, nil, region, conf, nil, log, mon, sealer, getStateHandler, options...), nil
}

func newCallManager(tr SIPTransport, cli *Client, region string, conf *config.Config, sconf *ServiceConfig, log logger.Logger, mon *stats.Monitor, sealer sealer.Sealer, getStateHandler GetStateHandler, options ...CallManagerOption) *callManager {
	if log == nil {
		log = logger.GetLogger()
	}
	s := &callManager{
		log:                log,
		mon:                mon,
		region:             region,
		tr:                 tr,
		cli:                cli,
		conf:               conf,
		sconf:              sconf,
		getStateHandler:    getStateHandler,
		sealer:             sealer,
		getRoom:            DefaultGetRoomFunc,
		claimedIDs:         make(map[LocalTag]*callClaim),
		byLocalTag:         make(map[LocalTag]*inboundCall),
		activeCalls:        make(map[LocalTag]*outboundCall),
		pendingTransfers:   make(map[LocalTag]*PendingTransfer),
		provisionalInvites: expirable.NewLRU[[2]string, LocalTag](maxCallCache, nil, callCacheTTL),
	}
	if !conf.DisableRejectedInviteCache {
		s.rejectedInvites = expirable.NewLRU[[2]string, rejectedInviteResponse](maxCallCache, nil, callCacheTTL)
	}
	for _, option := range options {
		option(s)
	}
	s.infos.byLocalTag = expirable.NewLRU[LocalTag, *inboundCallInfo](maxCallCache, nil, callCacheTTL)
	s.initMediaRes()
	return s
}

// Shared by an inbound INVITE and its retries; zero for outbound calls.
type dialogAttempt struct {
	sipCallID string
	from      RemoteTag
}

type callClaim struct {
	id      LocalTag
	attempt dialogAttempt
	cseq    uint32
	creds   string
	live    bool // guarded by callManager.cmu
}

// Returns nil if the ID is taken. A claim whose call does not exist yet loses the ID to a
// later INVITE of its own attempt: a newer CSeq, or new credentials at the same CSeq, which some UAs send.
func (cm *callManager) claimCallID(id LocalTag, attempt dialogAttempt, cseq uint32, creds string) *callClaim {
	cm.cmu.Lock()
	defer cm.cmu.Unlock()
	if held := cm.claimedIDs[id]; held != nil {
		later := cseq > held.cseq || (cseq == held.cseq && creds != "" && creds != held.creds)
		if held.live || held.attempt == (dialogAttempt{}) || held.attempt != attempt || !later {
			return nil
		}
	}
	cl := &callClaim{id: id, attempt: attempt, cseq: cseq, creds: creds}
	cm.claimedIDs[id] = cl
	return cl
}

func (cm *callManager) holdsClaim(cl *callClaim) bool {
	cm.cmu.RLock()
	defer cm.cmu.RUnlock()
	return cm.claimedIDs[cl.id] == cl
}

// Holds the lock while f runs, so a newer INVITE cannot take the ID meanwhile.
func (cm *callManager) whileClaimed(cl *callClaim, f func()) bool {
	cm.cmu.RLock()
	defer cm.cmu.RUnlock()
	if cm.claimedIDs[cl.id] != cl {
		return false
	}
	f()
	return true
}

// After it, nothing can take the ID until the call releases it.
func (cm *callManager) commitClaim(cl *callClaim) bool {
	cm.cmu.Lock()
	defer cm.cmu.Unlock()
	if cm.claimedIDs[cl.id] != cl {
		return false
	}
	cl.live = true
	return true
}

func (cm *callManager) releaseCall(cl *callClaim) {
	cm.cmu.Lock()
	defer cm.cmu.Unlock()
	if cm.claimedIDs[cl.id] != cl {
		return
	}
	delete(cm.claimedIDs, cl.id)
	delete(cm.byLocalTag, cl.id)
	delete(cm.activeCalls, cl.id)
}

func (cm *callManager) inboundDialog(id LocalTag, req *sip.Request) *inboundCall {
	cm.cmu.RLock()
	c := cm.byLocalTag[id]
	cm.cmu.RUnlock()
	if c == nil || !inDialog(req, c.cc.SIPCallID(), c.cc.Tag()) {
		return nil
	}
	return c
}

func (cm *callManager) outboundDialog(id LocalTag, req *sip.Request) *outboundCall {
	cm.cmu.RLock()
	c := cm.activeCalls[id]
	cm.cmu.RUnlock()
	if c == nil || !inDialog(req, c.cc.callID, c.cc.Tag()) {
		return nil
	}
	return c
}

// RFC 3261 section 12.2.2 matches a dialog by local tag, Call-ID and remote tag. The local
// tag is the LiveKit call ID, which room members can read, so it alone must not select the call.
func inDialog(req *sip.Request, sipCallID string, remote RemoteTag) bool {
	callID, from := req.CallID(), req.From()
	if callID == nil || from == nil {
		return false
	}
	// An outbound call has no remote tag until it is answered.
	tag, _ := getTagFrom(from.Params)
	return remote != "" && callID.Value() == sipCallID && tag == remote
}

func (cm *callManager) Start(tr SIPTransport, cli *Client, sconf *ServiceConfig) {
	cm.tr = tr
	cm.cli = cli
	cm.sconf = sconf
}

func (cm *callManager) SetHandler(handler Handler) {
	cm.handler = handler
}

func (cm *callManager) ContactURI(tr Transport) URI {
	return getContactURI(cm.conf, cm.sconf.SignalingIP, tr)
}

func (cm *callManager) ActiveCalls() ActiveCalls {
	cm.cmu.RLock()
	outboundSamples, outboundTotal := sampleMap(5, cm.activeCalls, func(v *outboundCall) string {
		if v == nil || v.cc == nil {
			return "<nil>"
		}
		return string(v.cc.id)
	})

	inboundSamples, inboundTotal := sampleMap(5, cm.byLocalTag, func(v *inboundCall) string {
		if v == nil || v.cc == nil {
			return "<nil>"
		}
		return string(v.cc.id)
	})
	cm.cmu.RUnlock()

	return ActiveCalls{
		Inbound:   inboundTotal,
		Outbound:  outboundTotal,
		SampleIDs: append(outboundSamples, inboundSamples...),
	}
}

// Stop shuts down all active calls.
func (cm *callManager) Stop() {
	ctx := context.Background()
	cm.closing.Break()
	cm.cmu.Lock()
	outCalls := maps.Values(cm.activeCalls)
	cm.activeCalls = make(map[LocalTag]*outboundCall)
	calls := maps.Values(cm.byLocalTag)
	cm.byLocalTag = make(map[LocalTag]*inboundCall)
	cm.cmu.Unlock()
	for _, c := range outCalls {
		c.Close(ctx)
	}
	for _, c := range calls {
		c.Shutdown(ctx)
	}
}
