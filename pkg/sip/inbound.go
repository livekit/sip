// Copyright 2023 LiveKit, Inc.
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
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/frostbyte73/core"
	"github.com/icholy/digest"

	msdk "github.com/livekit/media-sdk"
	"github.com/livekit/media-sdk/dtmf"
	"github.com/livekit/media-sdk/mixer"
	"github.com/livekit/media-sdk/res"
	"github.com/livekit/media-sdk/rtp"
	"github.com/livekit/media-sdk/sdp"
	"github.com/livekit/media-sdk/tones"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
	"github.com/livekit/protocol/rpc"
	lksip "github.com/livekit/protocol/sip"
	"github.com/livekit/protocol/utils/traceid"
	"github.com/livekit/psrpc"
	"github.com/livekit/sipgo/sip"

	"github.com/livekit/sip/pkg/config"
	"github.com/livekit/sip/pkg/stats"
)

const (
	statsInterval = time.Minute

	stateUpdateTick = 10 * time.Minute

	// audioBridgeMaxDelay delays sending audio for certain time, unless RTP packet is received.
	// This is done because of audio cutoff at the beginning of calls observed in the wild.
	audioBridgeMaxDelay = 1 * time.Second

	// holdTransferRecheck is how often a call on hold that is past its deadline
	// checks if a transfer that keeps it up has failed.
	holdTransferRecheck = 500 * time.Millisecond

	inviteOkRetryInterval      = 250 * time.Millisecond // 1/2 of T1 for faster recovery
	inviteOkRetryIntervalMax   = 3 * time.Second
	inviteOKRetryAttempts      = 5
	inviteOKRetryAttemptsNoACK = 2
	inviteOkAckLateTimeout     = inviteOkRetryIntervalMax
	authChallengeTimeout       = 30 * time.Second
)

var allowHeader = sip.NewHeader("Allow", "INVITE, ACK, CANCEL, BYE, NOTIFY, REFER, MESSAGE, OPTIONS, INFO, SUBSCRIBE")

var errNoACK = errors.New("no ACK received for 200 OK")

// RFC 3261 §21.4.27 / §14.2 — glare: INVITE received while an INVITE we sent is in progress.
const statusRequestPending sip.StatusCode = 491

const contentTypeSDP string = "application/sdp"

// hashPassword creates a SHA256 hash of the password for logging purposes
func hashPassword(password string) string {
	if password == "" {
		return "<empty>"
	}
	hash := sha256.Sum256([]byte(password))
	return hex.EncodeToString(hash[:8]) // Use first 8 bytes for shorter hash
}

type inboundCallInfo struct {
	sync.Mutex
	cseq           uint32
	cseqAuth       uint32
	invites        uint32
	invitesAuth    uint32
	challengeTimer *time.Timer // pending finalization of a challenged INVITE
}

func inviteHasAuth(r *sip.Request) bool {
	return r.GetHeader("Proxy-Authorization") != nil ||
		r.GetHeader("Authorization") != nil
}

func (c *inboundCallInfo) countInvite(log logger.Logger, req *sip.Request) {
	hasAuth := inviteHasAuth(req)
	cseq := req.CSeq()
	if cseq == nil {
		return
	}
	c.Lock()
	defer c.Unlock()
	cseqPtr := &c.cseq
	countPtr := &c.invites
	name := "invite"
	if hasAuth {
		cseqPtr = &c.cseqAuth
		countPtr = &c.invitesAuth
		name = "invite with auth"
	}
	if *cseqPtr == 0 {
		*cseqPtr = cseq.SeqNo
	}
	if cseq.SeqNo > *cseqPtr {
		return // reinvite
	}
	*countPtr++
	if *countPtr > 1 {
		log.Warnw("remote appears to be retrying an "+name, nil, "invites", *countPtr, "cseq", *cseqPtr)
	}
}

// startChallengeTimer calls fire after d unless stopChallengeTimer or another
// startChallengeTimer comes first. It replaces any pending timer.
func (c *inboundCallInfo) startChallengeTimer(d time.Duration, fire func()) {
	c.Lock()
	defer c.Unlock()
	c.stopChallengeTimerLocked()
	var t *time.Timer
	t = time.AfterFunc(d, func() {
		// The timer may have fired just as it was stopped or replaced: only the current one fires.
		c.Lock()
		current := c.challengeTimer == t
		if current {
			c.challengeTimer = nil
		}
		c.Unlock()
		if current {
			fire()
		}
	})
	c.challengeTimer = t
}

// stopChallengeTimer cancels the pending timer, if any.
func (c *inboundCallInfo) stopChallengeTimer() {
	c.Lock()
	defer c.Unlock()
	c.stopChallengeTimerLocked()
}

func (c *inboundCallInfo) stopChallengeTimerLocked() {
	if c.challengeTimer != nil {
		c.challengeTimer.Stop()
		c.challengeTimer = nil
	}
}

// TODO(alexfish): Move this into manager.go
func (cm *callManager) getCallInfo(id LocalTag) *inboundCallInfo {
	c, _ := cm.infos.byLocalTag.Get(id)
	if c != nil {
		return c
	}
	cm.infos.Lock()
	defer cm.infos.Unlock()
	c, _ = cm.infos.byLocalTag.Get(id)
	if c != nil {
		return c
	}
	c = &inboundCallInfo{}
	cm.infos.byLocalTag.Add(id, c)
	return c
}

// handleInviteAuth performs SIP digest authentication on an inbound INVITE.
// Returns a Result and an optional Header to attach to responses.
// Result.Code: StatusOK means authenticated, or no need in auth. Any other code
// is the response the caller must send, with the header appended if non-nil.
// TODO(alexfish): Move this into manager.go
func (cm *callManager) handleInviteAuth(log logger.Logger, req *sip.Request, auth InboundAuth) (Result, sip.Header) {
	if auth.Realm == "" {
		auth.Realm = UserAgent
	}
	log = log.WithValues(
		"username", auth.Username,
		"passwordHash", hashPassword(auth.Password),
		"method", req.Method.String(),
		"uri", req.Recipient.String(),
	)

	log.Infow("Starting SIP invite authentication")

	if auth.Username == "" || auth.Password == "" {
		log.Debugw("Skipping authentication - no credentials provided")
		return Result{Code: sip.StatusOK}, nil
	}

	result, stale := cm.validateAuthorization(log, req, auth)
	if result.Code != sip.StatusProxyAuthRequired {
		return result, nil // success or explicit failure
	}

	log.Infow("No valid auth found, issuing a new challenge")

	sipCallID := ""
	if h := req.CallID(); h != nil {
		sipCallID = h.Value()
	}

	nonce, err := issueDigestNonce(cm.sealer, sipCallID, time.Now())
	if err != nil {
		log.Errorw("Failed to issue digest nonce", err)
		return Result{Code: sip.StatusInternalServerError, Status: "Internal error"}, nil
	}
	chal := digest.Challenge{
		Realm:     auth.Realm,
		Nonce:     nonce,
		Algorithm: "MD5",
		Stale:     stale,
	}
	log.Debugw("Created digest challenge",
		"realm", chal.Realm,
		"nonce", chal.Nonce,
		"algorithm", chal.Algorithm,
	)
	return Result{Code: sip.StatusProxyAuthRequired, Status: "Unauthorized"}, sip.NewHeader("Proxy-Authenticate", chal.String())
}

func (cm *callManager) validateAuthorization(log logger.Logger, req *sip.Request, auth InboundAuth) (result Result, stale bool) {
	h := req.GetHeader("Proxy-Authorization")
	if h == nil {
		return Result{Code: sip.StatusProxyAuthRequired}, false
	}
	credentials := h.Value()
	sipCallID := ""
	if h := req.CallID(); h != nil {
		sipCallID = h.Value()
	}

	log.Debugw("Found Proxy-Authorization header, parsing credentials")
	cred, err := digest.ParseCredentials(credentials)
	if err != nil {
		log.Warnw("Failed to parse Proxy-Authorization credentials", err,
			"headerValue", credentials,
		)
		return Result{Code: sip.StatusUnauthorized, Status: "Bad credentials"}, false
	}

	// Set credURI and credUsername in logger early to avoid repetitive logging
	log = log.WithValues("credURI", cred.URI, "credUsername", cred.Username)

	log.Debugw("Parsed credentials successfully", "cred", cred)

	// Validate that the username in the request matches the expected username
	if cred.Username != auth.Username {
		log.Warnw("Authentication failed - username mismatch", errors.New("username mismatch"),
			"expectedUsername", auth.Username,
			"receivedUsername", cred.Username,
		)
		return Result{Code: sip.StatusUnauthorized, Status: "Unauthorized"}, false
	}

	// The nonce proves its own origin, so the challenge may have been sent by another server.
	if err := checkDigestNonce(cm.sealer, cred.Nonce, sipCallID, time.Now()); err != nil {
		if !errors.Is(err, errDigestNonceExpired) {
			log.Warnw("Authentication failed - invalid nonce", err, "nonce", cred.Nonce)
			return Result{Code: sip.StatusUnauthorized, Status: "Bad credentials"}, false
		}
		stale = true
	}

	chal := digest.Challenge{
		Realm:     auth.Realm,
		Nonce:     cred.Nonce,
		Algorithm: "MD5",
	}
	log.Debugw("Computing digest response",
		"challengeRealm", chal.Realm,
		"challengeNonce", chal.Nonce,
		"challengeAlgorithm", chal.Algorithm,
	)

	digCred, err := digest.Digest(&chal, digest.Options{
		Method:   "INVITE",
		URI:      cred.URI,
		Username: cred.Username,
		Password: auth.Password,
	})

	if err != nil {
		log.Warnw("Failed to compute digest response", err)
		return Result{Code: sip.StatusUnauthorized, Status: "Bad credentials"}, false
	}

	log.Debugw("Digest computation completed",
		"expectedResponse", digCred.Response,
		"receivedResponse", cred.Response,
		"responsesMatch", cred.Response == digCred.Response,
	)

	if cred.Response != digCred.Response {
		log.Warnw("Authentication failed - response mismatch", errors.New("response mismatch"),
			"expectedResponse", digCred.Response,
			"receivedResponse", cred.Response,
		)
		return Result{Code: sip.StatusUnauthorized, Status: "Unauthorized"}, false
	}

	if stale {
		log.Infow("Authentication failed - stale nonce", "nonce", cred.Nonce)
		return Result{Code: sip.StatusProxyAuthRequired, Status: "Expired nonce"}, true
	}

	log.Infow("SIP invite authentication successful")
	return Result{Code: sip.StatusOK, Status: "OK"}, false
}

func sdpBodyFromRequest(req *sip.Request) []byte {
	ct := req.ContentType()
	if ct != nil && ct.Value() != contentTypeSDP {
		return nil
	}
	return req.Body()
}

func providerLabel(p *livekit.ProviderInfo) string {
	switch p.GetType() {
	case livekit.ProviderType_PROVIDER_TYPE_INTERNAL:
		internalPrefix := "internal/"
		if name := p.GetName(); name != "" {
			return internalPrefix + strings.ToLower(name)
		}

		return internalPrefix + stats.ProviderUnknown
	case livekit.ProviderType_PROVIDER_TYPE_EXTERNAL:
		// External names are customer-supplied trunk names, left out to keep the label bounded.
		return "external"
	default:
		return stats.ProviderUnknown
	}
}

// TODO(alexfish): Move this into manager.go
func (cm *callManager) HandleInvite(log *slog.Logger, req *sip.Request, tx sip.ServerTransaction) {
	// Error processed in defer
	_ = cm.processInvite(req, tx)
}

// newState creates the call state from the auth result. The state's handler
// is chosen by project, so it can't exist before the auth lookup answers.
func (cm *callManager) newState(r AuthInfo, cc *sipInbound) *CallState {
	initial := &livekit.SIPCallInfo{
		CallId:        string(cc.ID()),
		Region:        cm.region,
		FromUri:       CreateURIFromUserAndAddress(cc.From().User, cc.Source().String(), cc.Transport()).ToSIPUri(),
		ToUri:         CreateURIFromUserAndAddress(cc.To().User, cc.To().Host, cc.Transport()).ToSIPUri(),
		CallStatus:    livekit.SIPCallStatus_SCS_CALL_INCOMING,
		CallDirection: livekit.SIPCallDirection_SCD_INBOUND,
		CreatedAtNs:   time.Now().UnixNano(),
		TrunkId:       r.TrunkID,
		ProviderInfo:  r.ProviderInfo,
		SipCallId:     cc.SIPCallID(),
	}
	st := NewCallState(cm.getStateHandler(r.ProjectID, r.Observability, initial), initial)
	cc.state.Store(st)
	// The INVITE and the 100 Trying happened before the call state existed;
	// report them now with their original times.
	st.EmitSignalingEvent(SignalingEvent{
		Type:      EventInviteReceived,
		Time:      cc.InviteAt(),
		SIPMethod: string(sip.INVITE),
		CSeq:      cc.InviteCSeq(),
		Transport: cc.Transport(),
	})
	if tryingTime := cc.TryingAt(); !tryingTime.IsZero() {
		st.EmitSignalingEvent(inviteResponseEvent(EventTryingSent, tryingTime, int(sip.StatusTrying), cc.InviteCSeq()))
	}
	return st
}

