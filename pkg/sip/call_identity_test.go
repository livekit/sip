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
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/icholy/digest"
	"github.com/stretchr/testify/require"

	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
	"github.com/livekit/protocol/rpc"
	"github.com/livekit/psrpc"
	"github.com/livekit/sipgo"
	"github.com/livekit/sipgo/sip"

	"github.com/livekit/sip/pkg/stats"
)

const (
	testDigestUser     = "user"
	testDigestPassword = "secret"
)

func digestAuth(context.Context, *rpc.SIPCall) (AuthInfo, error) {
	return AuthInfo{Result: AuthPassword, Auth: InboundAuth{Username: testDigestUser, Password: testDigestPassword}}, nil
}

func challenge(t *testing.T, st *serviceTest, call *sipUADialogTest) (*digest.Challenge, LocalTag) {
	t.Helper()
	req, localSDP, err := call.Invite(nil)
	require.NoError(t, err)
	call.SetLocalSDP(localSDP)
	resp := st.TestUA.TransactionRequest(t, req, true)
	require.Equal(t, sip.StatusProxyAuthRequired, resp.StatusCode)
	chal, err := digest.ParseChallenge(resp.GetHeader("Proxy-Authenticate").Value())
	require.NoError(t, err)
	return chal, LocalTag(resp.To().Params.GetOr("tag", ""))
}

func authRetry(t *testing.T, call *sipUADialogTest, chal *digest.Challenge) *sip.Request {
	t.Helper()
	req, _, err := call.Invite(call.localSDP)
	require.NoError(t, err)
	cred, err := digest.Digest(chal, digest.Options{
		Method:   "INVITE",
		URI:      req.Recipient.String(),
		Username: testDigestUser,
		Password: testDigestPassword,
	})
	require.NoError(t, err)
	req.AppendHeader(sip.NewHeader("Proxy-Authorization", cred.String()))
	return req
}

func forgetChallenges(st *serviceTest) {
	st.Manager.cmu.Lock()
	st.Manager.provisionalInvites.Purge()
	st.Manager.cmu.Unlock()
	st.Manager.infos.byLocalTag.Purge()
}

func outsideDialog(d *sipUADialogTest) []*sipUADialogTest {
	wrongTag, wrongCallID := *d, *d
	wrongTag.localTag = "other-" + d.localTag
	wrongCallID.callID = "other-" + d.callID
	return []*sipUADialogTest{&wrongTag, &wrongCallID}
}

func TestByeMatchesDialog(t *testing.T) {
	st := NewServiceTest(t, nil)
	t.Run("inbound", func(t *testing.T) {
		call, _ := st.CreateInboundCall(t)
		for _, d := range outsideDialog(call) {
			resp := st.TestUA.TransactionRequest(t, d.NewRequest(sip.BYE), true)
			require.Equal(t, sip.StatusCallTransactionDoesNotExists, resp.StatusCode)
		}
		resp := st.TestUA.TransactionRequest(t, call.NewRequest(sip.BYE), true)
		require.Equal(t, sip.StatusOK, resp.StatusCode, "the call must outlive BYEs from outside its dialog")
	})
	t.Run("outbound", func(t *testing.T) {
		call, _, _ := st.CreateOutboundCall(t)
		for _, d := range outsideDialog(call) {
			resp := st.TestUA.TransactionRequest(t, d.NewRequest(sip.BYE), false)
			require.Equal(t, sip.StatusCallTransactionDoesNotExists, resp.StatusCode)
		}
		resp := st.TestUA.TransactionRequest(t, call.NewRequest(sip.BYE), false)
		require.Equal(t, sip.StatusOK, resp.StatusCode, "the call must outlive BYEs from outside its dialog")
	})
}

func TestEmptyFromTagMatchesNoOutboundDialog(t *testing.T) {
	st := NewServiceTest(t, nil)
	call, _, _ := st.CreateOutboundCall(t, func(invite *sip.Request, _ *sip.Response) {
		empty := sipUADialogTest{
			TestUA:     st.TestUA,
			callID:     invite.CallID().Value(),
			localUser:  invite.To().Address.User,
			remoteUser: invite.From().Address.User,
			remoteTag:  LocalTag(invite.From().Params.GetOr("tag", "")),
			localCseq:  100,
		}
		for _, req := range []*sip.Request{empty.NewRequest(sip.BYE), notify(&empty)} {
			require.Equal(t, "", req.From().Params.GetOr("tag", "missing"))
			resp := st.TestUA.TransactionRequest(t, req, false)
			require.Equal(t, sip.StatusCallTransactionDoesNotExists, resp.StatusCode, "%s before the answer", req.Method)
		}
	})
	resp := st.TestUA.TransactionRequest(t, call.NewRequest(sip.BYE), false)
	require.Equal(t, sip.StatusOK, resp.StatusCode)
}

func TestCreateSIPParticipantDuplicateID(t *testing.T) {
	st := NewServiceTest(t, nil)
	call, ic := st.CreateInboundCall(t)
	req := newTestCall(st.TestUA, true).CreateSipParticipantRequest()
	req.SipCallId = string(call.remoteTag)
	_, err := st.Manager.CreateSIPParticipant(t.Context(), req)
	var perr psrpc.Error
	require.ErrorAs(t, err, &perr)
	require.Equal(t, psrpc.AlreadyExists, perr.Code())
	st.Manager.cmu.RLock()
	defer st.Manager.cmu.RUnlock()
	require.Same(t, ic, st.Manager.byLocalTag[call.remoteTag])
	require.NotContains(t, st.Manager.activeCalls, call.remoteTag)
}

