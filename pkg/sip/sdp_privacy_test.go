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
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"

	"github.com/livekit/media-sdk/sdp"
	"github.com/livekit/mediatransportutil/pkg/rtcconfig"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
	"github.com/livekit/protocol/rpc"
	"github.com/livekit/psrpc"
	"github.com/livekit/sip/pkg/stats"
	"github.com/livekit/sipgo/sip"
)

type lockedLogBuffer struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (b *lockedLogBuffer) Logger() logger.Logger {
	return logger.LogRLogger(funcr.New(func(prefix, args string) {
		b.mu.Lock()
		defer b.mu.Unlock()
		if prefix != "" {
			b.buf.WriteString(prefix)
			b.buf.WriteByte(' ')
		}
		b.buf.WriteString(args)
		b.buf.WriteByte('\n')
	}, funcr.Options{}))
}

func (b *lockedLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type capturingStateHandler struct {
	mu    sync.Mutex
	infos []*livekit.SIPCallInfo
}

func (h *capturingStateHandler) HandleUpdate(info *livekit.SIPCallInfo) {
	if info == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.infos = append(h.infos, proto.Clone(info).(*livekit.SIPCallInfo))
}

func (h *capturingStateHandler) HandleTransfer(*livekit.SIPTransferInfo) {}

func (h *capturingStateHandler) HandleCallContextRecorded(info *livekit.SIPCallInfo) {
	h.HandleUpdate(info)
}

func (h *capturingStateHandler) lastError() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	for i := len(h.infos) - 1; i >= 0; i-- {
		if h.infos[i].GetError() != "" {
			return h.infos[i].GetError()
		}
	}
	return ""
}