// TODO(alexfish): Move this into manager.go
func (cm *callManager) processInvite(req *sip.Request, tx sip.ServerTransaction) (retErr error) {
	start := time.Now()
	ctx := context.Background()
	ctx, span := Tracer.Start(ctx, "sip.callManager.processInvite")
	defer span.End()

	var state *CallState
	var cc *sipInbound
	var call *inboundCall
	var term stats.Termination // why the INVITE was rejected before a call was set up
	defer func() {
		if state == nil {
			return
		}
		if call == nil {
			// No call was set up: the INVITE was rejected or dropped here.
			// Calls that were set up report their own end in inboundCall.close.
			state.EmitSignalingEvent(callEndedEvent(time.Now(), term, cc.lastStatusCode()))
		}
		state.Update(func(info *livekit.SIPCallInfo) {
			if err := retErr; err != nil && info.Error == "" {
				info.CallStatus = livekit.SIPCallStatus_SCS_ERROR
				info.Error = err.Error()
			} else {
				info.CallStatus = livekit.SIPCallStatus_SCS_DISCONNECTED
			}
			if cc != nil {
				lastStatus := cc.lastCallStatus.Load()
				if lastStatus != nil {
					info.CallStatusCode = &livekit.SIPStatus{
						Code:   lastStatus.Code,
						Status: lastStatus.Status,
					}
				}
			}
			info.EndedAtNs = time.Now().UnixNano()
		})
	}()
	cm.mon.InviteReqRaw(stats.Inbound)

	src, err := netip.ParseAddrPort(req.Source())
	if err != nil {
		tx.Terminate()
		cm.log.Errorw("cannot parse source IP", err, "fromIP", src)
		return psrpc.NewError(psrpc.MalformedRequest, fmt.Errorf("cannot parse source IP: %w", err))
	}

	cc, err = cm.newInbound(req, tx, src, start)
	if err != nil {
		cm.log.Warnw("invalid invite", err)
		if !cm.conf.HideInboundPort {
			r := newResponse(req, sip.StatusBadRequest, "", nil)
			r.AppendHeader(sip.HeaderClone(allowHeader))
			_ = tx.Respond(r)
		}
		tx.Terminate()
		return psrpc.NewError(psrpc.InvalidArgument, fmt.Errorf("invite validation failed: %w", err))
	}
	tid := traceid.FromGUID(string(cc.ID()))
	log := cc.log.WithValues("traceID", tid.String())
	cc.log = log

	// Replay cached final rejection for retries reusing the same Call-ID +
	// From-tag (e.g. provider-level failover after a 4xx). Skips creating
	// a duplicate call object and the OnSessionEnd side-effects that follow.
	if cm.rejectedInvites != nil {
		if prev, ok := cm.rejectedInvites.Get([2]string{cc.SIPCallID(), string(cc.Tag())}); ok {
			log.Debugw("replaying cached INVITE rejection", "status", prev.status, "reason", prev.reason)
			cc.RespondAndDrop(prev.status, prev.reason)
			return nil
		}
	}

	log.Infow("processing invite")

	cm.cmu.RLock()
	existing := cm.byLocalTag[cc.ID()]
	cm.cmu.RUnlock()
	if existing != nil && existing.cc.InviteCSeq() < cc.InviteCSeq() {
		if existing.lateAnswerPending.Load() {
			existing.log().Infow("rejecting reinvite, late answer pending", "cseq", cc.InviteCSeq())
			cc.RejectAsKeepAlive(statusRequestPending, "Request Pending")
			return nil
		}
		if existing.requireSecure.Load() {
			if !cm.handler.IsSecure(req) {
				existing.log().Warnw("rejecting reinvite, secure calls must use TLS", nil, "transport", req.Transport(), "cseq", cc.InviteCSeq())
				cc.RejectAsKeepAlive(sip.StatusForbidden, "Secure Transport Required")
				return nil
			}
		}
		existing.log().Infow("reinvite", "content-length", req.ContentLength(), "cseq", cc.InviteCSeq())
		if err := existing.updateRemoteFromSDP(sdpBodyFromRequest(req)); err != nil {
			cc.RejectReinvite(log, "failed to update inbound call SDP", err)
			return nil
		}
		// TODO(alexfish): Reply with the new SDP.
		cc.AcceptAsKeepAlive(existing.cc.OwnSDP())
		existing.cc.acceptedReinvite(req, cc.InviteCSeq(), sdpBodyFromRequest(req))
		existing.state.EmitDialog(existing.cc.Dialog())
		return nil
	}

	// Process reinvite for existing outbound calls
	// TODO(alexfish): Consider moving this to outbound
	oc := cm.getActiveCall(cc.ID())
	newCSeq := cc.InviteCSeq()

	// TODO(alexfish): Reply with an error if the new sequence number is
	// strictly less than the existing one.
	if oc != nil && oc.cc.InviteCSeq() < newCSeq {
		if oc.sipConf.requireSecure {
			if !cm.handler.IsSecure(req) {
				oc.log().Warnw("rejecting reinvite, secure calls must use TLS", nil, "transport", req.Transport(), "cseq", newCSeq)
				cc.RejectAsKeepAlive(sip.StatusForbidden, "Secure Transport Required")
				return nil
			}
		}
		localSDP, err := oc.media.GetLocalSDP()
		if err != nil || len(localSDP) == 0 {
			oc.log().Warnw("outbound call does not have an SDP", err)
			cc.RejectAsKeepAlive(statusRequestPending, "Request Pending")
			return nil
		}
		oc.log().Infow("accepting reinvite", "content-length", req.ContentLength(), "cseq", cc.InviteCSeq())
		if err := oc.updateRemoteFromSDP(sdpBodyFromRequest(req)); err != nil {
			cc.RejectReinvite(log, "failed to update outbound call SDP", err)
			return nil
		}
		oc.cc.RecordInvite(newCSeq)
		// TODO(alexfish): Reply with the new SDP.
		cc.AcceptAsKeepAlive(localSDP)
		oc.cc.acceptedReinvite(req, sdpBodyFromRequest(req), localSDP)
		oc.state.EmitDialog(oc.cc.Dialog())
		return nil
	}

	from, to := cc.From(), cc.To()

	cmon := cm.mon.NewCall(stats.Inbound, from.Host, to.Host)
	rejectInvite := func(t stats.Termination) {
		term = t
		cmon.InviteErrorShort(t)
	}
	cmon.InviteReq()
	defer cmon.SessionDur()()
	var checkDurOnce sync.Once
	checkDur := cmon.CheckDur()
	checked := func() {
		checkDurOnce.Do(func() {
			checkDur(time.Since(cc.InviteAt()))
		})
	}
	defer checked()
	joinDur := cmon.JoinDur()

	if !cm.conf.HideInboundPort {
		cc.Processing()
	}

	callInfo := &rpc.SIPCall{
		LkCallId:  string(cc.ID()),
		SipCallId: cc.SIPCallID(),
		SourceIp:  cc.Source().Addr().String(),
		Address:   ToSIPUri("", cc.Address()),
		From:      ToSIPUri("", from),
		To:        ToSIPUri("", to),
	}
	rheaders := cc.RemoteHeaders()
	cm.handler.OnInboundInfo(log, callInfo, rheaders)
	for _, h := range rheaders {
		switch h := h.(type) {
		case *sip.ViaHeader:
			callInfo.Via = append(callInfo.Via, &livekit.SIPUri{
				Host:      h.Host,
				Port:      uint32(h.Port),
				Transport: SIPTransportFrom(Transport(h.Transport)),
			})
		}
	}

	tauth := cmon.StageDurTimer("get-auth")
	r, err := cm.handler.GetAuthCredentials(ctx, callInfo)
	authDur := tauth()
	authAt := time.Now()
	checked()
	if err != nil {
		rejectInvite(stats.ServerError("auth-error"))
		log.Warnw("Rejecting inbound, auth check failed", err)
		// The project is unknown, but report the INVITE and its rejection anyway:
		// a failing auth lookup is our outage, not the caller's. Only events are
		// sent. The state is not kept, so no call info is flushed upstream.
		st := cm.newState(AuthInfo{}, cc)
		st.EmitSignalingEvent(lookupEvent(EventInviteAuthorized, authAt, authDur, "error"))
		cc.RespondAndDrop(sip.StatusServiceUnavailable, "Try again later")
		st.EmitSignalingEvent(callEndedEvent(time.Now(), term, cc.lastStatusCode()))
		return psrpc.NewError(psrpc.PermissionDenied, fmt.Errorf("rejecting inbound, auth check failed: %w", err))
	}
	if r.ProjectID != "" {
		log = log.WithValues("projectID", r.ProjectID)
	}
	if r.TrunkID != "" {
		log = log.WithValues("sipTrunk", r.TrunkID)
	}
	cmon.SetProvider(providerLabel(r.ProviderInfo))

	state = cm.newState(r, cc)
	state.Flush()
	state.EmitSignalingEvent(lookupEvent(EventInviteAuthorized, authAt, authDur, authResultName(r.Result)))

	switch r.Result {
	case AuthDrop:
		rejectInvite(stats.ClientError("flood"))
		log.Debugw("Dropping inbound flood")
		cc.Drop()
		return psrpc.NewErrorf(psrpc.PermissionDenied, "call was not authorized by trunk configuration")
	case AuthNotFound:
		rejectInvite(stats.ClientError("no-rule"))
		log.Warnw("Rejecting inbound, doesn't match any Trunks", nil)
		cc.RespondAndDrop(sip.StatusNotFound, "Does not match any SIP Trunks")
		return psrpc.NewErrorf(psrpc.NotFound, "no trunk configuration for call")
	case AuthQuotaExceeded:
		rejectInvite(stats.ClientError("quota-exceeded"))
		log.Warnw("Rejecting inbound, quota exceeded", nil)
		cc.RespondAndDrop(sip.StatusServiceUnavailable, "Service temporarily unavailable")
		return psrpc.NewErrorf(psrpc.ResourceExhausted, "quota limit exceeded")
	case AuthNoTrunkFound:
		rejectInvite(stats.ClientError("no-trunk"))
		log.Warnw("Rejecting inbound, no trunk found", nil)
		cc.RespondAndDrop(sip.StatusNotFound, "No trunk found")
		return psrpc.NewErrorf(psrpc.NotFound, "no trunk found for call")
	case AuthRouteNotAllowed:
		rejectInvite(stats.ClientError("route-not-allowed"))
		log.Warnw("Rejecting inbound, route not allowed", nil)
		cc.RespondAndDrop(sip.StatusServiceUnavailable, "Service temporarily unavailable")
		return psrpc.NewErrorf(psrpc.PermissionDenied, "route not allowed")
	case AuthFailureOther:
		rejectInvite(stats.ClientError("auth-other"))
		cc.RespondAndDrop(sip.StatusForbidden, "Auth failure")
		return psrpc.NewErrorf(psrpc.PermissionDenied, "auth failure")
	case AuthRejectedAsError:
		rejectInvite(stats.ClientError("auth-rejected-as-error"))
		log.Warnw("Rejecting inbound, auth service returned a rejection as an error", nil)
		cc.RespondAndDrop(sip.StatusForbidden, "Auth failure")
		return psrpc.NewErrorf(psrpc.PermissionDenied, "call was rejected by the auth service")
	case AuthPassword:
		if cm.conf.HideInboundPort {
			// We will send password request anyway, so might as well signal that the progress is made.
			if cc.Processing() {
				state.EmitSignalingEvent(inviteResponseEvent(EventTryingSent, cc.TryingAt(), int(sip.StatusTrying), cc.InviteCSeq()))
			}
		}
		callInfo := cm.getCallInfo(cc.ID())
		// A new INVITE supersedes the pending challenge.
		callInfo.stopChallengeTimer()
		callInfo.countInvite(log, req)
		status, authHeader := cm.handleInviteAuth(log, req, r.Auth)
		switch status.Code {
		case sip.StatusOK:
			// No issue encountered. Proceed with call setup. Don't send 200 here.
		default: // Any kind of resposne we need to send
			res := newResponse(req, status.Code, status.Status, nil)
			if authHeader != nil {
				res.AppendHeader(authHeader)
			}
			if err := tx.Respond(res); err == nil {
				cc.setLastStatus(status.Code, status.Status)
				if status.Code != sip.StatusProxyAuthRequired {
					// A final rejection, not a 407 challenge.
					cc.emitRejected(status.Code, status.Status)
				}
			}

			// Store (call-ID + from tag) to (to tag) mapping
			cm.cmu.Lock()
			cm.provisionalInvites.Add([2]string{cc.SIPCallID(), string(cc.Tag())}, cc.ID())
			cm.cmu.Unlock()
			rejectInvite(stats.ClientError("unauthorized"))

			if status.Code == sip.StatusProxyAuthRequired {
				// 407 sent: defer finalization to the timer or the next INVITE
				stateRef := state
				state = nil // Prevents other deferred method from finalizing call
				challengedAt := time.Now()
				callInfo.startChallengeTimer(authChallengeTimeout, func() {
					log.Infow("auth challenge timed out without authenticated retry; finalizing call as error",
						"timeout", authChallengeTimeout)
					stateRef.Update(func(info *livekit.SIPCallInfo) {
						info.CallStatus = livekit.SIPCallStatus_SCS_ERROR
						info.Error = "auth challenge issued, no authenticated retry received"
						// EndedAtNs reflects when the call effectively ended.
						info.EndedAtNs = challengedAt.UnixNano()
						info.CallStatusCode = &livekit.SIPStatus{
							Code:   livekit.SIPStatusCode(status.Code),
							Status: status.Status,
						}
					})
					// Same termination the challenge was counted under in processInvite.
					stateRef.EmitSignalingEvent(callEndedEvent(challengedAt, stats.ClientError("unauthorized"), status.Code))
				})
			}
			return psrpc.NewErrorf(psrpc.PermissionDenied, "invalid credentials were provided")
		}
	case AuthAccept:
		cm.getCallInfo(cc.ID()).countInvite(log, req)
		// ok
	}

	call = cm.newInboundCall(ctx, tid, log, cmon, cc, callInfo, state, nil)
	cc.SetCall(call)
	call.joinDur = joinDur
	return call.handleInvite(call.ctx, req, r.TrunkID, cm.conf)
}

// TODO(alexfish): Move this into manager.go
func (cm *callManager) HandleOptions(log *slog.Logger, req *sip.Request, tx sip.ServerTransaction) {
	_ = tx.Respond(newResponse(req, sip.StatusOK, "", nil))
}

// Runs for a CANCEL that did not match an INVITE server transaction.
// Where a matching CANCEL is answered by the tx, these are unexpected CANCEL mesages.
// TODO(alexfish): Move this into manager.go
func (cm *callManager) HandleCancel(log *slog.Logger, req *sip.Request, tx sip.ServerTransaction) {
	// No-op. We are explicitly not replying to this message.
	// This exists here so we don't fall to HandleNoRoute(), which generates a reply.
}

// TODO(alexfish): Move this into manager.go
func (cm *callManager) HandleAck(log *slog.Logger, req *sip.Request, tx sip.ServerTransaction) {
	// Never respond, by convention.
	tag, err := GetLocalTagUAS(req)
	if err != nil {
		return // 2xx ACK requests are a separate tx, and must have to tag
	}
	cm.cmu.RLock()
	c := cm.byLocalTag[tag]
	cm.cmu.RUnlock()
	if c == nil {
		return // Not found
	}
	c.log().Infow("ACK from remote")
	c.cc.AcceptAck(req, tx)
}