func TestDigestRetryKeepsOneCallState(t *testing.T) {
	var mu sync.Mutex
	var states []*recordingStateHandler
	st := NewServiceTest(t, &serviceTestConfig{
		GetStateHandler: func(string, *rpc.SIPCallObservability, *livekit.SIPCallInfo) StateHandler {
			h := &recordingStateHandler{}
			mu.Lock()
			defer mu.Unlock()
			states = append(states, h)
			return h
		},
	})
	st.Handler.(*TestHandler).GetAuthCredentialsFunc = digestAuth

	call := newTestCall(st.TestUA, false)
	chal, tag := challenge(t, st, call)
	resp := st.TestUA.TransactionRequest(t, authRetry(t, call, chal), true)
	require.Equal(t, sip.StatusOK, resp.StatusCode)
	call.SetRemoteTag(tag)
	st.TestUA.TransactionRequest(t, call.NewRequest(sip.BYE), true)

	mu.Lock()
	require.Len(t, states, 1)
	h := states[0]
	mu.Unlock()
	waitCallEnded(t, h)
}

func TestCloseDeregistersTopicBeforeFreeingID(t *testing.T) {
	st := NewServiceTest(t, nil)
	freeAtDeregister := make(chan bool, 2)
	st.Handler.(*TestHandler).DeregisterTopicFunc = func(id string) {
		freeAtDeregister <- st.Manager.claimCallID(LocalTag(id), dialogAttempt{}, 0, "") != nil
	}
	requireFreedAfterTopic := func(t *testing.T, id LocalTag) {
		t.Helper()
		select {
		case free := <-freeAtDeregister:
			require.False(t, free)
		case <-time.After(5 * time.Second):
			t.Fatal("the topic was not deregistered")
		}
		require.Eventually(t, func() bool {
			st.Manager.cmu.RLock()
			defer st.Manager.cmu.RUnlock()
			_, claimed := st.Manager.claimedIDs[id]
			_, in := st.Manager.byLocalTag[id]
			_, out := st.Manager.activeCalls[id]
			return !claimed && !in && !out
		}, time.Second, 10*time.Millisecond, "a closed call leaves no entry under its ID")
	}
	t.Run("inbound", func(t *testing.T) {
		call, _ := st.CreateInboundCall(t)
		st.TestUA.TransactionRequest(t, call.NewRequest(sip.BYE), true)
		requireFreedAfterTopic(t, call.remoteTag)
	})
	t.Run("outbound", func(t *testing.T) {
		call, _, _ := st.CreateOutboundCall(t)
		st.TestUA.TransactionRequest(t, call.NewRequest(sip.BYE), false)
		requireFreedAfterTopic(t, call.remoteTag)
	})
}

func TestOutboundTransferTopicUsesCallID(t *testing.T) {
	st := NewServiceTest(t, nil)
	var mu sync.Mutex
	var topics []string
	st.Handler.(*TestHandler).RegisterTopicFunc = func(id string) error {
		mu.Lock()
		defer mu.Unlock()
		topics = append(topics, id)
		return nil
	}
	req := newTestCall(st.TestUA, true).CreateSipParticipantRequest()
	req.ParticipantAttributes = map[string]string{livekit.AttrSIPCallID: "SCL_other"}
	_, err := st.Manager.CreateSIPParticipant(t.Context(), req)
	require.NoError(t, err)
	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, []string{req.SipCallId}, topics)
}

type finalResponses struct {
	sip.ServerTransaction
	onFinal func(*sip.Response)
	mu      sync.Mutex
	codes   []sip.StatusCode
}

func (tx *finalResponses) Respond(res *sip.Response) error {
	if res.StatusCode >= 200 {
		if tx.onFinal != nil {
			tx.onFinal(res)
		}
		tx.mu.Lock()
		tx.codes = append(tx.codes, res.StatusCode)
		tx.mu.Unlock()
	}
	return tx.ServerTransaction.Respond(res)
}

type handledRequest struct {
	method sip.RequestMethod
	branch string
	codes  []sip.StatusCode
}

type recordedService struct {
	*serviceTest
	handled chan handledRequest
}

func newRecordedService(t *testing.T, conf serviceTestConfig, onFinal func(*sip.Response)) *recordedService {
	handled := make(chan handledRequest, 64)
	conf.Interceptors = []HandlerInterceptor{func(next sipgo.RequestHandler) sipgo.RequestHandler {
		return func(log *slog.Logger, req *sip.Request, tx sip.ServerTransaction) {
			rec := &finalResponses{ServerTransaction: tx, onFinal: onFinal}
			next(log, req, rec)
			rec.mu.Lock()
			codes := rec.codes
			rec.mu.Unlock()
			handled <- handledRequest{method: req.Method, branch: req.Via().Params.GetOr("branch", ""), codes: codes}
		}
	}}
	return &recordedService{serviceTest: NewServiceTest(t, &conf), handled: handled}
}