func TestSDPErrorSanitizesRealParseFailures(t *testing.T) {
	const (
		synthBadKey   = "SYNTH!KEY!MARKER"
		synthValidKey = "QUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUE="
		synthBadLife  = "2^badlife"
		synthBadAddr  = "bad-host.invalid"
		synthBadBW    = "SYNTHBW=MARKER"
	)

	cases := []struct {
		name      string
		sdp       string
		wantMsg   string
		forbidden []string
	}{
		{
			name: "malformed crypto key",
			sdp: "v=0\r\n" +
				"o=- 1 1 IN IP4 192.0.2.1\r\n" +
				"s=-\r\n" +
				"c=IN IP4 192.0.2.1\r\n" +
				"t=0 0\r\n" +
				"m=audio 4000 RTP/SAVP 0\r\n" +
				"a=rtpmap:0 PCMU/8000\r\n" +
				"a=crypto:1 AES_CM_128_HMAC_SHA1_80 inline:" + synthBadKey + "\r\n",
			wantMsg:   "invalid SDP crypto attribute",
			forbidden: []string{synthBadKey, "AES_CM_128_HMAC_SHA1_80"},
		},
		{
			name: "malformed crypto lifetime",
			sdp: "v=0\r\n" +
				"o=- 1 1 IN IP4 192.0.2.1\r\n" +
				"s=-\r\n" +
				"c=IN IP4 192.0.2.1\r\n" +
				"t=0 0\r\n" +
				"m=audio 4000 RTP/SAVP 0\r\n" +
				"a=rtpmap:0 PCMU/8000\r\n" +
				"a=crypto:1 AES_CM_128_HMAC_SHA1_80 inline:" + synthValidKey + "|" + synthBadLife + "\r\n",
			wantMsg:   "invalid SDP crypto attribute",
			forbidden: []string{synthValidKey, synthBadLife, "AES_CM_128_HMAC_SHA1_80"},
		},
		{
			name: "malformed media address",
			sdp: "v=0\r\n" +
				"o=- 1 1 IN IP4 192.0.2.1\r\n" +
				"s=-\r\n" +
				"c=IN IP4 " + synthBadAddr + "\r\n" +
				"t=0 0\r\n" +
				"m=audio 4000 RTP/AVP 0\r\n" +
				"a=rtpmap:0 PCMU/8000\r\n",
			wantMsg:   "invalid SDP media address",
			forbidden: []string{synthBadAddr},
		},
		{
			name: "malformed media address containing crypto keyword",
			sdp: "v=0\r\n" +
				"o=- 1 1 IN IP4 192.0.2.1\r\n" +
				"s=-\r\n" +
				"c=IN IP4 mki.example.invalid\r\n" +
				"t=0 0\r\n" +
				"m=audio 4000 RTP/AVP 0\r\n" +
				"a=rtpmap:0 PCMU/8000\r\n",
			wantMsg:   "invalid SDP media address",
			forbidden: []string{"mki.example.invalid"},
		},
		{
			name: "malformed bandwidth syntax",
			sdp: "v=0\r\n" +
				"o=- 1 1 IN IP4 192.0.2.1\r\n" +
				"s=-\r\n" +
				"c=IN IP4 192.0.2.1\r\n" +
				"b=" + synthBadBW + "\r\n" +
				"t=0 0\r\n" +
				"m=audio 4000 RTP/AVP 0\r\n" +
				"a=rtpmap:0 PCMU/8000\r\n",
			wantMsg:   "invalid SDP syntax",
			forbidden: []string{synthBadBW},
		},
		{
			name:      "unexpected leading attribute syntax error",
			sdp:       "a=x-synth:" + synthBadBW + "\r\n",
			wantMsg:   "invalid SDP syntax",
			forbidden: []string{synthBadBW},
		},
	}

	for _, tc := range cases {
		t.Run("offer/"+tc.name, func(t *testing.T) {
			mp, err := NewMediaPort(logger.NewTestLogger(t), nil, &MediaOptions{
				IP:         netip.MustParseAddr("127.0.0.1"),
				Ports:      rtcconfig.PortRange{Start: 0, End: 0},
				Codecs:     defaultCodecs,
				Encryption: sdp.EncryptionAllow,
			}, RoomSampleRate)
			require.NoError(t, err)
			defer mp.Close()

			_, err = mp.GenerateAnswer([]byte(tc.sdp))
			require.Error(t, err)

			var sdpErr SDPError
			require.True(t, errors.As(err, &sdpErr))
			require.Equal(t, tc.wantMsg, err.Error())
			require.Equal(t, codes.FailedPrecondition, sdpErr.GRPCStatus().Code())
			require.Equal(t, tc.wantMsg, sdpErr.GRPCStatus().Message())
			require.Nil(t, errors.Unwrap(sdpErr))

			classified := classifyInviteError(err)
			require.Equal(t, callRejected, classified.Status)
			require.Equal(t, stats.ClientError("sdp-error"), classified.Term)
			require.Equal(t, livekit.DisconnectReason_USER_REJECTED, classified.Reason)
			require.NotNil(t, classified.Report)
			require.Equal(t, tc.wantMsg, classified.Report.Error())
			require.Equal(t, tc.wantMsg, classified.returnErr.Error())

			for _, raw := range tc.forbidden {
				require.NotContains(t, err.Error(), raw)
				require.NotContains(t, sdpErr.GRPCStatus().Message(), raw)
				require.NotContains(t, classified.Report.Error(), raw)
				require.NotContains(t, classified.returnErr.Error(), raw)
			}
		})

		t.Run("answer/"+tc.name, func(t *testing.T) {
			mp, err := NewMediaPort(logger.NewTestLogger(t), nil, &MediaOptions{
				IP:         netip.MustParseAddr("127.0.0.1"),
				Ports:      rtcconfig.PortRange{Start: 0, End: 0},
				Codecs:     defaultCodecs,
				Encryption: sdp.EncryptionAllow,
			}, RoomSampleRate)
			require.NoError(t, err)
			defer mp.Close()

			_, err = mp.GenerateOffer()
			require.NoError(t, err)

			err = mp.ProcessAnswer([]byte(tc.sdp))
			require.Error(t, err)

			var sdpErr SDPError
			require.True(t, errors.As(err, &sdpErr))
			require.Equal(t, tc.wantMsg, err.Error())
			require.Equal(t, tc.wantMsg, sdpErr.GRPCStatus().Message())
			require.Nil(t, errors.Unwrap(sdpErr))

			for _, raw := range tc.forbidden {
				require.NotContains(t, err.Error(), raw)
				require.NotContains(t, sdpErr.GRPCStatus().Message(), raw)
			}
		})
	}

	t.Run("preserves sentinel classification", func(t *testing.T) {
		for _, tc := range []struct {
			sentinel error
			wantTerm stats.Termination
		}{
			{sdp.ErrNoCommonMedia, stats.ClientError("no-common-codec")},
			{sdp.ErrNoCommonCrypto, stats.ClientError("encryption-required")},
		} {
			err := SDPError{Err: tc.sentinel}
			require.ErrorIs(t, err, tc.sentinel)
			require.Equal(t, tc.sentinel.Error(), err.Error())
			classified := classifyInviteError(err)
			require.Equal(t, tc.wantTerm, classified.Term)
			require.ErrorIs(t, classified.returnErr, tc.sentinel)
			code, ok := psrpc.GetErrorCode(classified.returnErr)
			require.True(t, ok)
			require.Equal(t, psrpc.FailedPrecondition, code)
		}
	})
}