// TODO(alexfish): Move this into manager.go
func (cm *callManager) HandleBye(log *slog.Logger, req *sip.Request, tx sip.ServerTransaction) {
	tag, err := GetLocalTagUAS(req)
	if err != nil {
		_ = tx.Respond(newResponse(req, sip.StatusBadRequest, "", nil))
		return
	}

	cm.cmu.RLock()
	c := cm.byLocalTag[tag]
	cm.cmu.RUnlock()
	if c != nil {
		receivedAt := time.Now()
		c.cc.AcceptBye(req, tx)
		var (
			reason    ReasonHeader
			rawReason string
		)
		if h := req.GetHeader("Reason"); h != nil {
			rawReason = h.Value()
			reason, err = ParseReasonHeader(rawReason)
			if err != nil {
				c.log().Warnw("cannot parse reason header", err, "reason-raw", rawReason)
			}
		}
		// sipgo answers a retransmitted BYE itself, but a peer can send a new BYE
		// before close removes the call. It hung up once, so report it once.
		if c.byeReceived.CompareAndSwap(false, true) {
			ev := SignalingEvent{Type: EventByeReceived, Time: receivedAt, SIPMethod: string(sip.BYE), Reason: reasonCause(reason)}
			if cseq := req.CSeq(); cseq != nil {
				ev.CSeq = cseq.SeqNo
			}
			c.state.EmitSignalingEvent(ev)
		}
		c.log().Infow("BYE from remote",
			"reason-type", reason.Type,
			"reason-cause", reason.Cause,
			"reason-text", reason.Text,
			"reason-raw", rawReason,
		)
		c.Bye(reason)
		return
	}
	if !cm.onOutboundBye(req, tx) {
		cm.log.Infow("BYE for non-existent call", "callID", tag)
		_ = tx.Respond(newResponse(req, sip.StatusCallTransactionDoesNotExists, "", nil))
	}
}

// TODO(alexfish): Move this into manager.go
func (cm *callManager) HandleNoRoute(log *slog.Logger, req *sip.Request, tx sip.ServerTransaction) {
	callID := ""
	if h := req.CallID(); h != nil {
		callID = h.Value()
	}
	from := ""
	if h := req.From(); h != nil {
		from = h.Address.String()
	}
	to := ""
	toTag := ""
	if h := req.To(); h != nil {
		to = h.Address.String()
		toTag = h.Params.GetOr("tag", "")
	}
	cm.log.Infow("Inbound SIP request not handled",
		"method", req.Method.String(),
		"sipCallID", callID,
		"callID", toTag,
		"from", from,
		"to", to)
	tx.Respond(newResponse(req, 405, "", nil))
}

// TODO(alexfish): Move this into manager.go
func (cm *callManager) HandleNotify(log *slog.Logger, req *sip.Request, tx sip.ServerTransaction) {
	tag, err := GetLocalTagUAS(req)
	if err != nil {
		_ = tx.Respond(newResponse(req, sip.StatusBadRequest, "", nil))
		return
	}

	cm.cmu.RLock()
	c := cm.byLocalTag[tag]
	cm.cmu.RUnlock()
	if c != nil {
		c.log().Infow("NOTIFY")
		err := c.cc.handleNotify(req, tx)

		code, msg := sipCodeAndMessageFromError(err)

		tx.Respond(newResponse(req, code, msg, nil))

		return
	}
	if !cm.onOutboundNotify(req, tx) {
		cm.log.Infow("NOTIFY for non-existent call")
		_ = tx.Respond(newResponse(req, sip.StatusCallTransactionDoesNotExists, "", nil))
	}
}

type inboundCall struct {
	cm                *callManager
	tid               traceid.ID
	logPtr            atomic.Pointer[logger.Logger]
	cc                *sipInbound
	mon               *stats.CallMonitor
	state             *CallState
	extraAttrs        map[string]string
	attrsToHdr        map[string]string
	ctx               context.Context
	cancel            func()
	closeReason       atomic.Pointer[ReasonHeader]
	byeReceived       atomic.Bool // the remote side's first BYE was reported
	call              *rpc.SIPCall
	mmu               sync.Mutex
	media             MediaPort
	mediaCodecs       *msdk.CodecSet
	dtmf              chan dtmf.Event // buffered
	endCall           chan EndCall    // buffered
	lkRoom            RoomInterface   // LiveKit room; only active after correct pin is entered
	callDur           func() time.Duration
	joinDur           func() time.Duration
	done              atomic.Bool
	started           core.Fuse
	lateAnswerPending atomic.Bool  // later offer generated, answer pending
	transfers         atomic.Int32 // transfers that are in progress or succeeded
	stats             Stats
	sigTs             SignalingTimestamps
	jitterBuf         bool
	projectID         string
	requireSecure     atomic.Bool
	ctl               callController
}

// TODO(alexfish): Move this into manager.go
func (cm *callManager) newInboundCall(
	ctx context.Context,
	tid traceid.ID,
	log logger.Logger,
	mon *stats.CallMonitor,
	cc *sipInbound,
	call *rpc.SIPCall,
	state *CallState,
	extra map[string]string,
) *inboundCall {
	ctx = context.WithoutCancel(ctx)
	// Map known headers immediately on join. The rest of the mapping will be available later.
	extra = HeadersToAttrs(extra, nil, 0, cc, nil)
	c := &inboundCall{
		cm:         cm,
		tid:        tid,
		mon:        mon,
		cc:         cc,
		call:       call,
		state:      state,
		extraAttrs: extra,
		dtmf:       make(chan dtmf.Event, 10),
		endCall:    make(chan EndCall, 1),
		jitterBuf:  SelectValueBool(cm.conf.EnableJitterBuffer, cm.conf.EnableJitterBufferProb),
		projectID:  "", // Will be set in handleInvite when available
	}
	c.stats.Update()
	c.setLog(log.WithValues("jitterBuf", c.jitterBuf))
	// we need it created earlier so that the audio mixer is available for pin prompts
	c.lkRoom = cm.getRoom(c.log(), &c.stats.Room)
	c.ctx, c.cancel = context.WithCancel(ctx)
	c.ctl.media = func() MediaPort {
		c.mmu.Lock()
		defer c.mmu.Unlock()
		return c.media
	}
	cm.cmu.Lock()
	cm.byLocalTag[cc.ID()] = c
	cm.cmu.Unlock()
	c.sigTs.InviteTime = cc.InviteAt()
	c.sigTs.TryingTime = cc.TryingAt()
	return c
}

func (c *inboundCall) forwardingInfo(headers []string) *CallForwardingInfo {
	info := &CallForwardingInfo{
		SIPCallID: string(c.cc.ID()),
		ProjectID: c.projectID,
		Direction: livekit.SIPCallDirection_SCD_INBOUND,
		From:      c.call.GetFrom().GetUser(),
		To:        c.call.GetTo().GetUser(),
		Headers:   make(map[string]string),
	}
	remote := c.cc.RemoteHeaders()
	for _, name := range headers {
		if h := remote.GetHeader(name); h != nil {
			info.Headers[name] = h.Value()
		}
	}
	return info
}

func (c *inboundCall) setLog(log logger.Logger) {
	c.logPtr.Store(&log)
}

func (c *inboundCall) log() logger.Logger {
	ptr := c.logPtr.Load()
	if ptr == nil {
		return nil
	}
	return *ptr
}

func (c *inboundCall) appendLogValues(kvs ...any) {
	c.setLog(c.log().WithValues(kvs...))
}

func (c *inboundCall) mediaTimeout(ctx context.Context) error {
	if c.cc == nil {
		c.closeWithTimeout(ctx, true)
		return psrpc.NewErrorf(psrpc.DeadlineExceeded, "media timeout")
	}
	if !c.cc.GotACK() {
		c.log().Warnw("Media timeout after missing ACK", errNoACK)
		c.closeWithNoACK(ctx)
		return psrpc.NewError(psrpc.DeadlineExceeded, errNoACK)
	}
	c.closeWithTimeout(ctx, false)
	return nil // logged as a warning in close
}

// dispatchAttributes returns the call times for the participant. Zero times are left out.
func (c *inboundCall) dispatchAttributes(pinEnteredAt time.Time) map[string]string {
	attrs := make(map[string]string)
	if !c.sigTs.InviteTime.IsZero() {
		maps.Copy(attrs, lksip.InviteTimeAttributes(c.sigTs.InviteTime))
	}
	if !pinEnteredAt.IsZero() {
		maps.Copy(attrs, lksip.PinEnteredTimeAttributes(pinEnteredAt))
	}
	return attrs
}