func (s *recordedService) waitHandled(t *testing.T, req *sip.Request) []sip.StatusCode {
	t.Helper()
	branch := req.Via().Params.GetOr("branch", "")
	for {
		select {
		case h := <-s.handled:
			if h.method == req.Method && h.branch == branch {
				return h.codes
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("the %s was not handled", req.Method)
		}
	}
}

func (s *recordedService) send(t *testing.T, req *sip.Request) []sip.StatusCode {
	t.Helper()
	tx, err := s.TestUA.Client.TransactionRequest(req)
	require.NoError(t, err)
	t.Cleanup(tx.Terminate)
	return s.waitHandled(t, req)
}

func inviteErrors(t *testing.T, reason string) float64 {
	return gatherCounter(t, "livekit_sip_invite_error", map[string]string{"reason": reason})
}

func TestRejectBeforeAuth(t *testing.T) {
	for _, hidden := range []bool{false, true} {
		t.Run(fmt.Sprintf("hidden=%v", hidden), func(t *testing.T) {
			st := newRecordedService(t, serviceTestConfig{HideInboundPort: hidden}, nil)
			var auths atomic.Int32
			inAuth, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			t.Cleanup(func() { once.Do(func() { close(release) }) })
			st.Handler.(*TestHandler).GetAuthCredentialsFunc = func(ctx context.Context, call *rpc.SIPCall) (AuthInfo, error) {
				if auths.Add(1) == 2 {
					close(inAuth)
					<-release
				}
				return digestAuth(ctx, call)
			}
			unlessHidden := func(code sip.StatusCode) []sip.StatusCode {
				if hidden {
					return nil
				}
				return []sip.StatusCode{code}
			}
			rejected := func(t *testing.T, reason string, req *sip.Request, want []sip.StatusCode) {
				t.Helper()
				before := inviteErrors(t, reason)
				require.Equal(t, want, st.send(t, req))
				require.Equal(t, before+1, inviteErrors(t, reason), "counted under %q", reason)
			}

			unknown := newTestCall(st.TestUA, false)
			unknown.SetRemoteTag("SCL_victim")
			req, _, err := unknown.Invite(nil)
			require.NoError(t, err)
			rejected(t, "no-dialog", req, unlessHidden(sip.StatusCallTransactionDoesNotExists))
			require.Zero(t, auths.Load(), "no call state may exist for it")
			st.Manager.cmu.RLock()
			require.NotContains(t, st.Manager.byLocalTag, LocalTag("SCL_victim"))
			st.Manager.cmu.RUnlock()
			require.NotNil(t, st.Manager.claimCallID("SCL_victim", dialogAttempt{}, 0, ""), "the rejection must not hold the call ID")

			call := newTestCall(st.TestUA, false)
			call.localCseq = 5 // leaves room below the challenged CSeq for the out-of-order INVITE
			chal, tag := challenge(t, st.serviceTest, call)
			retry := authRetry(t, call, chal)
			call.localCseq = retry.CSeq().SeqNo
			duplicate := authRetry(t, call, chal)
			tx, err := st.TestUA.Client.TransactionRequest(retry)
			require.NoError(t, err)
			t.Cleanup(tx.Terminate)
			select {
			case <-inAuth:
			case <-time.After(5 * time.Second):
				t.Fatal("the retry did not reach the auth lookup")
			}
			rejected(t, "merged-request", duplicate, unlessHidden(sip.StatusLoopDetected))
			once.Do(func() { close(release) })
			resp := getFinalResponseOrFail(t, nil, tx)
			require.Equal(t, sip.StatusOK, resp.StatusCode)
			require.NoError(t, st.TestUA.Client.WriteRequest(sip.NewAckRequest(retry, resp, nil)))
			call.SetRemoteTag(tag)
			t.Cleanup(func() { st.TestUA.TransactionRequest(t, call.NewRequest(sip.BYE), true) })

			outOfOrder := *call
			outOfOrder.localCseq = 1
			req, _, err = outOfOrder.Invite(call.localSDP)
			require.NoError(t, err)
			rejected(t, "out-of-order", req, []sip.StatusCode{sip.StatusInternalServerError})
		})
	}
}

func TestChallengedInviteRepeat(t *testing.T) {
	var st *recordedService
	heldAtChallenge := make(chan bool, 4)
	var states atomic.Int32
	st = newRecordedService(t, serviceTestConfig{
		GetStateHandler: func(string, *rpc.SIPCallObservability, *livekit.SIPCallInfo) StateHandler {
			states.Add(1)
			return &recordingStateHandler{}
		},
	}, func(res *sip.Response) {
		if res.StatusCode == sip.StatusProxyAuthRequired {
			st.Manager.cmu.RLock()
			_, held := st.Manager.claimedIDs[LocalTag(res.To().Params.GetOr("tag", ""))]
			st.Manager.cmu.RUnlock()
			heldAtChallenge <- held
		}
	})
	var auths atomic.Int32
	st.Handler.(*TestHandler).GetAuthCredentialsFunc = func(ctx context.Context, call *rpc.SIPCall) (AuthInfo, error) {
		auths.Add(1)
		return digestAuth(ctx, call)
	}

	call := newTestCall(st.TestUA, false)
	chal, tag := challenge(t, st.serviceTest, call)
	require.False(t, <-heldAtChallenge, "the challenged INVITE must free the call ID before its 407")

	call.localCseq--
	repeat, _, err := call.Invite(call.localSDP)
	require.NoError(t, err)
	resp := st.TestUA.TransactionRequest(t, repeat, true)
	require.Equal(t, sip.StatusProxyAuthRequired, resp.StatusCode)
	require.Equal(t, string(tag), resp.To().Params.GetOr("tag", ""))
	again, err := digest.ParseChallenge(resp.GetHeader("Proxy-Authenticate").Value())
	require.NoError(t, err)
	require.Equal(t, chal.Nonce, again.Nonce, "the repeat gets the same 407")
	require.EqualValues(t, 1, auths.Load(), "the repeat needs no auth lookup")
	require.EqualValues(t, 1, states.Load(), "the repeat makes no state")

	// The same CSeq and To tag from another dialog attempt is not a repeat.
	for _, other := range outsideDialog(call) {
		other.localCseq = repeat.CSeq().SeqNo
		other.SetRemoteTag(tag)
		req, _, err := other.Invite(call.localSDP)
		require.NoError(t, err)
		require.Equal(t, sip.StatusCallTransactionDoesNotExists, st.TestUA.TransactionRequest(t, req, true).StatusCode)
	}

	retry := authRetry(t, call, chal)
	resp = st.TestUA.TransactionRequest(t, retry, true)
	require.Equal(t, sip.StatusOK, resp.StatusCode)
	require.Equal(t, string(tag), resp.To().Params.GetOr("tag", ""))
	call.SetRemoteTag(tag)
	t.Cleanup(func() { st.TestUA.TransactionRequest(t, call.NewRequest(sip.BYE), true) })
	require.EqualValues(t, 1, states.Load(), "the retry adopts the challenged state")
	st.Manager.cmu.RLock()
	defer st.Manager.cmu.RUnlock()
	require.Len(t, st.Manager.byLocalTag, 1)
	require.Equal(t, retry.CSeq().SeqNo, st.Manager.byLocalTag[tag].cc.InviteCSeq())
}

func TestOlderRetryLosesCallID(t *testing.T) {
	for _, tc := range []struct {
		name        string
		holdInAuth  bool // otherwise held after its auth lookup
		credentials bool
	}{
		{name: "in auth lookup", holdInAuth: true, credentials: true},
		{name: "past auth lookup", credentials: true},
		{name: "challenged past auth lookup"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			held, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			hold := func() {
				close(held)
				<-release
			}
			var authorized, states atomic.Int32
			var first atomic.Pointer[recordingStateHandler]
			st := newRecordedService(t, serviceTestConfig{
				GetStateHandler: func(string, *rpc.SIPCallObservability, *livekit.SIPCallInfo) StateHandler {
					states.Add(1)
					h := &recordingStateHandler{}
					first.CompareAndSwap(nil, h)
					return &gatedStateHandler{recordingStateHandler: h, gate: func(ev SignalingEvent) {
						if !tc.holdInAuth && ev.Type == EventInviteAuthorized && authorized.Add(1) == 2 {
							hold()
						}
					}}
				},
			}, nil)
			t.Cleanup(func() { once.Do(func() { close(release) }) })
			var auths atomic.Int32
			st.Handler.(*TestHandler).GetAuthCredentialsFunc = func(ctx context.Context, call *rpc.SIPCall) (AuthInfo, error) {
				if tc.holdInAuth && auths.Add(1) == 2 {
					hold()
				}
				return digestAuth(ctx, call)
			}

			call := newTestCall(st.TestUA, false)
			chal, tag := challenge(t, st.serviceTest, call)
			older := authRetry(t, call, chal)
			if !tc.credentials {
				older.RemoveHeader("Proxy-Authorization")
			}
			newer := authRetry(t, call, chal)
			tx, err := st.TestUA.Client.TransactionRequest(older)
			require.NoError(t, err)
			t.Cleanup(tx.Terminate)
			select {
			case <-held:
			case <-time.After(5 * time.Second):
				t.Fatal("the older INVITE was not held")
			}

			resp := st.TestUA.TransactionRequest(t, newer, true)
			require.Equal(t, sip.StatusOK, resp.StatusCode)
			call.SetRemoteTag(tag)
			t.Cleanup(func() { st.TestUA.TransactionRequest(t, call.NewRequest(sip.BYE), true) })

			once.Do(func() { close(release) })
			codes := st.waitHandled(t, older)
			if tc.credentials {
				require.Empty(t, codes, "the older INVITE must not become a second call")
			} else {
				require.Equal(t, []sip.StatusCode{sip.StatusProxyAuthRequired}, codes)
			}
			if tc.holdInAuth {
				require.EqualValues(t, 1, states.Load(), "the older INVITE must make no state")
			} else {
				waitCallEnded(t, first.Load())
			}
			info, _ := st.Manager.infos.byLocalTag.Get(tag)
			info.Lock()
			require.Nil(t, info.challenge, "nothing would adopt a state the older INVITE parked")
			info.Unlock()
			st.Manager.cmu.RLock()
			defer st.Manager.cmu.RUnlock()
			require.Equal(t, newer.CSeq().SeqNo, st.Manager.byLocalTag[tag].cc.InviteCSeq())
		})
	}
}