func TestOutboundInvalidSDPReportingOmitsRawAttributes(t *testing.T) {
	const (
		synthBadKey  = "SYNTH!KEY!MARKER"
		synthBadAttr = "SYNTH-ATTR-MARKER"
	)

	badSDP := "v=0\r\n" +
		"o=- 1 1 IN IP4 192.0.2.1\r\n" +
		"s=-\r\n" +
		"c=IN IP4 192.0.2.1\r\n" +
		"t=0 0\r\n" +
		"m=audio 4000 RTP/SAVP 0\r\n" +
		"a=rtpmap:0 PCMU/8000\r\n" +
		"a=crypto:1 AES_CM_128_HMAC_SHA1_80 inline:" + synthBadKey + "\r\n" +
		"a=x-synth:" + synthBadAttr + "\r\n"

	var logs lockedLogBuffer
	stateHandler := &capturingStateHandler{}
	h := NewTestSIP(t, TestSIPConfig{
		GetIOClient: func(string, *rpc.SIPCallObservability, *livekit.SIPCallInfo) StateHandler {
			return stateHandler
		},
	})
	h.manager.log = logs.Logger()

	req := MinimalCreateSIPParticipantRequest()
	req.WaitUntilAnswered = true
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	errCh := make(chan error, 1)
	go func() {
		_, err := h.manager.CreateSIPParticipant(ctx, req)
		errCh <- err
	}()

	tr := h.WaitTransaction(t, 2*time.Second, req.SipCallId, "")
	require.Equal(t, sip.INVITE, tr.req.Method)

	resp := sip.NewSDPResponseFromRequest(tr.req, []byte(badSDP))
	require.NoError(t, tr.transaction.SendResponse(resp))
	answerBYE(t, h, 2*time.Second, req.SipCallId)

	var rpcErr error
	select {
	case rpcErr = <-errCh:
	case <-time.After(5 * time.Second):
		t.Fatal("CreateSIPParticipant did not return after invalid SDP answer")
	}

	require.Error(t, rpcErr)
	code, ok := psrpc.GetErrorCode(rpcErr)
	require.True(t, ok)
	require.Equal(t, psrpc.FailedPrecondition, code)
	require.Equal(t, "invalid SDP crypto attribute", rpcErr.Error())
	require.NotContains(t, rpcErr.Error(), synthBadKey)
	require.NotContains(t, rpcErr.Error(), synthBadAttr)

	callErr := stateHandler.lastError()
	require.Equal(t, "invalid SDP crypto attribute", callErr)
	require.NotContains(t, callErr, synthBadKey)
	require.NotContains(t, callErr, synthBadAttr)

	logged := logs.String()
	require.NotContains(t, logged, synthBadKey)
	require.NotContains(t, logged, synthBadAttr)
}