func (c *inboundCall) handleInvite(ctx context.Context, req *sip.Request, trunkID string, conf *config.Config) error {
	ctx, span := Tracer.Start(ctx, "sip.inbound.handleInvite")
	defer span.End()
	c.mon.InviteAccept()
	c.mon.CallStart()
	defer c.mon.CallEnd()
	defer c.closeWithTerm(ctx, stats.ServerError("other"))

	// Extract and store the SIP call ID from the request
	if h := req.CallID(); h != nil {
		c.call.SipCallId = h.Value()
	}

	if c.cc.StartRinging() {
		c.sigTs.RingingTime = time.Now()
		c.state.EmitSignalingEvent(inviteResponseEvent(EventRingingSent, c.sigTs.RingingTime, int(sip.StatusRinging), c.cc.InviteCSeq()))
	}
	// Send initial request. In the best case scenario, we will immediately get a room name to join.
	// Otherwise, we could even learn that this number is not allowed and reject the call, or ask for pin if required.
	tdisp := c.mon.StageDurTimer("eval-dispatch")
	disp := c.cm.handler.DispatchCall(ctx, &CallInfo{
		TrunkID:         trunkID,
		Call:            c.call,
		Pin:             "",
		NoPin:           false,
		ExtraAttributes: c.dispatchAttributes(time.Time{}),
	})
	dispDur := tdisp()
	dispEv := lookupEvent(EventCallDispatched, time.Now(), dispDur, dispatchResultName(disp.Result))
	dispEv.DispatchRuleID = disp.DispatchRuleID
	c.state.EmitSignalingEvent(dispEv)
	if disp.MediaConfig == nil {
		disp.MediaConfig = &livekit.SIPMediaConfig{}
	}
	mconf, err := newMediaConfig(disp.MediaConfig, c.cm.conf.MediaTimeout, disp.FeatureFlags)
	if err != nil {
		c.log().Errorw("Cannot create media config", err)
		c.cc.RespondAndDrop(sip.StatusInternalServerError, "")
		c.closeWithTerm(ctx, stats.ServerError("media-config-error"))
		return psrpc.NewError(psrpc.Internal, err)
	}
	if disp.ProjectID != "" {
		c.appendLogValues("projectID", disp.ProjectID)
		c.projectID = disp.ProjectID
		c.ctl.setProjectID(disp.ProjectID)
	}
	if disp.TrunkID != "" {
		c.appendLogValues("sipTrunk", disp.TrunkID)
	}
	if disp.DispatchRuleID != "" {
		c.appendLogValues("sipRule", disp.DispatchRuleID)
	}

	if disp.Result == DispatchAccept {
		c.state.SetDispatchThreadID(dispatchThreadID(disp.Room.RoomConfig))
	}
	c.state.Update(func(info *livekit.SIPCallInfo) {
		info.TrunkId = disp.TrunkID
		info.DispatchRuleId = disp.DispatchRuleID
		info.RoomName = disp.Room.RoomName
		info.ParticipantIdentity = disp.Room.Participant.Identity
		info.ParticipantAttributes = maps.Clone(disp.Room.Participant.Attributes)
		info.MediaEncryption = disp.MediaConfig.GetEncryption().String()
		info.EnabledFeatures = disp.EnabledFeatures
		// Set callidfull in participant attributes for backwards compatibility
		if c.call.SipCallId != "" {
			if info.ParticipantAttributes == nil {
				info.ParticipantAttributes = make(map[string]string)
			}
			info.ParticipantAttributes[AttrSIPCallIDFull] = c.call.SipCallId
		}
	})

	var pinPrompt bool
	switch disp.Result {
	default:
		err := fmt.Errorf("unexpected dispatch result: %v", disp.Result)
		c.log().Errorw("Rejecting inbound call", err)
		c.cc.RespondAndDrop(sip.StatusNotImplemented, "")
		c.closeWithTerm(ctx, stats.ServerError("unexpected-result"))
		return psrpc.NewError(psrpc.Unimplemented, err)
	case DispatchNoRuleDrop:
		c.log().Debugw("Rejecting inbound flood")
		c.cc.Drop()
		c.close(ctx, EndCall{
			Status: callFlood,
			Term:   stats.ClientError("flood"),
		})
		return psrpc.NewErrorf(psrpc.PermissionDenied, "call was not authorized by trunk configuration")
	case DispatchNoRuleReject:
		c.log().Infow("Rejecting inbound call, doesn't match any Dispatch Rules")
		c.cc.RespondAndDrop(sip.StatusNotFound, "Does not match Trunks or Dispatch Rules")
		c.closeWithTerm(ctx, stats.ClientError("no-dispatch"))
		return psrpc.NewErrorf(psrpc.NotFound, "no trunk configuration for call")
	case DispatchServiceUnavailable:
		c.log().Warnw("Rejecting inbound call, dispatch evaluation failed", nil)
		c.cc.RespondAndDrop(sip.StatusServiceUnavailable, "Try again later")
		c.closeWithTerm(ctx, stats.ServerError("dispatch-error"))
		return psrpc.NewErrorf(psrpc.Unavailable, "dispatch rule evaluation unavailable")
	case DispatchAccept:
		pinPrompt = false
	case DispatchRequestPin:
		pinPrompt = true
	}

	if c.cm.handler.RequireSecure(disp.FeatureFlags) {
		c.appendLogValues("requireSecure", true)
		c.requireSecure.Store(true)
		if !c.cm.handler.IsSecure(req) {
			c.log().Warnw("Rejecting inbound call, secure calls must use TLS", nil, "transport", req.Transport())
			c.cc.RespondAndDrop(sip.StatusForbidden, "Secure Transport Required")
			c.closeWithTerm(ctx, stats.ClientError("insecure-transport"))
			return psrpc.NewErrorf(psrpc.FailedPrecondition, "secure calls must use TLS")
		}
		// Re-INVITEs need no check of their own: once the media port requires
		// encryption, it rejects any offer without SRTP.
		if mconf.Encryption != sdp.EncryptionRequire {
			c.log().Warnw("Rejecting inbound call, secure calls must require media encryption", nil,
				"mediaEncryption", disp.MediaConfig.GetEncryption().String())
			c.cc.RespondAndDrop(sip.StatusForbidden, "Secure Media Required")
			c.closeWithTerm(ctx, stats.ClientError("insecure-media-config"))
			return psrpc.NewErrorf(psrpc.FailedPrecondition, "secure calls must require media encryption")
		}
	}

	sdpOffer := req.Body()
	log := c.log()
	if h := req.ContentLength(); h != nil {
		log = log.WithValues("contentLength", int(*h))
	}
	if h := req.ContentType(); h != nil {
		log = log.WithValues("contentType", h.Value())
		switch h.Value() {
		default:
			log.Infow("unsupported offer type")
		case contentTypeSDP:
		}
	} else {
		log.Infow("no offer type specified")
	}

	rejectMedia := func(err error) error {
		sipReason, reasonPhrase := sip.StatusInternalServerError, ""
		log := log.WithValues("sdp", redactSDP(sdpOffer))
		status, term := callDropped, stats.ServerError("media-failed")
		if errors.Is(err, sdp.ErrNoCommonMedia) {
			status, term = callMediaFailed, stats.ClientError("no-common-codec")
			sipReason, reasonPhrase = sip.StatusNotAcceptableHere, "No Acceptable Codec"
		} else if errors.Is(err, sdp.ErrNoCommonCrypto) {
			status, term = callMediaFailed, stats.ClientError("no-common-crypto")
			sipReason, reasonPhrase = sip.StatusNotAcceptableHere, "No Acceptable Encryption Profile"
		} else if e := (SDPError{}); errors.As(err, &e) {
			status, term = callMediaFailed, stats.ClientError("sdp-error")
			sipReason, reasonPhrase = sip.StatusNotAcceptableHere, "Invalid SDP"
		}
		if sipReason >= 500 {
			log.Errorw("Cannot start media", redactErr(err))
		} else {
			log.Warnw("Cannot start media", redactErr(err))
		}
		c.cc.RespondAndDrop(sipReason, reasonPhrase)
		c.close(ctx, EndCall{
			Status: status,
			Term:   term,
		})
		return err
	}

	// If we do not wait for ACK during Accept, we could wait for it later.
	// Otherwise, leave channels nil, so that they never trigger.
	var (
		ackReceived <-chan struct{}
		ackTimeout  <-chan time.Time
	)

	if err := c.createMediaPort(mconf, conf, disp.FeatureFlags); err != nil {
		return rejectMedia(err)
	}

	var sdpBody []byte // To be sent with 200 OK
	var expectingLateAnswer bool
	if len(sdpOffer) == 0 {
		if !featureFlagEnabled(disp.FeatureFlags, lateOfferFeatureFlag) {
			err := SDPError{Err: fmt.Errorf("received INVITE without offer, late offer disabled")}
			return rejectMedia(err)
		}
		log.Infow("later offer enabled")
		expectingLateAnswer = true
		c.lateAnswerPending.Store(true)
		sdpBody, err = c.media.GenerateOffer()
		if err != nil {
			return rejectMedia(err)
		}
		c.mon.SDPSize(len(sdpBody), true, false)
	} else {
		c.mon.SDPSize(len(sdpOffer), true, true)
		sdpBody, err = c.negotiateMedia(sdpOffer)
		if err != nil {
			return rejectMedia(err)
		}
		c.mon.SDPSize(len(sdpBody), false, false)
	}

	ok := false
	if pinPrompt {
		if ok, ackTimeout, err = c.acceptCallAndWaitForMedia(ctx, disp, sdpBody, mconf.MediaTimeout, expectingLateAnswer); !ok {
			return err // could be success if the caller hung up
		}
		disp, ok, err = c.pinPrompt(ctx, trunkID)
		if !ok {
			return err // already sent a response. Could be success if user hung up
		}
		// The dispatch that accepts the PIN names the thread.
		c.state.SetDispatchThreadID(dispatchThreadID(disp.Room.RoomConfig))
	}

	p := &disp.Room.Participant
	p.Attributes = headersToAttrs(c.log(), p.Attributes, disp.HeadersToAttributes, disp.IncludeHeaders, c.cc, nil)
	if disp.MaxCallDuration <= 0 || disp.MaxCallDuration > maxCallDuration {
		disp.MaxCallDuration = maxCallDuration
	}
	if disp.RingingTimeout <= 0 {
		disp.RingingTimeout = defaultRingingTimeout
	}
	timeoutStatus := sip.StatusBusyHere
	if disp.RingingTimeoutStatus != livekit.SIPStatusCode_SIP_STATUS_UNKNOWN {
		timeoutStatus = sip.StatusCode(disp.RingingTimeoutStatus)
	}
	disp.Room.JitterBuf = c.jitterBuf
	disp.Room.LogSignalChanges, _ = strconv.ParseBool(disp.FeatureFlags[signalLoggingFeatureFlag])
	ctx, cancel := context.WithTimeout(ctx, disp.MaxCallDuration)
	defer cancel()
	status := CallRinging
	if pinPrompt {
		status = CallActive
	}

	if err := c.joinRoom(ctx, disp.Room, status); err != nil {
		return fmt.Errorf("failed joining room: %w", err)
	}

	// Ensure RoomId is set, even if the caller hangs up before the call is answered
	var participantID string
	c.state.Update(func(info *livekit.SIPCallInfo) {
		if r := c.lkRoom.Room(); r != nil {
			info.RoomId = r.SID()
			info.RoomName = r.Name()
			participantID = r.LocalParticipant.SID()
		} else {
			c.log().Warnw("could not set RoomId: room is nil", nil)
		}
	})
	c.state.EmitSignalingEvent(SignalingEvent{Type: EventRoomJoined, Time: c.sigTs.JoinRoomTime, ParticipantID: participantID})

	// Publish our own track.
	if err := c.publishTrack(disp.EnabledFeatures, disp.FeatureFlags); err != nil {
		// The room can close while the call joins, for example when the customer
		// deletes it. Then the publish fails, and the close reason decides the
		// result, the same as later in the call.
		select {
		case <-c.lkRoom.Closed():
			roomReason := c.lkRoom.ClosedReason()
			c.log().Infow("Cannot publish track, room closed", "error", err, "roomReason", roomReason)
			c.state.DeferUpdate(func(info *livekit.SIPCallInfo) {
				info.DisconnectReason = disconnectReasonFromRoomClose(roomReason)
			})
			term := terminationFromRoomDisconnect(roomReason)
			c.closeWithTerm(ctx, term)
			if term.Result != stats.ResultSuccess {
				// Only a removal of the room is a normal end. Any other reason is a
				// failed setup, so the call must be recorded as an error.
				return fmt.Errorf("publishing track to room failed, room closed (%s): %w", term.Reason, err)
			}
			return nil
		case <-time.After(roomClosedGrace):
		}
		c.log().Errorw("Cannot publish track", err)
		c.closeWithTerm(ctx, stats.ServerError("publish-failed"))
		return fmt.Errorf("publishing track to room failed: %w", err)
	}
	tsub := c.mon.StageDurTimer("track-subscribe")
	c.lkRoom.Subscribe()
	tsub()

	var holdDeadline time.Time // zero if there is no hold audio to play
	if !pinPrompt {
		c.log().Infow("Waiting for track subscription(s)")
		// For dispatches without pin, we first wait for LK participant to become available,
		// and also for at least one track subscription. In the meantime we keep ringing.
		// With hold audio, we ring only for a part of that time, and wait for the rest on an answered call.
		ringingTimeout := disp.RingingTimeout
		var holdAfter <-chan time.Time
		if after := c.cm.conf.HoldAudio.After; len(c.cm.res.hold) != 0 && after < ringingTimeout {
			holdAfter = time.After(after)
			holdDeadline = time.Now().Add(ringingTimeout)
		}
		if ok, err := c.waitSubscribe(ctx, ringingTimeout, timeoutStatus, holdAfter); !ok {
			return err // already sent a response. Could be success if caller hung up
		}
		if ok, ackTimeout, err = c.acceptCallAndWaitForMedia(ctx, disp, sdpBody, mconf.MediaTimeout, expectingLateAnswer); !ok {
			return err // already sent a response. Could be success if caller hung up
		}
	}

	c.state.Update(func(info *livekit.SIPCallInfo) {
		info.StartedAtNs = time.Now().UnixNano()
		info.CallStatus = livekit.SIPCallStatus_SCS_ACTIVE
		if r := c.lkRoom.Room(); r != nil {
			info.RoomId = r.SID()
			info.RoomName = r.Name()
			info.ParticipantAttributes = r.LocalParticipant.Attributes() // clones
		}
	})
	// The dialog is established: this side answered. The ACK may still be on
	// its way, and a lost ACK does not end a call that has media. A call with
	// no ACK and no media ends, and its handler sees the end.
	c.state.EmitDialog(c.cc.Dialog())

	c.ctl.setAnswered()
	c.started.Break()

	if !holdDeadline.IsZero() {
		go c.holdUntilSubscribed(ctx, holdDeadline)
	}

	if !expectingLateAnswer && !conf.Experimental.InboundWaitACK {
		ackReceived = c.cc.InviteACK()
	}

	return c.waitForCallEnd(ctx, ackReceived, ackTimeout, mconf.MediaTimeout)
}

func (c *inboundCall) acceptCall(ctx context.Context, disp CallDispatch, sdpData []byte, waitForAck bool) error {
	headers := disp.Headers
	c.attrsToHdr = disp.AttributesToHeaders
	if r := c.lkRoom.Room(); r != nil {
		headers = AttrsToHeaders(r.LocalParticipant.Attributes(), c.attrsToHdr, headers)
	}
	c.log().Infow("Accepting the call", "headers", headers)
	taccept := c.mon.StageDurTimer("sip-accept")
	err := c.cc.Accept(ctx, sdpData, headers, waitForAck)
	taccept()
	c.sigTs.AcceptTime = time.Now()
	// Accept returns only after the ACK (or after giving up on it), so use the
	// time the first 200 OK went out. Zero (dropped) if it was never sent.
	c.state.EmitSignalingEvent(inviteResponseEvent(EventAnsweredSent, c.cc.OKSentAt(), int(sip.StatusOK), c.cc.InviteCSeq()))
	if errors.Is(err, errNoACK) {
		c.log().Errorw("Call accepted, but no ACK received", err)
		c.closeWithNoACK(ctx)
		return err
	} else if err != nil {
		c.log().Errorw("Cannot accept the call", err)
		c.close(ctx, EndCall{
			Status: callAcceptFailed,
			Term:   stats.ServerError("accept-failed"),
		})
		return err
	}
	return nil
}

func (c *inboundCall) waitForMedia(ctx context.Context, mediaTimeout time.Duration) (bool, error) {
	c.media.SetTimeout(c.cm.conf.MediaTimeoutInitial, mediaTimeout) // Only enable media timeout once we send back SDP.
	// Attach room outputs
	if old := c.lkRoom.WriteOutboundAudioTo(c.media.GetOutboundAudioWriter()); old != nil {
		c.log().Warnw("room has unexpected outbound audio writer", nil)
		old.Close()
	}
	if old := c.lkRoom.WriteOutboundDTMFTo(c.media.GetOutboundDTMFWriter()); old != nil {
		c.log().Warnw("room has unexpected outbound audio DTMF writer", nil)
		old.Close()
	}
	if ok, err := c.waitMedia(ctx); !ok {
		return false, err
	}
	c.setStatus(CallActive)
	return true, nil
}

func (c *inboundCall) acceptCallAndWaitForMedia(ctx context.Context, disp CallDispatch, sdpResponseBody []byte, mediaTimeout time.Duration, expectingLateAnswer bool) (bool, <-chan time.Time, error) {
	defer c.mon.StageDurTimer("call-accept")()
	waitForAck := expectingLateAnswer || c.cm.conf.Experimental.InboundWaitACK
	if err := c.acceptCall(ctx, disp, sdpResponseBody, waitForAck); err != nil {
		return false, nil, err
	}
	var ackTimeout <-chan time.Time
	if !waitForAck {
		// Start this timer right after the Accept.
		ackTimeout = time.After(inviteOkAckLateTimeout)
	}

	if expectingLateAnswer {
		ack := c.cc.Ack()
		if ack == nil {
			c.log().Errorw("ack not found", nil)
			return false, nil, fmt.Errorf("ack not found")
		}
		if c.requireSecure.Load() {
			if !c.cm.handler.IsSecure(ack) {
				c.log().Warnw("Ending inbound call, secure calls must use TLS", nil, "transport", ack.Transport())
				c.closeWithTerm(ctx, stats.ClientError("insecure-transport"))
				return false, nil, psrpc.NewErrorf(psrpc.FailedPrecondition, "secure calls must use TLS")
			}
		}

		// The offer should now be here.
		sdp := ack.Body()
		if h := ack.ContentType(); h != nil {
			if h.Value() != contentTypeSDP {
				c.log().Infow("unsupported content type", "contentType", h.Value())
			}
		}
		c.mon.SDPSize(len(sdp), false, true)
		if err := c.negotiateMediaForLateAnswer(sdp); err != nil {
			return false, nil, err
		}
	}

	ok, err := c.waitForMedia(ctx, mediaTimeout)
	return ok, ackTimeout, err
}

func (c *inboundCall) waitForCallEnd(ctx context.Context, ackReceived <-chan struct{}, ackTimeout <-chan time.Time, mediaTimeout time.Duration) error {
	ctx, span := Tracer.Start(ctx, "sip.inbound.waitForCallEnd")
	defer span.End()
	// Wait for the caller to terminate the call. Send regular keep alives.
	ticker := time.NewTicker(stateUpdateTick)
	defer ticker.Stop()

	statsTicker := time.NewTicker(statsInterval)
	defer statsTicker.Stop()
	for {
		select {
		case <-statsTicker.C:
			c.stats.Update()
			c.printStats(c.log())
		case <-ticker.C:
			c.log().Debugw("sending keep-alive")
			c.state.ForceFlush()
		case <-ctx.Done():
			c.closeWithHangup(ctx)
			return nil
		case end := <-c.endCall:
			c.close(ctx, end)
			return end.Report
		case <-c.lkRoom.Closed():
			roomReason := c.lkRoom.ClosedReason()
			c.state.DeferUpdate(func(info *livekit.SIPCallInfo) {
				info.DisconnectReason = disconnectReasonFromRoomClose(roomReason)
			})
			c.closeWithTerm(ctx, terminationFromRoomDisconnect(roomReason))
			return nil
		case <-c.media.MediaTimeout():
			return c.mediaTimeout(ctx)
		case <-ackReceived:
			ackTimeout = nil // all good, disable timeout
			ackReceived = nil
		case <-ackTimeout:
			// Only warn, the other side still thinks the call is active, media may be flowing.
			c.log().Warnw("Call accepted, but no ACK received", errNoACK)

			// Today we seek to enforce all calls to be ACKed or dropped.
			// Sometimes, though, we do not see ACKs for invites (e.g due to possible
			// issues with load balancing).
			// To accommodate this issue, instead of ending the call right here, we instead
			// set an aggressive timeout as a softer fallback.
			// If the issue really is a dropped ACK, media is expected to flow shortly,
			// allowing us to accommodate this eventuality. If, however, there is no media
			// observed, the call still ends quickly.
			// Once ACKs are certain to be reliable, we will end the call here.
			c.media.SetTimeout(min(inviteOkAckLateTimeout, c.cm.conf.MediaTimeoutInitial), mediaTimeout)
		}
	}
}