type gatedStateHandler struct {
	*recordingStateHandler
	gate func(SignalingEvent)
}

func (h *gatedStateHandler) HandleSignalingEvent(ev SignalingEvent) {
	h.gate(ev)
	h.recordingStateHandler.HandleSignalingEvent(ev)
}

func TestEchoedTagRetryOnAnotherServer(t *testing.T) {
	st := NewServiceTest(t, nil)
	st.Manager.conf.RequireDigestOpaque = true
	st.Handler.(*TestHandler).GetAuthCredentialsFunc = digestAuth
	call := newTestCall(st.TestUA, false)
	chal, tag := challenge(t, st, call)
	forgetChallenges(st)

	foreign := *call
	foreign.SetRemoteTag("SCL_foreign")
	resp := st.TestUA.TransactionRequest(t, authRetry(t, &foreign, chal), true)
	require.Equal(t, sip.StatusCallTransactionDoesNotExists, resp.StatusCode, "the nonce names another To tag")

	call.SetRemoteTag(tag)
	resp = st.TestUA.TransactionRequest(t, authRetry(t, call, chal), true)
	require.Equal(t, sip.StatusOK, resp.StatusCode)
	st.TestUA.TransactionRequest(t, call.NewRequest(sip.BYE), true)
}

func TestDigestRetryForAnotherProject(t *testing.T) {
	for _, retry := range []AuthInfo{
		{Result: AuthAccept, ProjectID: "p_retry", TrunkID: "ST_challenged"},
		{Result: AuthAccept, ProjectID: "p_challenged", TrunkID: "ST_retry"},
	} {
		t.Run(retry.ProjectID+"/"+retry.TrunkID, func(t *testing.T) {
			var states atomic.Int32
			st := NewServiceTest(t, &serviceTestConfig{
				GetStateHandler: func(string, *rpc.SIPCallObservability, *livekit.SIPCallInfo) StateHandler {
					states.Add(1)
					return &recordingStateHandler{}
				},
			})
			var auths atomic.Int32
			st.Handler.(*TestHandler).GetAuthCredentialsFunc = func(ctx context.Context, call *rpc.SIPCall) (AuthInfo, error) {
				if auths.Add(1) == 1 {
					info, err := digestAuth(ctx, call)
					info.ProjectID, info.TrunkID = "p_challenged", "ST_challenged"
					return info, err
				}
				return retry, nil
			}
			call := newTestCall(st.TestUA, false)
			_, tag := challenge(t, st, call)
			req, _, err := call.Invite(call.localSDP)
			require.NoError(t, err)
			resp := st.TestUA.TransactionRequest(t, req, true)
			require.Equal(t, sip.StatusOK, resp.StatusCode)
			call.SetRemoteTag(tag)
			t.Cleanup(func() { st.TestUA.TransactionRequest(t, call.NewRequest(sip.BYE), true) })

			require.EqualValues(t, 2, states.Load())
			info, _ := st.Manager.infos.byLocalTag.Get(tag)
			info.Lock()
			defer info.Unlock()
			require.NotNil(t, info.challenge, "the challenged state is left to its timer")
		})
	}
}

