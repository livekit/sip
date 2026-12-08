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
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"math/rand"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/go-logr/logr"
	"github.com/icholy/digest"
	"github.com/stretchr/testify/require"

	"github.com/livekit/media-sdk/sdp"
	"github.com/livekit/mediatransportutil/pkg/rtcconfig"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
	"github.com/livekit/protocol/rpc"
	"github.com/livekit/sipgo"
	"github.com/livekit/sipgo/sip"

	"github.com/livekit/sip/pkg/config"
	"github.com/livekit/sip/pkg/stats"
)

type captureSink struct {
	mu    *sync.Mutex
	lines *[]string
	kv    []any
}

func (s captureSink) Init(logr.RuntimeInfo)                  {}
func (s captureSink) Enabled(int) bool                       { return true }
func (s captureSink) Info(_ int, msg string, kv ...any)      { s.record(msg, kv) }
func (s captureSink) Error(err error, msg string, kv ...any) { s.record(msg, append(kv, "error", err)) }
func (s captureSink) WithName(string) logr.LogSink           { return s }
func (s captureSink) WithValues(kv ...any) logr.LogSink {
	return captureSink{mu: s.mu, lines: s.lines, kv: append(slices.Clone(s.kv), kv...)}
}
func (s captureSink) record(msg string, kv []any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	*s.lines = append(*s.lines, fmt.Sprintln(msg, s.kv, kv))
}

func TestInviteLogsNoCredentialsOrNumbers(t *testing.T) {
	const (
		fromNumber = "+15551234567"
		toNumber   = "+15559876543"
		username   = "trunkuser"
		password   = "trunkpass"
	)
	var (
		mu    sync.Mutex
		lines []string
	)
	log := logger.LogRLogger(logr.New(captureSink{mu: &mu, lines: &lines}))

	sipPort := rand.Intn(testPortSIPMax-testPortSIPMin) + testPortSIPMin
	localIP, err := config.GetLocalIP()
	require.NoError(t, err)
	addr := fmt.Sprintf("%s:%d", localIP, sipPort)

	mon, err := stats.NewMonitor(&config.Config{MaxCpuUtilization: 0.9})
	require.NoError(t, err)
	conf := &config.Config{
		SIPPort:       sipPort,
		SIPPortListen: sipPort,
		RTPPort:       rtcconfig.PortRange{Start: testPortRTPMin, End: testPortRTPMax},
	}
	manager, err := NewCallManager("", conf, log, mon, newTestNonces(t), func(string, *rpc.SIPCallObservability, *livekit.SIPCallInfo) StateHandler {
		return NewRPCStateHandler(nil)
	})
	require.NoError(t, err)
	s, err := NewService(conf, mon, log, manager)
	require.NoError(t, err)
	t.Cleanup(s.Stop)
	s.SetHandler(&TestHandler{
		GetAuthCredentialsFunc: func(context.Context, *rpc.SIPCall) (AuthInfo, error) {
			return AuthInfo{Result: AuthPassword, Auth: InboundAuth{Username: username, Password: password}}, nil
		},
		DispatchCallFunc: func(context.Context, *CallInfo) CallDispatch {
			return CallDispatch{Result: DispatchNoRuleReject}
		},
		OnSessionEndFunc: func(context.Context, *CallIdentifier, *CallState, string) {},
	})
	require.NoError(t, s.Start())

	ua, err := sipgo.NewUA(sipgo.WithUserAgent(fromNumber), sipgo.WithUserAgentLogger(slog.New(slog.DiscardHandler)))
	require.NoError(t, err)
	client, err := sipgo.NewClient(ua)
	require.NoError(t, err)
	offer, err := sdp.NewOfferWith(defaultCodecs, localIP, 0xB0B, sdp.EncryptionNone)
	require.NoError(t, err)
	offerData, err := offer.SDP.Marshal()
	require.NoError(t, err)

	recipient := sip.Uri{User: toNumber, Host: addr}
	invite := func(extra ...sip.Header) *sip.Response {
		req := sip.NewRequest(sip.INVITE, recipient)
		req.SetDestination(addr)
		req.SetBody(offerData)
		req.AppendHeader(sip.NewHeader("Content-Type", "application/sdp"))
		req.AppendHeader(sip.NewHeader("Call-ID", "redact@test.com"))
		for _, h := range extra {
			req.AppendHeader(h)
		}
		tx, err := client.TransactionRequest(req)
		require.NoError(t, err)
		t.Cleanup(tx.Terminate)
		require.Equal(t, sip.StatusCode(100), getResponseOrFail(t, tx).StatusCode)
		return getResponseOrFail(t, tx)
	}

	res := invite()
	require.Equal(t, sip.StatusCode(407), res.StatusCode)
	challenge, err := digest.ParseChallenge(res.GetHeader("Proxy-Authenticate").Value())
	require.NoError(t, err)
	cred, err := digest.Digest(challenge, digest.Options{Method: "INVITE", URI: recipient.String(), Username: username, Password: password})
	require.NoError(t, err)
	res = invite(sip.NewHeader("Proxy-Authorization", cred.String()))
	require.NotEqual(t, sip.StatusCode(407), res.StatusCode)

	mu.Lock()
	all := strings.Join(lines, "")
	mu.Unlock()
	require.Contains(t, all, "SIP invite authentication successful")
	require.Contains(t, all, "fromUser ***4567")
	require.Contains(t, all, "toUser ***6543")
	hash := sha256.Sum256([]byte(password))
	for _, secret := range []string{fromNumber, toNumber, username, password, hex.EncodeToString(hash[:8]), cred.Response} {
		require.NotContains(t, all, secret)
	}
}

func TestRedactSDP(t *testing.T) {
	out := redactSDP([]byte("p=+14155551234\r\n" +
		"m=audio 40000 RTP/SAVP 0\r\n" +
		"a=crypto:1 AES_CM_128_HMAC_SHA1_80 inline:PS1uQCVeeCFCanVmcjkpPywjNWhcYD0mXXtxaVBR|2^20|1:32\r\n" +
		"a=ice-pwd:secretsecretsecret\r\n"))
	require.Equal(t, "p=***\r\n"+
		"m=audio 40000 RTP/SAVP 0\r\n"+
		"a=crypto:1 AES_CM_128_HMAC_SHA1_80 inline:***\r\n"+
		"a=ice-pwd:***\r\n", out)
}