type pinDTMFWriter struct {
	dtmfEvents chan<- dtmf.Event
	rate       int
}

func (w *pinDTMFWriter) String() string {
	return "pinDTMFWriter"
}

func (w *pinDTMFWriter) SampleRate() int {
	return w.rate
}

func (w *pinDTMFWriter) Close() error {
	return nil
}

func (w *pinDTMFWriter) WriteSample(sample string) error {
	if len(sample) != 1 {
		return fmt.Errorf("invalid DTMF sample length %d", len(sample))
	}
	code, tones := dtmf.Tone(byte(sample[0]))
	if len(tones) == 0 {
		return errors.New("invalid DTMF sample")
	}
	ev := dtmf.Event{
		Code:  byte(code),
		Digit: sample[0],
	}
	// We should have enough buffer here.
	select {
	case w.dtmfEvents <- ev:
	default:
	}
	return nil
}

func (c *inboundCall) createMediaPort(mconf *sipMediaConfig, conf *config.Config, featureFlags map[string]string) error {
	c.mmu.Lock()
	defer c.mmu.Unlock()
	if c.media != nil {
		return nil
	}

	logSignalChanges, _ := strconv.ParseBool(featureFlags[signalLoggingFeatureFlag])
	mp, err := NewMediaPort(c.log(), c.mon, &MediaOptions{
		IP:                   c.cm.sconf.MediaIP,
		Ports:                conf.RTPPort,
		MediaTimeoutInitial:  c.cm.conf.MediaTimeoutInitial,
		MediaTimeout:         mconf.MediaTimeout,
		SymmetricRTP:         conf.SymmetricRTP,
		IgnoreLocalAddrInSDP: c.cm.conf.IgnoreLocalAddrInSDP,
		EnableJitterBuffer:   c.jitterBuf,
		LogSignalChanges:     logSignalChanges,
		Stats:                &c.stats.Port,
		DrainingIdleTimeout:  conf.RTPDrainingIdleTimeout,
		DrainingDuration:     conf.RTPDrainingDuration,
		Codecs:               mconf.Codecs,
		Encryption:           mconf.Encryption,
		DTMFAudio:            conf.AudioDTMF,
		DropAudioDuringDTMF:  mconf.DropAudioDuringDTMF,
	}, RoomSampleRate)
	if err != nil {
		return err
	}
	c.media = mp
	c.mediaCodecs = mconf.Codecs

	// Do not attach room outputs yet, we dont necessarily want it plumbed yet

	return nil
}

func (c *inboundCall) connectPinDTMF(rate int) {
	if old := c.media.WriteInboundDTMFTo(&pinDTMFWriter{c.dtmf, rate}); old != nil {
		c.log().Warnw("media port has unexpected inbound DTMF writer", nil)
		old.Close()
	}
}

// REQUIRES: c.mmu is held.
func (c *inboundCall) updateCallStateAudioLocked() error {
	audio := c.media.NegotiatedAudio()
	if audio == nil {
		return fmt.Errorf("media does not have negotiated audio")
	}
	c.state.DeferUpdate(func(info *livekit.SIPCallInfo) {
		info.AudioCodec = audio.Info.SDPFullName()
	})
	return nil
}

func (c *inboundCall) negotiateMedia(sdpOffer []byte) ([]byte, error) {
	c.mmu.Lock()
	defer c.mmu.Unlock()
	if c.media == nil {
		return nil, errors.New("media port not created")
	}
	if c.media.NegotiatedAudio() != nil {
		return c.media.GetLocalSDP()
	}
	defer c.mon.StageDurTimer("start-media")()

	c.log().Debugw("SDP offer", "sdp", redactSDP(sdpOffer))

	answerData, err := c.media.GenerateAnswer(sdpOffer)
	if err != nil {
		return nil, err
	}
	c.log().Debugw("SDP answer", "sdp", redactSDP(answerData))

	if err = c.updateCallStateAudioLocked(); err != nil {
		return nil, err
	}
	return answerData, nil
}

func (c *inboundCall) negotiateMediaForLateAnswer(answerData []byte) error {
	c.mmu.Lock()
	defer c.mmu.Unlock()
	defer c.lateAnswerPending.Store(false)

	if c.media == nil {
		return errors.New("media port not created")
	}
	if c.media.NegotiatedAudio() != nil {
		return nil
	}
	defer c.mon.StageDurTimer("process-late-answer")()

	c.log().Debugw("Late SDP answer", "sdp", redactSDP(answerData))
	if err := c.media.ProcessAnswer(answerData); err != nil {
		return err
	}
	localSDP, err := c.media.GetLocalSDP()
	if err != nil {
		return err
	}
	c.cc.SetOwnSDP(localSDP)

	return c.updateCallStateAudioLocked()
}

func (c *inboundCall) waitMedia(ctx context.Context) (bool, error) {
	defer c.mon.StageDurTimer("wait-media")()
	ctx, span := Tracer.Start(ctx, "sip.inbound.waitMedia")
	defer span.End()
	// Wait for either a first RTP packet or a predefined delay.
	//
	// If the delay kicks in earlier than the caller is ready, they might miss some audio packets.
	//
	// On the other hand, if we always wait for RTP, it might be harder to diagnose firewall/routing issues.
	// In that case both sides will hear nothing, instead of only one side having issues.
	//
	// Thus, we wait at most a fixed amount of time before bridging audio.

	delay := time.NewTimer(audioBridgeMaxDelay)
	defer delay.Stop()
	select {
	case <-c.cc.Cancelled():
		c.closeWithCancelled(ctx)
		return false, nil // caller hung up
	case <-ctx.Done():
		c.closeWithHangup(ctx)
		return false, nil // caller hung up
	case <-c.lkRoom.Closed():
		c.closeWithHangup(ctx)
		return false, psrpc.NewErrorf(psrpc.Canceled, "room closed")
	case <-c.media.MediaTimeout():
		return false, c.mediaTimeout(ctx)
	case end := <-c.endCall:
		c.close(ctx, end)
		return false, nil
	case <-c.media.Received():
	case <-delay.C:
	}
	return true, nil
}

// waitSubscribe waits for the first track subscription while the call rings.
// It also returns true once holdAfter fires, if it is set: the call must then be
// answered, and the wait goes on in holdUntilSubscribed.
func (c *inboundCall) waitSubscribe(ctx context.Context, timeout time.Duration, timeoutStatus sip.StatusCode, holdAfter <-chan time.Time) (bool, error) {
	ctx, span := Tracer.Start(ctx, "sip.inbound.waitSubscribe")
	defer span.End()
	defer c.mon.StageDurTimer("wait-subscribe")()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-c.cc.Cancelled():
		c.closeWithCancelled(ctx)
		return false, nil
	case <-ctx.Done():
		c.closeWithHangup(ctx)
		return false, nil
	case <-c.lkRoom.Closed():
		c.closeWithHangup(ctx)
		return false, psrpc.NewErrorf(psrpc.Canceled, "room closed")
	case <-c.media.MediaTimeout():
		return false, c.mediaTimeout(ctx)
	case end := <-c.endCall:
		c.close(ctx, end)
		return false, psrpc.NewErrorf(psrpc.Canceled, "rpc terminated the call")
	case <-timer.C:
		c.close(ctx, EndCall{
			Status: callDropped,
			Term:   stats.ServerError("cannot-subscribe"),
			Code:   timeoutStatus,
		})
		return false, psrpc.NewErrorf(psrpc.DeadlineExceeded, "room subscription timed out")
	case <-c.lkRoom.Subscribed():
		return true, nil
	case <-holdAfter:
		c.log().Infow("no track subscription yet, answering with hold audio")
		return true, nil
	}
}

// holdUntilSubscribed plays hold audio to the caller in a loop until the first
// track subscription. The call ends if there is none before the deadline, unless
// the caller is being transferred.
// It must run next to waitForCallEnd, which handles everything else that can
// end the call and then cancels ctx.
func (c *inboundCall) holdUntilSubscribed(ctx context.Context, deadline time.Time) {
	select {
	case <-c.lkRoom.Subscribed():
		return
	default:
	}
	ctx, span := Tracer.Start(ctx, "sip.inbound.holdUntilSubscribed")
	defer span.End()

	playCtx, stop := context.WithCancel(ctx)
	played := make(chan struct{})
	go func() {
		defer close(played)
		c.loopAudio(playCtx, c.cm.res.hold)
	}()
	defer func() {
		stop()
		<-played
	}()

	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-c.lkRoom.Subscribed():
			c.log().Infow("got a track subscription, stopping hold audio")
			return
		case <-timer.C:
		}
		if c.transfers.Load() != 0 {
			// A transfer ends the call if it succeeds. Check again in case it fails.
			timer.Reset(holdTransferRecheck)
			continue
		}
		select {
		case c.endCall <- EndCall{
			Report: psrpc.NewErrorf(psrpc.DeadlineExceeded, "room subscription timed out"),
			Status: callDropped,
			Term:   stats.ServerError("cannot-subscribe"),
		}:
		default: // already ending
		}
		return
	}
}

func (c *inboundCall) pinPrompt(ctx context.Context, trunkID string) (disp CallDispatch, _ bool, _ error) {
	ctx, span := Tracer.Start(ctx, "sip.inbound.pinPrompt")
	defer span.End()
	dtmfRate := 0
	if ac := c.media.NegotiatedAudio(); ac != nil && ac.DTMF != nil {
		dtmfRate = ac.DTMF.Info.RTPClockRate
	}
	c.log().Infow("Requesting Pin for SIP call", "dtmfRate", dtmfRate)
	if dtmfRate == 0 {
		dtmfRate = rtp.DefClockRate
	}
	c.connectPinDTMF(dtmfRate)
	const pinLimit = 16
	c.playAudio(ctx, c.cm.res.enterPin)
	pin := ""
	noPin := false
	for {
		select {
		case <-c.cc.Cancelled():
			c.closeWithCancelled(ctx)
			return disp, false, nil
		case <-ctx.Done():
			c.closeWithHangup(ctx)
			return disp, false, nil
		case <-c.media.MediaTimeout():
			return disp, false, c.mediaTimeout(ctx)
		case b, ok := <-c.dtmf:
			if !ok {
				c.Close()
				return disp, false, psrpc.NewErrorf(psrpc.Canceled, "failed reading DTMF event")
			}
			if b.Digit == 0 {
				continue // unrecognized
			}
			if b.Digit == '#' {
				// End of the pin
				noPin = pin == ""

				c.log().Infow("Checking Pin for SIP call", "noPin", noPin)
				// from here on the caller waits on us, not on their own input
				dispStart := time.Now()
				disp = c.cm.handler.DispatchCall(ctx, &CallInfo{
					TrunkID:         trunkID,
					Call:            c.call,
					Pin:             pin,
					NoPin:           noPin,
					ExtraAttributes: c.dispatchAttributes(dispStart),
				})
				dispEv := lookupEvent(EventCallDispatched, time.Now(), time.Since(dispStart), dispatchResultName(disp.Result))
				dispEv.DispatchRuleID = disp.DispatchRuleID
				dispEv.WithPIN = true
				c.state.EmitSignalingEvent(dispEv)
				if disp.ProjectID != "" {
					c.appendLogValues("projectID", disp.ProjectID)
					c.projectID = disp.ProjectID
					c.ctl.setProjectID(disp.ProjectID)
				}
				if disp.TrunkID != "" {
					c.appendLogValues("sipTrunk", disp.TrunkID)
				}
				if disp.DispatchRuleID != "" {
					c.appendLogValues("sipRule", disp.DispatchRuleID)
				}
				if disp.Result == DispatchServiceUnavailable {
					c.log().Warnw("Rejecting call, dispatch evaluation failed", nil, "noPin", noPin)
					c.closeWithTerm(ctx, stats.ServerError("dispatch-error"))
					return disp, false, psrpc.NewErrorf(psrpc.Unavailable, "dispatch rule evaluation unavailable")
				}
				if disp.Result != DispatchAccept || disp.Room.RoomName == "" {
					c.log().Infow("Rejecting call", "noPin", noPin)
					c.playAudio(ctx, c.cm.res.wrongPin)
					c.closeWithTerm(ctx, stats.ClientError("wrong-pin"))
					return disp, false, psrpc.NewErrorf(psrpc.PermissionDenied, "wrong pin")
				}
				// The call was answered under the first dispatch's flags. If only the
				// PIN dispatch requires a secure call, the PIN went over media that was
				// never checked: end the call rather than join the room.
				if !c.requireSecure.Load() && c.cm.handler.RequireSecure(disp.FeatureFlags) {
					c.log().Warnw("Ending inbound call, call after PIN must be secure", nil)
					c.closeWithTerm(ctx, stats.ServerError("secure-after-pin"))
					return disp, false, psrpc.NewErrorf(psrpc.FailedPrecondition, "call after PIN must be secure")
				}
				c.playAudio(ctx, c.cm.res.roomJoin)
				return disp, true, nil
			}
			// Gather pin numbers
			pin += string(b.Digit)
			if len(pin) > pinLimit {
				c.playAudio(ctx, c.cm.res.wrongPin)
				c.close(ctx, EndCall{
					Status: callDropped,
					Term:   stats.ClientError("wrong-pin"),
				})
				return disp, false, psrpc.NewErrorf(psrpc.PermissionDenied, "wrong pin")
			}
		}
	}
}