func TestSecondChallengeForAnotherProject(t *testing.T) {
	st := NewServiceTest(t, nil)
	var auths atomic.Int32
	st.Handler.(*TestHandler).GetAuthCredentialsFunc = func(ctx context.Context, c *rpc.SIPCall) (AuthInfo, error) {
		info, err := digestAuth(ctx, c)
		info.ProjectID = "p_first"
		if auths.Add(1) > 1 {
			info.ProjectID = "p_second"
		}
		return info, err
	}
	call := newTestCall(st.TestUA, false)
	_, tag := challenge(t, st, call)
	info, _ := st.Manager.infos.byLocalTag.Get(tag)
	info.Lock()
	first := info.challenge
	info.Unlock()

	req, _, err := call.Invite(call.localSDP)
	require.NoError(t, err)
	require.Equal(t, sip.StatusProxyAuthRequired, st.TestUA.TransactionRequest(t, req, true).StatusCode)
	info.Lock()
	require.Equal(t, "p_second", info.challenge.projectID)
	require.False(t, first.done)
	info.Unlock()
	require.True(t, first.timer.Stop(), "the first project's state must keep its timer")
}

func TestOutboundClaimCannotBeTaken(t *testing.T) {
	st := NewServiceTest(t, nil)
	require.NotNil(t, st.Manager.claimCallID("SCL_out", dialogAttempt{}, 0, ""))
	require.Nil(t, st.Manager.claimCallID("SCL_out", dialogAttempt{}, 1, "creds"), "an outbound call's claim has no dialog attempt to retry")
}

func TestLiveClaimCannotBeTaken(t *testing.T) {
	st := NewServiceTest(t, nil)
	st.Handler.(*TestHandler).GetAuthCredentialsFunc = digestAuth
	inRoom, release := make(chan struct{}), make(chan struct{})
	var rooms atomic.Int32
	var once sync.Once
	t.Cleanup(func() { once.Do(func() { close(release) }) })
	makeRoom := st.Manager.getRoom
	st.Manager.getRoom = func(log logger.Logger, rs *RoomStats) RoomInterface {
		if rooms.Add(1) == 1 {
			close(inRoom)
			<-release
		}
		return makeRoom(log, rs)
	}

	call := newTestCall(st.TestUA, false)
	chal, tag := challenge(t, st, call)
	retry := authRetry(t, call, chal)
	newer := authRetry(t, call, chal)
	tx, err := st.TestUA.Client.TransactionRequest(retry)
	require.NoError(t, err)
	t.Cleanup(tx.Terminate)
	select {
	case <-inRoom:
	case <-time.After(5 * time.Second):
		t.Fatal("the retry did not reach the room factory")
	}

	resp := st.TestUA.TransactionRequest(t, newer, true)
	require.Equal(t, sip.StatusLoopDetected, resp.StatusCode, "a newer CSeq must not take the ID of a call that exists")
	once.Do(func() { close(release) })
	resp = getFinalResponseOrFail(t, nil, tx)
	require.Equal(t, sip.StatusOK, resp.StatusCode)
	require.NoError(t, st.TestUA.Client.WriteRequest(sip.NewAckRequest(retry, resp, nil)))
	call.SetRemoteTag(tag)
	t.Cleanup(func() { st.TestUA.TransactionRequest(t, call.NewRequest(sip.BYE), true) })
	require.EqualValues(t, 1, rooms.Load(), "one call under the ID")
}

func TestRetryOvertakesForgottenChallenge(t *testing.T) {
	for _, sameCSeq := range []bool{false, true} {
		t.Run(fmt.Sprintf("sameCSeq=%v", sameCSeq), func(t *testing.T) {
			st := NewServiceTest(t, nil)
			var auths atomic.Int32
			inAuth, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			t.Cleanup(func() { once.Do(func() { close(release) }) })
			st.Handler.(*TestHandler).GetAuthCredentialsFunc = func(ctx context.Context, c *rpc.SIPCall) (AuthInfo, error) {
				if auths.Add(1) == 2 {
					close(inAuth)
					<-release
				}
				return digestAuth(ctx, c)
			}
			call := newTestCall(st.TestUA, false)
			chal, tag := challenge(t, st, call)
			st.Manager.infos.byLocalTag.Purge()
			call.localCseq--
			copied, _, err := call.Invite(call.localSDP)
			require.NoError(t, err)
			tx, err := st.TestUA.Client.TransactionRequest(copied)
			require.NoError(t, err)
			t.Cleanup(tx.Terminate)
			select {
			case <-inAuth:
			case <-time.After(5 * time.Second):
				t.Fatal("the copy did not reach the auth lookup")
			}

			if sameCSeq {
				call.localCseq--
			}
			resp := st.TestUA.TransactionRequest(t, authRetry(t, call, chal), true)
			require.Equal(t, sip.StatusOK, resp.StatusCode)
			call.SetRemoteTag(tag)
			t.Cleanup(func() { st.TestUA.TransactionRequest(t, call.NewRequest(sip.BYE), true) })
		})
	}
}

func taggedRetryWithChallengeFrom(t *testing.T, st *serviceTest, call *sipUADialogTest, chal *digest.Challenge, tag LocalTag, at time.Time, opaque bool) *sip.Request {
	t.Helper()
	old := *chal
	var err error
	old.Nonce, err = issueDigestNonce(st.Manager.sealer, call.callID, at)
	require.NoError(t, err)
	old.Opaque = ""
	if opaque {
		old.Opaque, err = issueDigestOpaque(st.Manager.sealer, call.callID, digestTags{from: RemoteTag(call.localTag), to: tag}, at)
		require.NoError(t, err)
	}
	retry := *call
	retry.SetRemoteTag(tag)
	return authRetry(t, &retry, &old)
}