func TestInboundInvalidSDPReportingOmitsRawAttributes(t *testing.T) {
	const (
		synthBadKey  = "SYNTH!KEY!MARKER"
		synthBadAttr = "SYNTH-ATTR-MARKER"
	)

	badSDP := "v=0\r\n" +
		"o=- 1 1 IN IP4 192.0.2.1\r\n" +
		"s=-\r\n" +
		"c=IN IP4 192.0.2.1\r\n" +
		"t=0 0\r\n" +
		"m=audio 4000 RTP/SAVP 0\r\n" +
		"a=rtpmap:0 PCMU/8000\r\n" +
		"a=crypto:1 AES_CM_128_HMAC_SHA1_80 inline:" + synthBadKey + "\r\n" +
		"a=x-synth:" + synthBadAttr + "\r\n"

	t.Run("initial invite", func(t *testing.T) {
		var logs lockedLogBuffer
		stateHandler := &capturingStateHandler{}
		h := NewTestSIP(t, TestSIPConfig{
			GetIOClient: func(string, *rpc.SIPCallObservability, *livekit.SIPCallInfo) StateHandler {
				return stateHandler
			},
			Handler: TestHandler{
				GetAuthCredentialsFunc: func(context.Context, *rpc.SIPCall) (AuthInfo, error) {
					return AuthInfo{Result: AuthAccept, TrunkID: "synthetic-trunk"}, nil
				},
				DispatchCallFunc: func(context.Context, *CallInfo) CallDispatch {
					return CallDispatch{
						Result: DispatchAccept,
						Room:   RoomConfig{RoomName: "synthetic-room"},
					}
				},
			},
		})
		h.manager.log = logs.Logger()
		h.manager.conf.SIPRingingInterval = time.Second

		req := sip.NewRequest(sip.INVITE, sip.Uri{User: "callee", Host: "127.0.0.1", Port: 5060})
		req.SetSource("192.0.2.10:5060")
		req.SetDestination("127.0.0.1:5060")
		req.SetTransport("UDP")
		req.AppendHeader(&sip.ViaHeader{
			ProtocolName:    "SIP",
			ProtocolVersion: "2.0",
			Transport:       "UDP",
			Host:            "192.0.2.10",
			Port:            5060,
			Params:          sip.HeaderParams{{K: "branch", V: sip.GenerateBranch()}},
		})
		req.AppendHeader(&sip.FromHeader{
			Address: sip.Uri{User: "caller", Host: "192.0.2.10"},
			Params:  sip.HeaderParams{{K: "tag", V: "synth-from-tag"}},
		})
		req.AppendHeader(&sip.ToHeader{
			Address: sip.Uri{User: "callee", Host: "127.0.0.1"},
		})
		callID := sip.CallIDHeader("synth-inbound-invalid-sdp-call")
		req.AppendHeader(&callID)
		req.AppendHeader(&sip.CSeqHeader{SeqNo: 1, MethodName: sip.INVITE})
		req.AppendHeader(&sip.ContactHeader{Address: sip.Uri{User: "caller", Host: "192.0.2.10", Port: 5060}})
		ct := sip.ContentTypeHeader(contentTypeSDP)
		req.AppendHeader(&ct)
		req.SetBody([]byte(badSDP))

		tx := &testSIPServerTransaction{
			log:       logger.NewTestLogger(t),
			req:       req,
			responses: make(chan *sip.Response, 8),
			acks:      make(chan *sip.Request, 4),
			cancels:   make(chan *sip.Request, 4),
			done:      make(chan struct{}),
		}
		err := h.manager.processInvite(req, tx)
		require.Error(t, err)
		require.Equal(t, "invalid SDP crypto attribute", err.Error())

		callErr := stateHandler.lastError()
		require.Equal(t, "invalid SDP crypto attribute", callErr)
		require.NotContains(t, callErr, synthBadKey)
		require.NotContains(t, callErr, synthBadAttr)

		logged := logs.String()
		require.Contains(t, logged, "Cannot start media")
		require.Contains(t, logged, "invalid SDP crypto attribute")
		require.NotContains(t, logged, synthBadKey)
		require.NotContains(t, logged, synthBadAttr)
	})

	t.Run("reinvite", func(t *testing.T) {
		mp, err := NewMediaPort(logger.NewTestLogger(t), nil, &MediaOptions{
			IP:         netip.MustParseAddr("127.0.0.1"),
			Ports:      rtcconfig.PortRange{Start: 0, End: 0},
			Codecs:     defaultCodecs,
			Encryption: sdp.EncryptionAllow,
		}, RoomSampleRate)
		require.NoError(t, err)
		defer mp.Close()

		_, parseErr := mp.GenerateAnswer([]byte(badSDP))
		require.Error(t, parseErr)

		var logs lockedLogBuffer
		(&sipInbound{}).RejectReinvite(logs.Logger(), "failed to update call SDP", parseErr)

		logged := logs.String()
		require.Contains(t, logged, "invalid SDP crypto attribute")
		require.NotContains(t, logged, synthBadKey)
		require.NotContains(t, logged, synthBadAttr)
	})
}