func (c *inboundCall) printStats(log logger.Logger) {
	c.stats.Log(log, c.cc.InviteAt())
}

func (c *inboundCall) closeWithTerm(ctx context.Context, t stats.Termination) {
	c.close(ctx, EndCall{
		Status: callDropped,
		Term:   t,
	})
}

func (c *inboundCall) EndCall(ctx context.Context, headers map[string]string) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case c.endCall <- EndCall{
		Status:  CallHangup,
		Term:    stats.Success("rpc"),
		Reason:  livekit.DisconnectReason_CLIENT_INITIATED,
		Headers: headers,
	}:
	}
	return nil
}

// close should only be called from handleInvite.
func (c *inboundCall) close(ctx context.Context, end EndCall) {
	termCtx, cancel := context.WithCancel(context.WithoutCancel(ctx)) // Do not use ctx cancellation
	defer cancel()
	go func() {
		select {
		case <-termCtx.Done():
			return
		case <-time.After(5 * time.Minute):
			c.mon.CallTerminationFailure()
			c.log().Errorw("call failed to terminate after 5 minutes", nil) // To be able to get call IDs
		}
	}()

	ctx = context.WithoutCancel(ctx)
	if !c.done.CompareAndSwap(false, true) {
		return
	}
	// First, so no UpdateCall changes a call that is ending.
	c.ctl.close()
	defer c.mon.StageDurTimer("close")()
	c.stats.Closed.Store(true)
	result := Result{
		Code:   sip.StatusBusyHere,
		Status: "Rejected",
	}
	switch end.Status {
	case callMediaFailed:
		result = Result{
			Code:   sip.StatusNotAcceptableHere,
			Status: "Media Failed",
		}
	case CallCancelled:
		result = Result{
			Code:   sip.StatusRequestTerminated,
			Status: "Request Terminated",
		}
	}
	if end.Code >= 300 { // Only pick up final errors
		result.Code = end.Code
		result.Status = sipStatusOr(end.Code, result.Status)
	}
	log := c.log().WithValues("status", result.Code, "result", string(end.Term.Result), "reason", end.Term.Reason)
	defer func() {
		c.stats.Update()
		c.printStats(log)
		c.sigTs.Log(log)
	}()
	c.setStatus(end.Status)
	c.mon.CallTerminate(end.Term)
	// AcceptTime is set when acceptCall finishes trying to answer, so a zero
	// value separates calls we never answered from the rest.
	if !c.sigTs.InviteTime.IsZero() {
		var outcome stats.SetupOutcome
		var setupDur time.Duration
		if c.sigTs.AcceptTime.IsZero() {
			outcome = stats.SetupAbandoned
			setupDur = time.Since(c.sigTs.InviteTime)
		} else {
			outcome = stats.SetupAnswered
			setupDur = c.sigTs.AcceptTime.Sub(c.sigTs.InviteTime)
		}
		c.mon.SetupDur(outcome, setupDur)
		log = log.WithValues("setupOutcome", string(outcome), "setupDurMs", setupDur.Milliseconds())
	}
	isWarn := end.Term.Result == stats.ResultServerError || end.Status == callHangupMedia
	if isWarn {
		log.Warnw("Closing inbound call with error", nil)
	} else {
		log.Infow("Closing inbound call")
	}
	if end.Status != callFlood {
		defer log.Infow("Inbound call closed")
	}

	// Send BYE _before_ closing media/room connection.
	// This ensures participant attributes are still available for
	// attributes_to_headers mapping in the setHeaders callback.
	// See: https://github.com/livekit/sip/issues/404
	// Take the end time before CloseWithStatus. For an answered call it sends
	// BYE and blocks until the remote side responds to it, or until the BYE
	// transaction times out if the remote side is unreachable.
	endedAt := time.Now()
	if end.Reason != livekit.DisconnectReason_UNKNOWN_REASON {
		c.state.DeferUpdate(func(info *livekit.SIPCallInfo) {
			info.DisconnectReason = end.Reason
		})
	}
	if c.cc.established() && !c.state.AllowBye(ctx) {
		// The dialog continues on another user agent: end this side only.
		log.Infow("ending the call without BYE")
		c.cc.Drop()
	} else {
		c.cc.CloseWithStatus(ctx, result, end.Headers)
	}
	// Emitted after CloseWithStatus so the status includes the final response it may send.
	c.state.EmitSignalingEvent(callEndedEvent(endedAt, end.Term, c.cc.lastStatusCode()))
	c.closeMedia()
	if callDurFn := c.callDur; callDurFn != nil {
		callDurFn()
	}
	c.cm.cmu.Lock()
	delete(c.cm.byLocalTag, c.cc.ID())
	c.cm.cmu.Unlock()

	c.cm.DeregisterTransferSIPParticipant(c.cc.ID())

	// Call the handler asynchronously to avoid blocking
	if h := c.cm.handler; h != nil {
		if lastStatus := c.cc.lastCallStatus.Load(); lastStatus != nil {
			c.state.DeferUpdate(func(info *livekit.SIPCallInfo) {
				info.CallStatusCode = &livekit.SIPStatus{
					Code:   lastStatus.Code,
					Status: lastStatus.Status,
				}
			})
		}

		state := c.state
		go func(tid traceid.ID, requireSecure bool) {
			ctx := context.WithoutCancel(ctx)
			ctx, span := Tracer.Start(ctx, "sip.inbound.OnSessionEnd")
			defer span.End()
			h.OnSessionEnd(ctx, &CallIdentifier{
				TraceID:       tid,
				ProjectID:     c.projectID,
				CallID:        c.call.LkCallId,
				SipCallID:     c.call.SipCallId,
				RequireSecure: requireSecure,
			}, state, end.Term.Reason)
		}(c.tid, c.requireSecure.Load())
	}

	c.cancel()
}

func (c *inboundCall) closeWithTimeout(ctx context.Context, isError bool) {
	status := callDropped
	if !isError {
		status = callHangupMedia
		// Surface the media-timeout banner on the dashboard while keeping the
		// call status as a clean disconnect — post-ACK media timeout usually
		// means BYE was lost, not that the call itself failed. Mirror the
		// outbound info.Error format byte-for-byte so the same dashboard
		// trigger fires for both inbound and outbound.
		c.state.DeferUpdate(func(info *livekit.SIPCallInfo) {
			if info.Error == "" {
				info.Error = psrpc.NewErrorf(psrpc.DeadlineExceeded, "media-timeout").Error()
			}
		})
	}
	c.close(ctx, EndCall{
		Status: status,
		Term:   stats.Indeterminate("media-timeout"),
	})
}

func (c *inboundCall) closeWithNoACK(ctx context.Context) {
	c.close(ctx, EndCall{
		Status: callNoACK,
		Term:   stats.Indeterminate("no-ack"),
	})
}

func (c *inboundCall) closeWithCancelled(ctx context.Context) {
	var reason ReasonHeader
	if p := c.closeReason.Load(); p != nil {
		reason = *p
	}
	c.closeWith(ctx, CallCancelled, stats.Success("cancelled"), reason)
}

func (c *inboundCall) closeWithHangup(ctx context.Context) {
	var reason ReasonHeader
	if p := c.closeReason.Load(); p != nil {
		reason = *p
	}
	c.closeWith(ctx, CallHangup, stats.Success("hangup"), reason)
}

func (c *inboundCall) closeWith(ctx context.Context, status CallStatus, t stats.Termination, reason ReasonHeader) {
	ctx = context.WithoutCancel(ctx)
	c.state.DeferUpdate(func(info *livekit.SIPCallInfo) {
		info.DisconnectReason = livekit.DisconnectReason_CLIENT_INITIATED
		if info.Error == "" {
			if !reason.IsNormal() {
				info.Error = reason.String()
			}
		}
	})
	if reason.Type != "" {
		if !reason.IsNormal() {
			t.Reason = fmt.Sprintf("bye-%s-%d", strings.ToLower(reason.Type), reason.Cause)
		}
	}
	c.close(ctx, EndCall{
		Status: status,
		Term:   t,
	})
}

func (c *inboundCall) Bye(reason ReasonHeader) {
	c.closeReason.Store(&reason)
	_ = c.Close()
}

func (c *inboundCall) Close() error {
	c.cancel()
	return nil
}

// Shutdown force-closes the call as part of service shutdown, emitting a
// server_error termination so the call is counted in the SLI denominator.
// close() is idempotent via c.done, so concurrent paths cannot double-emit.
func (c *inboundCall) Shutdown(ctx context.Context) {
	c.closeWithTerm(ctx, stats.ServerError("shutdown"))
}

func (c *inboundCall) updateRemoteFromSDP(body []byte) error {
	var mp MediaPort

	c.mmu.Lock()
	mp = c.media
	c.mmu.Unlock()

	if mp == nil {
		return nil
	}
	_, err := mp.GenerateAnswer(body)
	return err
}

func (c *inboundCall) closeMedia() {
	c.lkRoom.Close()
	c.mmu.Lock()
	defer c.mmu.Unlock()
	if c.media != nil {
		c.media.Close()
	}
}

func (c *inboundCall) setStatus(v CallStatus) {
	attr := v.Attribute()
	if attr == "" {
		return
	}
	if c.lkRoom == nil {
		return
	}
	r := c.lkRoom.Room()
	if r == nil || r.LocalParticipant == nil {
		return
	}

	r.LocalParticipant.SetAttributes(map[string]string{
		livekit.AttrSIPCallStatus: attr,
	})
}

func (c *inboundCall) createLiveKitParticipant(ctx context.Context, rconf RoomConfig, status CallStatus) error {
	ctx, span := Tracer.Start(ctx, "sip.inbound.createLiveKitParticipant")
	defer span.End()
	partConf := &rconf.Participant
	if partConf.Attributes == nil {
		partConf.Attributes = make(map[string]string)
	}
	rconf.OnRoomAudio = c.state.roomAudioSent
	rconf.OnThreadID = c.state.SetRoomThreadID
	for k, v := range c.extraAttrs {
		partConf.Attributes[k] = v
	}
	partConf.Attributes[livekit.AttrSIPCallStatus] = status.Attribute()
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}

	treg := c.mon.StageDurTimer("lk-reg-transfer")
	err := c.cm.RegisterTransferSIPParticipant(LocalTag(c.cc.ID()), c)
	treg()
	if err != nil {
		return err
	}

	tconn := c.mon.StageDurTimer("lk-connect")
	err = c.lkRoom.Connect(ctx, c.cm.conf, c.cm.withPreferredRegion(rconf))
	tconn()
	if err != nil {
		return err
	}
	if err := registerSignalingRPC(c.lkRoom, c.cc); err != nil {
		return err
	}
	if err := registerCallRPC(c.lkRoom, c); err != nil {
		return err
	}
	return nil
}

func (c *inboundCall) publishTrack(features []livekit.SIPFeature, featureFlags map[string]string) error {
	defer c.mon.StageDurTimer("track-publish")()
	inboundAudio, err := c.lkRoom.GetInboundAudioWriter()
	if err != nil {
		// Do not close the room here: that drops its close reason. The caller ends the call.
		return err
	}

	// Wrap the room writer before the processor wraps it, so the detector
	// sees the processed audio: what the room gets.
	inboundAudio = newAudioDetector(inboundAudio, "RemoteAudioDetector", new(atomic.Bool), nil, c.state.remoteAudioReceived)
	if audioInProcessor := c.cm.handler.GetMediaProcessor(features, featureFlags, string(c.cc.ID()), MediaProcessorOpts{InputSampleRate: RoomSampleRate}); audioInProcessor != nil {
		inboundAudio = audioInProcessor(inboundAudio)
	}
	// Outermost, so the gain applies before any processing.
	inboundAudio = c.ctl.wrapInboundAudio(inboundAudio)
	if old := c.media.WriteInboundAudioTo(inboundAudio); old != nil {
		c.log().Warnw("media port has unexpected inbound audio writer", nil)
		old.Close()
	}
	rate := rtp.DefClockRate
	if mc := c.media.NegotiatedAudio(); mc != nil {
		if d := mc.DTMF; d != nil {
			rate = d.Info.RTPClockRate
		}
	}
	if old := c.media.WriteInboundDTMFTo(c.lkRoom.GetInboundDTMFWriter(rate, c.ctl.inboundDTMFOptions)); old != nil {
		old.Close() // Can be pinDTMFWriter
	}
	return nil
}

func (c *inboundCall) joinRoom(ctx context.Context, rconf RoomConfig, status CallStatus) error {
	defer c.mon.StageDurTimer("join-room")()
	if c.joinDur != nil {
		c.joinDur()
	}
	c.callDur = c.mon.CallDur()
	c.appendLogValues(
		"room", rconf.RoomName,
		"participant", rconf.Participant.Identity,
		"participantName", rconf.Participant.Name,
	)
	c.log().Infow("Joining room")
	if err := c.createLiveKitParticipant(ctx, rconf, status); err != nil {
		c.log().Errorw("Cannot create LiveKit participant", err)
		c.closeWithTerm(ctx, stats.ServerError("participant-failed"))
		return fmt.Errorf("cannot create LiveKit participant: %w", err)
	}
	c.sigTs.JoinRoomTime = time.Now()
	return nil
}

func (c *inboundCall) playAudio(ctx context.Context, frames []msdk.PCM16Sample) {
	c.withAudioTrack(frames, func(t *mixer.Input, frames []msdk.PCM16Sample) {
		_ = msdk.PlayAudio[msdk.PCM16Sample](ctx, t, rtp.DefFrameDur, frames)
	})
}

// loopAudio repeats the frames until ctx is done.
func (c *inboundCall) loopAudio(ctx context.Context, frames []msdk.PCM16Sample) {
	c.withAudioTrack(frames, func(t *mixer.Input, frames []msdk.PCM16Sample) {
		for {
			if err := msdk.PlayAudio[msdk.PCM16Sample](ctx, t, rtp.DefFrameDur, frames); err != nil {
				return
			}
		}
	})
}

// withAudioTrack calls play with a new track to the caller, and with the frames in its sample rate.
func (c *inboundCall) withAudioTrack(frames []msdk.PCM16Sample, play func(t *mixer.Input, frames []msdk.PCM16Sample)) {
	t := c.lkRoom.NewTrack()
	if t == nil {
		return // closed
	}
	defer t.Close()

	sampleRate := res.SampleRate
	if t.SampleRate() != sampleRate {
		frames = slices.Clone(frames)
		for i := range frames {
			frames[i] = msdk.Resample(nil, t.SampleRate(), frames[i], sampleRate)
		}
	}
	play(t, frames)
}