func TestTaggedRetryOfOldChallenge(t *testing.T) {
	st := NewServiceTest(t, nil)
	st.Handler.(*TestHandler).GetAuthCredentialsFunc = digestAuth
	call := newTestCall(st.TestUA, false)
	chal, tag := challenge(t, st, call)
	forgetChallenges(st)

	stale := taggedRetryWithChallengeFrom(t, st, call, chal, tag, time.Now().Add(-digestNonceTTL-5*time.Second), true)
	resp := st.TestUA.TransactionRequest(t, stale, true)
	require.Equal(t, sip.StatusProxyAuthRequired, resp.StatusCode)
	again, err := digest.ParseChallenge(resp.GetHeader("Proxy-Authenticate").Value())
	require.NoError(t, err)
	require.True(t, again.Stale)

	// Or one from a clock far ahead.
	for _, at := range []time.Time{time.Now().Add(-24 * time.Hour), time.Now().Add(callCacheTTL + 5*time.Second)} {
		for _, opaque := range []bool{true, false} {
			forgetChallenges(st)
			old := taggedRetryWithChallengeFrom(t, st, call, chal, tag, at, opaque)
			resp = st.TestUA.TransactionRequest(t, old, true)
			require.Equal(t, sip.StatusCallTransactionDoesNotExists, resp.StatusCode, "issued %v, opaque: %v", at, opaque)
		}
	}
}

func TestOpaqueBoundToDialog(t *testing.T) {
	st := NewServiceTest(t, nil)
	st.Manager.conf.RequireDigestOpaque = true
	st.Handler.(*TestHandler).GetAuthCredentialsFunc = digestAuth
	call := newTestCall(st.TestUA, false)
	chal, tag := challenge(t, st, call)

	otherCallID := *call
	otherCallID.callID = "other-" + call.callID
	otherCallID.SetRemoteTag(tag)
	otherFrom := *call
	otherFrom.localTag = "other-" + call.localTag
	otherFrom.SetRemoteTag(tag)
	second := newTestCall(st.TestUA, false)
	chal2, _ := challenge(t, st, second)
	cross := *call
	cross.SetRemoteTag(tag)
	for name, req := range map[string]*sip.Request{
		"another Call-ID":    authRetry(t, &otherCallID, chal),
		"another From tag":   authRetry(t, &otherFrom, chal),
		"another call's 407": authRetry(t, &cross, chal2),
	} {
		require.Equal(t, sip.StatusCallTransactionDoesNotExists, st.TestUA.TransactionRequest(t, req, true).StatusCode, name)
	}
	st.Manager.cmu.RLock()
	defer st.Manager.cmu.RUnlock()
	require.Empty(t, st.Manager.claimedIDs)
	require.Empty(t, st.Manager.byLocalTag)
}

func TestEchoedTagRetryOfOlderServer(t *testing.T) {
	for _, required := range []bool{false, true} {
		t.Run(fmt.Sprintf("RequireDigestOpaque=%v", required), func(t *testing.T) {
			st := NewServiceTest(t, nil)
			st.Manager.conf.RequireDigestOpaque = required
			st.Handler.(*TestHandler).GetAuthCredentialsFunc = digestAuth
			call := newTestCall(st.TestUA, false)
			chal, tag := challenge(t, st, call)
			chal.Opaque = ""
			forgetChallenges(st)

			call.SetRemoteTag(tag)
			admitted, rejected := unprovenToTag(t, "admitted"), unprovenToTag(t, "rejected")
			flagged := inviteErrors(t, "unproven-to-tag")
			resp := st.TestUA.TransactionRequest(t, authRetry(t, call, chal), true)
			if required {
				require.Equal(t, sip.StatusCallTransactionDoesNotExists, resp.StatusCode)
				require.Equal(t, rejected+1, unprovenToTag(t, "rejected"))
				require.Equal(t, flagged+1, inviteErrors(t, "unproven-to-tag"))
				return
			}
			require.Equal(t, sip.StatusOK, resp.StatusCode)
			require.Equal(t, admitted+1, unprovenToTag(t, "admitted"), "what turning RequireDigestOpaque on would reject")
			st.TestUA.TransactionRequest(t, call.NewRequest(sip.BYE), true)
		})
	}
}

func unprovenToTag(t *testing.T, result string) float64 {
	return gatherCounter(t, "livekit_sip_invite_unproven_to_tag", map[string]string{"result": result})
}

// An opaque that does not verify proves nothing, so the retry is judged as one
// without an opaque: on its nonce while opaques are not required, as servers
// before the opaque judge it, and rejected once they are.
func TestEchoedTagRetryWithUnusableOpaque(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mangle func(t *testing.T, st *serviceTest, call *sipUADialogTest, opaque string) string
	}{
		{"cut short", func(_ *testing.T, _ *serviceTest, _ *sipUADialogTest, o string) string { return o[:len(o)-8] }},
		{"for another To tag", func(t *testing.T, st *serviceTest, call *sipUADialogTest, _ string) string {
			o, err := issueDigestOpaque(st.Manager.sealer, call.callID, digestTags{from: RemoteTag(call.localTag), to: "SCL_other"}, time.Now())
			require.NoError(t, err)
			return o
		}},
	} {
		for _, required := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/RequireDigestOpaque=%v", tc.name, required), func(t *testing.T) {
				st := NewServiceTest(t, nil)
				st.Manager.conf.RequireDigestOpaque = required
				st.Handler.(*TestHandler).GetAuthCredentialsFunc = digestAuth
				call := newTestCall(st.TestUA, false)
				chal, tag := challenge(t, st, call)
				chal.Opaque = tc.mangle(t, st, call, chal.Opaque)
				forgetChallenges(st)

				call.SetRemoteTag(tag)
				resp := st.TestUA.TransactionRequest(t, authRetry(t, call, chal), true)
				if required {
					require.Equal(t, sip.StatusCallTransactionDoesNotExists, resp.StatusCode)
					return
				}
				require.Equal(t, sip.StatusOK, resp.StatusCode)
				st.TestUA.TransactionRequest(t, call.NewRequest(sip.BYE), true)
			})
		}
	}
}