func TestOutboundAuthChallengeLogOmitsResponseBody(t *testing.T) {
	const synthAuthBody = "SYNTHETIC-AUTH-RESPONSE-BODY-MARKER"

	var logs lockedLogBuffer
	h := NewTestSIP(t, TestSIPConfig{})
	h.manager.log = logs.Logger()

	req := MinimalCreateSIPParticipantRequest()
	req.WaitUntilAnswered = true
	req.Username = "synthetic-user"
	req.Password = "synthetic-password"

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	errCh := make(chan error, 1)
	go func() {
		_, err := h.manager.CreateSIPParticipant(ctx, req)
		errCh <- err
	}()

	tr := h.WaitTransaction(t, 2*time.Second, req.SipCallId, "")
	require.Equal(t, sip.INVITE, tr.req.Method)

	resp := sip.NewResponseFromRequest(tr.req, sip.StatusProxyAuthRequired, "Proxy Authentication Required", []byte(synthAuthBody))
	require.NoError(t, tr.transaction.SendResponse(resp))

	select {
	case err := <-errCh:
		require.ErrorIs(t, err, ErrAuthNoHeader)
	case <-time.After(5 * time.Second):
		t.Fatal("CreateSIPParticipant did not return after auth challenge without header")
	}

	logged := logs.String()
	require.Contains(t, logged, "auth requested")
	require.NotContains(t, logged, synthAuthBody)
}

func TestRedactSDPRedactsMalformedInlineKeys(t *testing.T) {
	const synthBadKey = "SYNTH!KEY!MARKER"
	raw := []byte("v=0\r\na=crypto:1 AES_CM_128_HMAC_SHA1_80 inline:" + synthBadKey + "|2^20\r\n")

	redacted := redactSDP(raw)
	require.Contains(t, redacted, "inline:REDACTED|2^20")
	require.NotContains(t, redacted, synthBadKey)

	nonSDPErr := errors.New(`cannot parse crypto key "inline:` + synthBadKey + `|2^20": illegal base64 data`)
	redactedErr := redactErr(nonSDPErr)
	require.Contains(t, redactedErr.Error(), `inline:REDACTED|2^20`)
	require.NotContains(t, redactedErr.Error(), synthBadKey)
}