func dtmfEventFromSipDTMF(msg *livekit.SipDTMF) dtmf.Event {
	code := byte(msg.Code)
	digit := byte(0)
	if len(msg.Digit) == 1 {
		digit = msg.Digit[0]
	} else {
		digit = dtmf.CodeToChar(code)
	}
	return dtmf.Event{
		Code:  code,
		Digit: digit,
	}
}

func (c *inboundCall) transferCall(ctx context.Context, transferTo string, headers map[string]string, dialtone livekit.SIPDialtone) (transferID string, retErr error) {
	var err error

	transferID = c.state.StartTransfer(transferTo)
	c.transfers.Add(1)
	defer func() {
		if retErr != nil {
			c.transfers.Add(-1)
		}
		c.state.EndTransfer(transferID, retErr)
	}()

	if ringback := dialtoneTones(dialtone); ringback != nil && c.started.IsBroken() && !c.done.Load() {
		const ringVolume = math.MaxInt16 / 2

		c.mmu.Lock()
		mp := c.media
		c.mmu.Unlock()
		if mp == nil {
			return transferID, fmt.Errorf("media port not found")
		}
		// Mute the room audio to the SIP participant.
		_ = c.lkRoom.WriteOutboundAudioTo(nil) // Not closing mp anchor
		defer func() {
			if retErr != nil && !c.done.Load() {
				c.lkRoom.WriteOutboundAudioTo(mp.GetOutboundAudioWriter())
			}
		}()

		rctx, rcancel := context.WithCancel(ctx)
		defer rcancel()
		go func() {
			err := tones.Play(rctx, mp.GetOutboundAudioWriter(), ringVolume, ringback)
			if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
				c.log().Infow("cannot play dial tone", "error", err)
			}
		}()
	}

	err = c.cc.TransferCall(ctx, transferTo, headers, c.ctx.Done())
	if err != nil {
		c.log().Infow("inbound call failed to transfer", "error", err, "transferTo", transferTo)
		return transferID, err
	}

	c.log().Infow("inbound call transferred", "transferTo", transferTo)

	// Give time for the peer to hang up first, but hang up ourselves if this doesn't happen within 1 second
	time.AfterFunc(referByeTimeout, func() { c.Close() })

	return transferID, nil
}

// TODO(alexfish): Move this into manager.go
func (cm *callManager) newInbound(invite *sip.Request, inviteTx sip.ServerTransaction, src netip.AddrPort, sipInviteAt time.Time) (*sipInbound, error) {
	sipCallIDHdr := invite.CallID()
	if sipCallIDHdr == nil {
		return nil, errors.New("no Call-ID header in INVITE")
	}
	sipCallID := sipCallIDHdr.Value()
	if sipCallID == "" {
		return nil, errors.New("no Call-ID header in INVITE")
	}
	fromHdr := invite.From()
	if fromHdr == nil {
		return nil, errors.New("no From header in INVITE")
	}
	fromParams := fromHdr.Params
	if fromParams == nil {
		return nil, errors.New("no tag in From in INVITE")
	}
	fromTag, ok := fromParams.Get("tag")
	if !ok || fromTag == "" {
		return nil, errors.New("no tag in From in INVITE")
	}
	toHdr := invite.To()
	if toHdr == nil {
		return nil, errors.New("no To header in INVITE")
	}

	if toHdr.Params == nil {
		toHdr.Params = sip.NewParams()
	}
	toTag, ok := toHdr.Params.Get("tag")
	if !ok || toTag == "" {
		// Check if the call-ID + from tag is in the provisional invites cache
		cm.cmu.Lock()
		cachedTag, ok := cm.provisionalInvites.Get([2]string{sipCallID, fromTag})
		cm.cmu.Unlock()
		if ok && cachedTag != "" {
			// Use the cached tag to reuse the originally assigned SCL ID
			toTag = string(cachedTag)
		} else {
			// New dialog is being created. Generate a local tag
			toTag = lksip.NewCallID()
		}
		toHdr.Params.Add("tag", toTag)
	}

	legTr := legTransportFromReq(invite)
	tr := callTransportFromReq(invite)
	contact := cm.ContactURI(legTr)
	log := cm.log.WithValues(
		"callID", toTag,
		"sipCallID", sipCallID,
		"fromIP", src.Addr().String(),
		"toIP", invite.Destination(),
		"fromHost", fromHdr.Address.Host,
		"fromUser", fromHdr.Address.User,
		"toHost", toHdr.Address.Host,
		"toUser", toHdr.Address.User,
		"sipTag", fromTag,
		"direction", "inbound",
		"transport", tr,
	)
	c := &sipInbound{
		cm:          cm,
		id:          LocalTag(toTag),
		invite:      invite,
		inviteTx:    inviteTx,
		to:          toHdr,
		from:        fromHdr,
		tag:         RemoteTag(fromTag),
		sipCallID:   sipCallID,
		legTr:       legTr,
		tr:          tr,
		src:         src,
		sipInviteAt: sipInviteAt,
		contact: &sip.ContactHeader{
			Address: *contact.GetContactURI(),
		},
		cancelled: make(chan struct{}),
		referDone: make(chan error), // Do not buffer the channel to avoid reading a result for an old request
	}
	if h := invite.CSeq(); h != nil {
		c.inviteCSeq = h.SeqNo
		c.nextRequestCSeq = h.SeqNo + 1
	}
	log = LoggerWithHeaders(log, c)
	c.log = log

	return c, nil
}

type sipInbound struct {
	log         logger.Logger
	cm          *callManager
	id          LocalTag // SCL
	tag         RemoteTag
	sipCallID   string
	invite      *sip.Request
	inviteCSeq  uint32
	inviteTx    sip.ServerTransaction
	contact     *sip.ContactHeader
	cancelled   chan struct{}
	from        *sip.FromHeader
	to          *sip.ToHeader
	legTr       Transport
	tr          Transport // Transport used between LK SIP and the provider
	referDone   chan error
	src         netip.AddrPort
	sipInviteAt time.Time // INVITE received; set at creation

	mu              sync.RWMutex
	lastSDP         []byte
	inviteOk        *sip.Response
	nextRequestCSeq uint32
	remoteCSeq      uint32 // highest CSeq of an accepted re-INVITE
	remoteSDP       []byte // SDP of the last accepted re-INVITE
	remoteTarget    string // Contact of the last accepted re-INVITE that had one
	referCseq       uint32
	ringing         chan struct{}
	acked           core.Fuse
	ack             atomic.Pointer[sip.Request] // non-nil once acked is broken
	sipTryingAt     time.Time                   // first 100 Trying for the INVITE; guarded by mu
	sipOkAt         time.Time                   // first 200 OK for the INVITE; guarded by mu
	okSending       atomic.Bool                 // the first 200 OK write started; an ACK before it is premature
	ackReported     atomic.Bool                 // EventAckReceived was emitted
	call            *inboundCall
	lastCallStatus  atomic.Pointer[livekit.SIPStatus]
	// state receives signaling events for the messages this INVITE's
	// transaction handles. Nil until the call state exists; stays nil for a
	// re-INVITE, which is answered for an existing call and reports nothing.
	state atomic.Pointer[CallState]
}

// emit reports a signaling event for this INVITE, if the call state exists.
func (c *sipInbound) emit(ev SignalingEvent) {
	c.state.Load().EmitSignalingEvent(ev)
}

// lastStatusCode returns the final status sent for the INVITE, or 0 if none was sent.
func (c *sipInbound) lastStatusCode() int {
	if st := c.lastCallStatus.Load(); st != nil {
		return int(st.Code)
	}
	return 0
}

func (c *sipInbound) Source() netip.AddrPort {
	return c.src
}

func (c *sipInbound) InviteAt() time.Time {
	return c.sipInviteAt
}

func (c *sipInbound) TryingAt() time.Time {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.sipTryingAt
}

// OKSentAt returns when the first 200 OK for the INVITE was sent, or zero.
func (c *sipInbound) OKSentAt() time.Time {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.sipOkAt
}

func (c *sipInbound) SetCall(call *inboundCall) {
	c.call = call
}

func (c *sipInbound) fillHeaders(headers map[string]string) map[string]string {
	if c == nil || c.call == nil || len(c.call.attrsToHdr) == 0 {
		return headers
	}
	r := c.call.lkRoom.Room()
	if r == nil {
		return headers
	}
	return AttrsToHeaders(r.LocalParticipant.Attributes(), c.call.attrsToHdr, headers)
}

func (c *sipInbound) Drop() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.drop()
}

func (c *sipInbound) drop() {
	c.stopRinging()
	if c.inviteTx != nil {
		c.inviteTx.Terminate()
	}
	c.inviteTx = nil
	c.invite = nil
	c.inviteOk = nil
	c.nextRequestCSeq = 0
}

// respond sends a response to the INVITE and reports whether it was sent.
func (c *sipInbound) respond(status sip.StatusCode, reason string) bool {
	return c.respondWithData(status, reason, "", nil)
}

func (c *sipInbound) respondWithData(status sip.StatusCode, reason string, contentType string, body []byte) bool {
	if c.inviteTx == nil {
		return false
	}

	if reason == "" { // Propagate default into setLastStatus too
		reason = sipStatus(status)
	}

	r := newResponse(c.invite, status, reason, body)
	if typ := sip.ContentTypeHeader(contentType); typ != "" {
		r.AppendHeader(&typ)
	}
	r.AppendHeader(sip.HeaderClone(allowHeader))
	r.AppendHeader(c.contact)
	c.addExtraHeaders(r)
	if err := c.inviteTx.Respond(r); err != nil {
		return false
	}
	c.setLastStatus(status, reason)
	c.emitRejected(status, reason)
	return true
}

// emitRejected reports a final non-2xx response sent to the INVITE.
func (c *sipInbound) emitRejected(status sip.StatusCode, reason string) {
	if status < 300 {
		return
	}
	ev := inviteResponseEvent(EventRejected, time.Now(), int(status), c.inviteCSeq)
	ev.Reason = reason
	c.emit(ev)
}

func (c *sipInbound) RespondAndDrop(status sip.StatusCode, reason string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stopRinging()
	c.respond(status, reason)
	c.drop()
	// Cache the response so a retry reusing the same Call-ID + From-tag
	// (e.g. provider failover after a 4xx) gets the cached reply replayed
	// instead of running through the handler again.
	if c.cm != nil && c.cm.rejectedInvites != nil && status >= 300 && c.sipCallID != "" {
		c.cm.rejectedInvites.Add(
			[2]string{c.sipCallID, string(c.tag)},
			rejectedInviteResponse{status: status, reason: reason},
		)
	}
}

func (c *sipInbound) Address() sip.Uri {
	if c.invite == nil {
		return sip.Uri{}
	}
	return c.invite.Recipient
}

func (c *sipInbound) From() sip.Uri {
	if c.from == nil {
		return sip.Uri{}
	}
	return c.from.Address
}

func (c *sipInbound) To() sip.Uri {
	if c.to == nil {
		return sip.Uri{}
	}
	return c.to.Address
}

func (c *sipInbound) ID() LocalTag {
	return c.id
}

func (c *sipInbound) Tag() RemoteTag {
	return c.tag
}

func (c *sipInbound) SIPCallID() string {
	return c.sipCallID
}

func (c *sipInbound) InviteCSeq() uint32 {
	return c.inviteCSeq
}

func (c *sipInbound) Transport() Transport {
	return c.tr
}

func (c *sipInbound) RemoteHeaders() Headers {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.invite == nil {
		return nil
	}
	return c.invite.Headers()
}

// Processing sends 100 Trying and reports whether it was sent.
func (c *sipInbound) Processing() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.sipTryingAt.IsZero() {
		return false
	}
	if !c.respond(sip.StatusTrying, "Processing") {
		return false
	}
	c.sipTryingAt = time.Now()
	return true
}

func (c *sipInbound) attachTag() {
	// Set the SIP tag for following requests from us to remote (e.g. BYE).
	c.to.Params.Add("tag", string(c.id))
}

// StartRinging sends 180 Ringing, repeats it until the call is answered or
// cancelled, and reports whether the first 180 was sent.
func (c *sipInbound) StartRinging() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.attachTag()
	sent := c.respond(sip.StatusRinging, "Ringing")
	stop := make(chan struct{})
	c.ringing = stop
	tx := c.inviteTx
	cancels := tx.Cancels()
	go func() {
		ticker := time.NewTicker(c.cm.conf.SIPRingingInterval)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-cancels:
				now := time.Now()
				c.emit(SignalingEvent{Type: EventCancelReceived, Time: now, SIPMethod: string(sip.CANCEL), CSeq: c.inviteCSeq})
				close(c.cancelled) // Other goroutines will respond to the primary INVITE
				return
			case <-ticker.C:
			}
			c.mu.Lock()
			c.respond(sip.StatusRinging, "Ringing")
			c.mu.Unlock()
		}
	}()
	return sent
}

func (c *sipInbound) stopRinging() {
	if c.ringing != nil {
		close(c.ringing)
		c.ringing = nil
	}
}

func (c *sipInbound) GotACK() bool {
	return c.acked.IsBroken()
}

func (c *sipInbound) InviteACK() <-chan struct{} {
	return c.acked.Watch()
}

func (c *sipInbound) Cancelled() <-chan struct{} {
	return c.cancelled
}

func (c *sipInbound) addExtraHeaders(r *sip.Response) {
	if c.cm.conf.AddRecordRoute {
		// Other in-dialog requests should be sent to this instance as well.
		recordRoute := c.contact.Address.Clone()
		if recordRoute.UriParams == nil {
			recordRoute.UriParams = sip.HeaderParams{}
		}
		recordRoute.UriParams.Add("lr", "")
		r.PrependHeader(&sip.RecordRouteHeader{
			Address: *recordRoute,
		})
	}
}

func (c *sipInbound) accepted(inviteOK *sip.Response) {
	c.inviteOk = inviteOK
	c.inviteTx = nil
}

func (c *sipInbound) AcceptAsKeepAlive(sdp []byte) {
	c.respondWithData(sip.StatusOK, "OK", "application/sdp", sdp)
}

func (c *sipInbound) RejectAsKeepAlive(status sip.StatusCode, reason string) {
	c.respond(status, reason)
}