// The opaque must not let a caller decide where its From tag ends. Here the From
// tag holds a zero byte and the rest of a victim's call ID; the opaque, read the
// other way, would name From tag "a" and a To tag that starts with that ID.
func TestOpaqueFromTagWithZeroByte(t *testing.T) {
	st := NewServiceTest(t, nil)
	st.Manager.conf.RequireDigestOpaque = true
	st.Handler.(*TestHandler).GetAuthCredentialsFunc = digestAuth
	call := newTestCall(st.TestUA, false)
	call.localTag = "a\x00SCL_victimvictim"
	chal, tag := challenge(t, st, call)

	forged := *call
	forged.localTag = "a"
	forged.SetRemoteTag("SCL_victimvictim\x00" + tag)
	forgetChallenges(st)
	resp := st.TestUA.TransactionRequest(t, authRetry(t, &forged, chal), true)
	require.Equal(t, sip.StatusCallTransactionDoesNotExists, resp.StatusCode)
}

// While opaques are not required, a To tag that only a nonce vouched for must not
// be sealed into the next 407's opaque, or the caller keeps an ID it chose after
// they are.
func TestNonceVouchedToTagNotSealed(t *testing.T) {
	st := NewServiceTest(t, nil)
	st.Handler.(*TestHandler).GetAuthCredentialsFunc = digestAuth
	call := newTestCall(st.TestUA, false)
	chal, _ := challenge(t, st, call)
	const chosen = LocalTag("SCL_victimvictim")
	stale := taggedRetryWithChallengeFrom(t, st, call, chal, chosen, time.Now().Add(-digestNonceTTL-5*time.Second), false)
	resp := st.TestUA.TransactionRequest(t, stale, true)
	require.Equal(t, sip.StatusProxyAuthRequired, resp.StatusCode)
	minted, err := digest.ParseChallenge(resp.GetHeader("Proxy-Authenticate").Value())
	require.NoError(t, err)
	tags, _, err := openDigestOpaque(st.Manager.sealer, minted.Opaque, call.callID)
	require.NoError(t, err)
	require.Empty(t, tags.to)

	st.Manager.conf.RequireDigestOpaque = true
	retry := *call
	retry.SetRemoteTag(chosen)
	resp = st.TestUA.TransactionRequest(t, authRetry(t, &retry, minted), true)
	require.Equal(t, sip.StatusCallTransactionDoesNotExists, resp.StatusCode)
}

// Nor may such a To tag be remembered for the attempt: its next INVITE without a
// To tag would be given the caller's ID, and that 407 would seal it.
func TestNonceVouchedToTagNotRemembered(t *testing.T) {
	st := NewServiceTest(t, nil)
	st.Handler.(*TestHandler).GetAuthCredentialsFunc = digestAuth
	call := newTestCall(st.TestUA, false)
	chal, _ := challenge(t, st, call)
	chal.Opaque = ""

	const chosen = LocalTag("SCL_victimvictim")
	attempt := *call
	attempt.localTag += "x"
	attempt.SetRemoteTag(chosen)
	req, _, err := attempt.Invite(call.localSDP)
	require.NoError(t, err)
	cred, err := digest.Digest(chal, digest.Options{Method: "INVITE", URI: req.Recipient.String(), Username: testDigestUser, Password: "wrong"})
	require.NoError(t, err)
	req.AppendHeader(sip.NewHeader("Proxy-Authorization", cred.String()))
	require.Equal(t, sip.StatusUnauthorized, st.TestUA.TransactionRequest(t, req, true).StatusCode)

	attempt.SetRemoteTag("")
	_, given := challenge(t, st, &attempt)
	require.NotEqual(t, chosen, given)
}

// While the authenticated retry is in its auth lookup, neither a copy of the challenged
// INVITE without credentials at the CSeq the retry kept, nor a newer INVITE with
// another From tag, may take the ID from that retry.
func TestPendingClaimKeptFromOthers(t *testing.T) {
	st := NewServiceTest(t, nil)
	var auths atomic.Int32
	inAuth, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	t.Cleanup(func() { once.Do(func() { close(release) }) })
	st.Handler.(*TestHandler).GetAuthCredentialsFunc = func(ctx context.Context, c *rpc.SIPCall) (AuthInfo, error) {
		if auths.Add(1) == 2 {
			close(inAuth)
			<-release
		}
		return digestAuth(ctx, c)
	}
	call := newTestCall(st.TestUA, false)
	chal, tag := challenge(t, st, call)
	st.Manager.infos.byLocalTag.Purge()
	call.localCseq--
	retry := authRetry(t, call, chal)
	call.localCseq--
	copied, _, err := call.Invite(call.localSDP)
	require.NoError(t, err)
	other := *call
	other.localTag = "other-" + call.localTag
	other.SetRemoteTag(tag)
	other.localCseq = retry.CSeq().SeqNo + 1
	stranger := authRetry(t, &other, chal)

	tx, err := st.TestUA.Client.TransactionRequest(retry)
	require.NoError(t, err)
	t.Cleanup(tx.Terminate)
	select {
	case <-inAuth:
	case <-time.After(5 * time.Second):
		t.Fatal("the retry did not reach the auth lookup")
	}
	require.Equal(t, sip.StatusLoopDetected, st.TestUA.TransactionRequest(t, copied, true).StatusCode)
	require.Equal(t, sip.StatusInternalServerError, st.TestUA.TransactionRequest(t, stranger, true).StatusCode)
	require.EqualValues(t, 2, auths.Load())

	once.Do(func() { close(release) })
	resp := getFinalResponseOrFail(t, nil, tx)
	require.Equal(t, sip.StatusOK, resp.StatusCode)
	require.NoError(t, st.TestUA.Client.WriteRequest(sip.NewAckRequest(retry, resp, nil)))
	call.SetRemoteTag(tag)
	t.Cleanup(func() { st.TestUA.TransactionRequest(t, call.NewRequest(sip.BYE), true) })
}