// RejectReinvite replies to a re-INVITE whose SDP could not be applied.
// An SDPError means the peer offered something we do not support (for example
// a T.38 m=image offer, or no common codec or SRTP profile). That is expected
// peer behavior, so reply 488 and log at Warn. Other errors are ours: reply 500
// and log at Error.
func (c *sipInbound) RejectReinvite(log logger.Logger, msg string, err error) {
	if e := (SDPError{}); !errors.As(err, &e) {
		log.Errorw(msg, redactErr(err))
		c.RejectAsKeepAlive(sip.StatusInternalServerError, "Internal Server Error")
		return
	}
	log.Warnw(msg, redactErr(err))
	reason := "Invalid SDP"
	switch {
	case errors.Is(err, sdp.ErrNoCommonMedia):
		reason = "No Acceptable Codec"
	case errors.Is(err, sdp.ErrNoCommonCrypto):
		reason = "No Acceptable Encryption Profile"
	}
	c.RejectAsKeepAlive(sip.StatusNotAcceptableHere, reason)
}

// TODO(alexfish): Remove this function in favor once re-invites are
// consistently responded to with the MediaPort's local SDP.
func (c *sipInbound) OwnSDP() []byte {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.lastSDP
}

func (c *sipInbound) SetOwnSDP(sdpData []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lastSDP = sdpData
}

func (c *sipInbound) Accept(ctx context.Context, sdpData []byte, headers map[string]string, waitForAck bool) error {
	ctx, span := Tracer.Start(ctx, "sip.inbound.Accept")
	defer span.End()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.inviteTx == nil {
		return errors.New("call already rejected")
	}
	c.lastSDP = sdpData
	r := newResponse(c.invite, sip.StatusOK, "", sdpData)

	// This will effectively redirect future SIP requests to this server instance (if host address is not LB).
	r.AppendHeader(c.contact)

	c.addExtraHeaders(r)

	r.AppendHeader(&contentTypeHeaderSDP)
	for k, v := range headers {
		r.AppendHeader(sip.NewHeader(k, v))
	}
	c.stopRinging()
	retryAfter := inviteOkRetryInterval
	maxRetries := inviteOKRetryAttempts
	if !waitForAck {
		// Still retry, but limit it to ~750ms.
		maxRetries = inviteOKRetryAttemptsNoACK
	}
	if c.legTr != TransportUDP {
		maxRetries = 1
		// That actually becomes an ACK timeout here.
		retryAfter = inviteOkRetryIntervalMax
	}
	var acceptErr error
retries:
	for try := 1; ; try++ {
		if try == 1 {
			// Set before the write: its ACK can arrive before Respond returns.
			c.okSending.Store(true)
		}
		if err := c.inviteTx.Respond(r); err != nil {
			if try == 1 {
				c.okSending.Store(false) // no 200 OK was sent
			}
			return err
		}
		if try == 1 {
			c.sipOkAt = time.Now()
		}
		c.setLastStatus(r.StatusCode, r.Reason)
		if !waitForAck && c.legTr != TransportUDP {
			// Reliable transport and we are not waiting for ACK - return immediately.
			break retries
		}
		t := time.NewTimer(retryAfter)
		select {
		case <-c.inviteTx.Acks():
			t.Stop()
			break retries
		case <-c.acked.Watch():
			t.Stop()
			break retries
		case <-t.C:
		}
		if try > maxRetries {
			// Only set error if an option is enabled.
			// Otherwise, ignore missing ACK for now.
			if waitForAck {
				acceptErr = errNoACK
			}
			break retries
		}
		retryAfter *= 2
		retryAfter = min(retryAfter, inviteOkRetryIntervalMax)
	}
	// Other side likely thinks it's accepted, so update our state accordingly, even if no ACK follows.
	c.accepted(r)
	return acceptErr
}

func (c *sipInbound) AcceptAck(req *sip.Request, tx sip.ServerTransaction) {
	cseq := req.CSeq()
	if cseq == nil || cseq.SeqNo != c.inviteCSeq {
		c.log.Debugw("ignoring ACK for another INVITE", "inviteCSeq", c.inviteCSeq, "ackCSeq", cseq)
		return
	}
	receivedAt := time.Now()
	// Only store the first ACK seen.
	c.ack.CompareAndSwap(nil, req)
	c.acked.Break()
	// Report the first ACK after the 200 OK write started. An ACK for an error
	// response (e.g. the 487 after a CANCEL), or one sent before any final
	// response, still breaks acked but is not reported.
	if c.okSending.Load() && c.ackReported.CompareAndSwap(false, true) {
		c.emit(SignalingEvent{Type: EventAckReceived, Time: receivedAt, SIPMethod: string(sip.ACK), CSeq: cseq.SeqNo})
	}
}

// Ack returns the first ACK seen for this call.
func (c *sipInbound) Ack() *sip.Request {
	return c.ack.Load()
}

func (c *sipInbound) AcceptBye(req *sip.Request, tx sip.ServerTransaction) {
	_ = tx.Respond(newResponse(req, 200, "", nil))
	c.mu.Lock()
	defer c.mu.Unlock()
	c.drop() // mark as closed
}

func (c *sipInbound) inviteConnOpen() bool {
	if c.legTr == TransportUDP {
		return false
	}
	conn, err := c.cm.tr.transportLayer().GetConnection(string(c.legTr), c.inviteOk.Destination())
	if err != nil {
		return false
	}
	_, _ = conn.TryClose()
	return true
}

func (c *sipInbound) swapSrcDst(req *sip.Request) (fallback string) {
	dest := c.inviteOk.Destination()
	if contact := c.invite.Contact(); contact != nil {
		req.Recipient = contact.Address
		contactDest := ConvertURI(&contact.Address).GetDest()
		if c.inviteConnOpen() {
			fallback = contactDest
		} else {
			dest = contactDest
		}
	} else {
		req.Recipient = c.from.Address
	}
	if route := c.invite.RecordRoute(); route != nil {
		dest = ConvertURI(&route.Address).GetDest()
		fallback = ""
	}
	req.SetSource(c.inviteOk.Source())
	req.SetDestination(dest)
	req.RemoveHeader("From")
	req.AppendHeader((*sip.FromHeader)(c.to))
	req.RemoveHeader("To")
	req.AppendHeader((*sip.ToHeader)(c.from))
	// Remove all Via headers
	for req.RemoveHeader("Via") {
	}
	req.PrependHeader(c.generateViaHeader(req))

	rrHdrs := req.GetHeaders("Record-Route")
	for _, hdr := range rrHdrs {
		req.PrependHeader(&sip.RouteHeader{Address: hdr.(*sip.RecordRouteHeader).Address})
	}
	// Remove all Record-Route headers
	for req.RemoveHeader("Record-Route") {
	}
	return fallback
}

func (c *sipInbound) generateViaHeader(req *sip.Request) *sip.ViaHeader {
	newvia := &sip.ViaHeader{
		ProtocolName:    "SIP",
		ProtocolVersion: "2.0",
		Transport:       req.Transport(),
		Host:            c.cm.sconf.SignalingIP.String(), // This can be rewritten by transport layer
		Port:            c.cm.conf.SIPPort,               // This can be rewritten by transport layer
		Params:          sip.NewParams(),
	}
	// NOTE: Consider length of branch configurable
	newvia.Params.Add("branch", sip.GenerateBranchN(16))

	return newvia
}

func (c *sipInbound) setCSeq(req *sip.Request) {
	setCSeq(req, c.nextRequestCSeq)

	c.nextRequestCSeq++
}

func (c *sipInbound) sendBye(ctx context.Context, headers map[string]string) {
	ctx = context.WithoutCancel(ctx)
	if c.inviteOk == nil {
		return // call wasn't established
	}
	if c.invite == nil {
		return // rejected or closed
	}
	ctx, span := Tracer.Start(ctx, "sip.inbound.sendBye")
	defer span.End()
	// This function is for clients, so we need to swap src and dest
	r := sip.NewByeRequest(c.invite, c.inviteOk, nil)
	for k, v := range c.fillHeaders(nil) {
		r.AppendHeader(sip.NewHeader(k, v))
	}
	for k, v := range headers {
		r.AppendHeader(sip.NewHeader(k, v))
	}

	c.setCSeq(r)
	fallback := c.swapSrcDst(r)
	c.drop()
	sentAt := time.Now()
	ev := SignalingEvent{Type: EventByeSent, Time: sentAt, SIPMethod: string(sip.BYE)}
	if cseq := r.CSeq(); cseq != nil {
		ev.CSeq = cseq.SeqNo
	}
	res, err := sendBye(ctx, c.log, c, r)
	ev.Duration = time.Since(sentAt)
	if !byeSucceeded(res, err) && fallback != "" {
		c.log.Infow("retrying BYE via Contact", "addr", fallback)
		r.SetDestination(fallback)
		r.Via().Params.Add("branch", sip.GenerateBranchN(16))
		r.CSeq().SeqNo++
		var (
			retryRes *sip.Response
			retryErr error
		)
		done := make(chan struct{})
		go func() {
			defer close(done)
			retryRes, retryErr = sendBye(ctx, c.log, c, r)
		}()
		select {
		case <-done:
			// The retry finished, so it is the BYE's outcome.
			res, err = retryRes, retryErr
			ev.CSeq = r.CSeq().SeqNo
			ev.Duration = time.Since(sentAt)
		case <-time.After(byeRetryGrace):
			// The retry is still pending: report the first attempt.
		}
	}
	ev.Result = byeOutcome(res, err)
	if res != nil {
		ev.StatusCode = int(res.StatusCode)
	}
	c.emit(ev)
}

func (c *sipInbound) sendStatus(ctx context.Context, result Result, headers map[string]string) {
	ctx = context.WithoutCancel(ctx)
	if c.inviteOk != nil {
		return // call already established
	}
	if c.inviteTx == nil {
		return // rejected or closed
	}
	ctx, span := Tracer.Start(ctx, "sip.inbound.sendStatus")
	defer span.End()

	r := result.NewResponse(c.invite)
	for k, v := range c.fillHeaders(nil) {
		r.AppendHeader(sip.NewHeader(k, v))
	}
	for k, v := range headers {
		r.AppendHeader(sip.NewHeader(k, v))
	}

	if err := c.inviteTx.Respond(r); err == nil {
		c.setLastStatus(r.StatusCode, r.Reason)
		c.emitRejected(r.StatusCode, r.Reason)
	}
	c.drop()
}

func (c *sipInbound) WriteRequest(req *sip.Request) error {
	return c.cm.tr.transportLayer().WriteMsg(req)
}

func (c *sipInbound) Transaction(req *sip.Request) (sip.ClientTransaction, error) {
	return c.cm.tr.transactionLayer().Request(req)
}

func (c *sipInbound) newReferReq(transferTo string, headers map[string]string) (*sip.Request, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.invite == nil || c.inviteOk == nil {
		return nil, psrpc.NewErrorf(psrpc.FailedPrecondition, "can't transfer non established call") // call wasn't established
	}

	from := c.invite.From()
	if from == nil {
		return nil, psrpc.NewErrorf(psrpc.InvalidArgument, "no From URI in invite")
	}
	headers = c.fillHeaders(headers)

	// This will effectively redirect future SIP requests to this server instance (if host address is not LB).
	req := NewReferRequest(c.invite, c.inviteOk, c.contact, transferTo, headers)
	c.setCSeq(req)
	c.swapSrcDst(req)

	cseq := req.CSeq()
	if cseq == nil {
		return nil, psrpc.NewErrorf(psrpc.Internal, "missing CSeq header in REFER request")
	}
	c.referCseq = cseq.SeqNo
	return req, nil
}

func (c *sipInbound) TransferCall(ctx context.Context, transferTo string, headers map[string]string, callDone <-chan struct{}) error {
	req, err := c.newReferReq(transferTo, headers)
	if err != nil {
		return err
	}

	sentAt := time.Now()
	res, err := sendRefer(ctx, c, req, c.cm.closing.Watch())
	c.emit(referSentEvent(req, sentAt, res, err))
	if err != nil {
		return err
	}

	return waitReferResult(ctx, c.log, callDone, c.referDone)
}

func (c *sipInbound) handleNotify(req *sip.Request, tx sip.ServerTransaction) error {
	receivedAt := time.Now()
	info, err := handleNotify(req)
	if err != nil {
		return err
	}
	c.log.Infow("handling NOTIFY", "method", info.Method, "status", info.Status,
		"reason", info.Reason, "cseq", info.CSeq, "subscription", info.Sub.String())

	switch info.Method {
	default:
		return nil
	case sip.REFER:
		// Read referCseq under the lock, then release it before handing the
		// result over. That handoff can park on the unbuffered channel for
		// notifyAckTimeout, and while we hold the read lock every caller of
		// c.mu.Lock() waits: AcceptBye and CloseWithStatus among them, so an
		// arriving BYE would be what we blocked.
		c.mu.RLock()
		referCseq := c.referCseq
		c.mu.RUnlock()
		// Emit before the handoff: the handoff can end the transfer.
		if isNotifyForRefer(info, referCseq) {
			c.emit(referNotifyEvent(req, receivedAt, info))
		}
		handleReferNotify(info, referCseq, c.referDone)
		return nil
	}
}

// Close the inbound call cleanly. Depending on the call state it either sends BYE or terminates INVITE with busy status.
func (c *sipInbound) Close(ctx context.Context) {
	ctx = context.WithoutCancel(ctx)
	c.CloseWithStatus(ctx, Result{
		Code:   sip.StatusBusyHere,
		Status: "Rejected",
	}, nil)
}

// CloseWithStatus the inbound call cleanly. Depending on the call state it either sends BYE or terminates INVITE with a specified status.
func (c *sipInbound) CloseWithStatus(ctx context.Context, result Result, headers map[string]string) {
	ctx = context.WithoutCancel(ctx)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.inviteOk != nil {
		// TODO: add cause for a failure, if any
		c.sendBye(ctx, headers)
	} else if c.inviteTx != nil {
		c.sendStatus(ctx, result, headers)
	} else {
		c.drop()
	}
}

func (c *sipInbound) setLastStatus(code sip.StatusCode, reason string) {
	// Only record terminal statuses
	if code < 200 {
		return
	}
	next := &livekit.SIPStatus{
		Code:   livekit.SIPStatusCode(code),
		Status: reason,
	}
	last := c.lastCallStatus.Load()
	if last != nil && last.Code >= 200 && last.Code < 300 {
		return // Don't overwrite success
	}
	c.lastCallStatus.CompareAndSwap(last, next)
}