func TestRemoteByeDuringOwnBye(t *testing.T) {
	st := NewServiceTest(t, nil)
	call, oc, _ := st.CreateOutboundCall(t)
	byes := call.RegisterRequestChannel(string(sip.BYE))

	closed := make(chan struct{})
	go func() {
		defer close(closed)
		oc.CloseWith(context.Background(), EndCall{Status: CallHangup, Term: stats.Success("hangup"), Reason: livekit.DisconnectReason_CLIENT_INITIATED})
	}()
	var ours *sipUARequest
	select {
	case ours = <-byes:
	case <-time.After(5 * time.Second):
		t.Fatal("the server did not send BYE")
	}

	tx, err := st.TestUA.Client.TransactionRequest(call.NewRequest(sip.BYE))
	require.NoError(t, err)
	t.Cleanup(tx.Terminate)
	var status sip.StatusCode
	select {
	case resp := <-tx.Responses():
		status = resp.StatusCode
	case <-time.After(3 * time.Second):
	}
	require.NoError(t, ours.tx.Respond(sip.NewResponseFromRequest(ours.req, sip.StatusOK, "OK", nil)))
	<-closed
	require.Equal(t, sip.StatusOK, status, "the remote BYE must be answered while the server's own BYE is pending")
}

func notify(d *sipUADialogTest) *sip.Request {
	req := d.NewRequest(sip.NOTIFY)
	req.AppendHeader(sip.NewHeader("Event", "refer;id=999"))
	req.AppendHeader(sip.NewHeader("Subscription-State", "active"))
	req.AppendHeader(sip.NewHeader("Content-Type", "message/sipfrag"))
	req.SetBody([]byte("SIP/2.0 100 Trying\r\n\r\n"))
	return req
}

func TestAckAndNotifyMatchDialog(t *testing.T) {
	st := newRecordedService(t, serviceTestConfig{}, nil)
	requireNotifyMatches := func(t *testing.T, call *sipUADialogTest, fromUAC bool) {
		t.Helper()
		for _, d := range outsideDialog(call) {
			resp := st.TestUA.TransactionRequest(t, notify(d), fromUAC)
			require.Equal(t, sip.StatusCallTransactionDoesNotExists, resp.StatusCode)
		}
		resp := st.TestUA.TransactionRequest(t, notify(call), fromUAC)
		require.Equal(t, sip.StatusOK, resp.StatusCode)
	}
	t.Run("inbound NOTIFY", func(t *testing.T) {
		call, _ := st.CreateInboundCall(t)
		requireNotifyMatches(t, call, true)
	})
	t.Run("outbound NOTIFY", func(t *testing.T) {
		call, _, _ := st.CreateOutboundCall(t)
		requireNotifyMatches(t, call, false)
	})
	t.Run("inbound ACK", func(t *testing.T) {
		call := newTestCall(st.TestUA, false)
		invite, offer, err := call.Invite(nil)
		require.NoError(t, err)
		call.SetLocalSDP(offer)
		tx, err := st.TestUA.Client.TransactionRequest(invite)
		require.NoError(t, err)
		t.Cleanup(tx.Terminate)
		resp := getFinalResponseOrFail(t, nil, tx)
		require.Equal(t, sip.StatusOK, resp.StatusCode)
		call.SetRemoteTag(LocalTag(resp.To().Params.GetOr("tag", "")))
		t.Cleanup(func() { st.TestUA.TransactionRequest(t, call.NewRequest(sip.BYE), true) })
		st.Manager.cmu.RLock()
		ic := st.Manager.byLocalTag[call.remoteTag]
		st.Manager.cmu.RUnlock()

		for _, d := range outsideDialog(call) {
			ack := d.NewRequest(sip.ACK)
			setCSeq(ack, invite.CSeq().SeqNo)
			require.NoError(t, st.TestUA.Client.WriteRequest(ack))
			st.waitHandled(t, ack)
			require.False(t, ic.cc.GotACK(), "an ACK from outside the dialog")
		}
		ack := sip.NewAckRequest(invite, resp, nil)
		require.NoError(t, st.TestUA.Client.WriteRequest(ack))
		st.waitHandled(t, ack)
		require.True(t, ic.cc.GotACK())
	})
}

// RFC 3261 section 12.2.2 keys the replay to requests without a To tag: a
// rejection cached for an INVITE outside the dialog must not answer the
// dialog's own re-INVITE.
func TestRejectionReplaySkipsDialog(t *testing.T) {
	st := NewServiceTest(t, nil)
	var auths atomic.Int32
	st.Handler.(*TestHandler).GetAuthCredentialsFunc = func(context.Context, *rpc.SIPCall) (AuthInfo, error) {
		if auths.Add(1) == 1 {
			return AuthInfo{Result: AuthAccept}, nil
		}
		return AuthInfo{Result: AuthNotFound}, nil
	}
	call, _ := st.CreateInboundCall(t)

	outside := *call
	outside.remoteTag = ""
	outside.localCseq = 1
	req, _, err := outside.Invite(call.localSDP)
	require.NoError(t, err)
	resp := st.TestUA.TransactionRequest(t, req, true)
	require.Equal(t, sip.StatusNotFound, resp.StatusCode)

	reinvite, _, err := call.Invite(call.localSDP)
	require.NoError(t, err)
	resp = st.TestUA.TransactionRequest(t, reinvite, true)
	require.Equal(t, sip.StatusOK, resp.StatusCode)
}

// sipgo ends the server transaction with the handler, so when the 200 to a
// re-INVITE is lost, the peer's retransmission is processed again.
func TestOutboundReinviteRetransmission(t *testing.T) {
	st := NewServiceTest(t, nil)
	call, _, _ := st.CreateOutboundCall(t)
	req, _, err := call.Invite(call.localSDP)
	require.NoError(t, err)
	first := st.TestUA.TransactionRequest(t, req, false)
	require.Equal(t, sip.StatusOK, first.StatusCode)

	again := st.TestUA.TransactionRequest(t, req, false)
	require.Equal(t, sip.StatusOK, again.StatusCode)
	require.Equal(t, first.Body(), again.Body())
}
