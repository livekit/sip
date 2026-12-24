package sip

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/livekit/media-sdk/sdp"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/psrpc"
	"github.com/livekit/sipgo/sip"
	"github.com/livekit/sipgo/transaction"
	"github.com/livekit/sipgo/transport"

	"github.com/livekit/sip/pkg/stats"
)

func TestClassifyInviteError(t *testing.T) {
	sipStatusErr := func(code int) error {
		return fmt.Errorf("INVITE failed: %w", &livekit.SIPStatus{
			Code:   livekit.SIPStatusCode(code),
			Status: "test",
		})
	}
	sipStatusBodyErr := func(code int, body string) error {
		return fmt.Errorf("unexpected status from INVITE response: %w", &livekit.SIPStatus{
			Code:   livekit.SIPStatusCode(code),
			Status: body,
		})
	}

	cases := []struct {
		name       string
		err        error
		wantStatus CallStatus
		wantTerm   stats.Termination
		wantReason livekit.DisconnectReason
		wantReport bool // true if reportErr should be non-nil
	}{
		// Specific SIP status codes
		{"401 Unauthorized", sipStatusErr(401), callRejected, stats.ClientError("auth-required"), livekit.DisconnectReason_USER_REJECTED, false},
		{"403 Forbidden", sipStatusErr(403), callRejected, stats.ClientError("forbidden"), livekit.DisconnectReason_USER_REJECTED, false},
		{"404 Not Found", sipStatusErr(404), callUnavailable, stats.ClientError("not-found"), livekit.DisconnectReason_USER_UNAVAILABLE, false},
		{"407 Proxy Authentication Required", sipStatusErr(407), callRejected, stats.ClientError("auth-required"), livekit.DisconnectReason_USER_REJECTED, false},
		{"408 Request Timeout", sipStatusErr(408), callUnavailable, stats.ClientError("request-timeout"), livekit.DisconnectReason_USER_UNAVAILABLE, false},
		{"480 Temporarily Unavailable", sipStatusErr(480), callUnavailable, stats.ClientError("unavailable"), livekit.DisconnectReason_USER_UNAVAILABLE, false},
		{"486 Busy Here", sipStatusErr(486), callRejected, stats.ClientError("busy"), livekit.DisconnectReason_USER_REJECTED, false},
		{"488 Not Acceptable Here", sipStatusErr(488), callRejected, stats.ClientError("not-acceptable"), livekit.DisconnectReason_USER_REJECTED, false},

		// 4xx catch-all
		{"410 Gone (4xx catch-all)", sipStatusErr(410), callRejected, stats.ClientError("client-error-410"), livekit.DisconnectReason_USER_UNAVAILABLE, false},
		{"487 Request Terminated (4xx catch-all)", sipStatusErr(487), callRejected, stats.ClientError("client-error-487"), livekit.DisconnectReason_USER_UNAVAILABLE, false},

		// 5xx upstream server error
		{"500 Server Internal Error", sipStatusErr(500), callDropped, stats.UpstreamError("upstream-server-error-500"), livekit.DisconnectReason_SIP_TRUNK_FAILURE, true},
		{"503 Service Unavailable", sipStatusErr(503), callDropped, stats.UpstreamError("upstream-server-error-503"), livekit.DisconnectReason_SIP_TRUNK_FAILURE, true},

		// 5xx with a trunk rate-limit body: customer-side, reclassified as client_error
		{"500 Trunk CPS limit exceeded", sipStatusBodyErr(500, "Trunk CPS limit exceeded. Region: us1"), callRejected, stats.ClientError("cps-limit-exceeded"), livekit.DisconnectReason_SIP_TRUNK_FAILURE, true},
		{"500 Trunk concurrent call limit exceeded", sipStatusBodyErr(500, "Trunk concurrent call limit exceeded. Region: us1"), callRejected, stats.ClientError("concurrent-limit-exceeded"), livekit.DisconnectReason_SIP_TRUNK_FAILURE, true},
		{"503 Trunk CPS limit exceeded", sipStatusBodyErr(503, "Trunk CPS limit exceeded. Region: us1"), callRejected, stats.ClientError("cps-limit-exceeded"), livekit.DisconnectReason_SIP_TRUNK_FAILURE, true},
		{"500 generic body is not a rate limit", sipStatusBodyErr(500, "Service Unavailable"), callDropped, stats.UpstreamError("upstream-server-error-500"), livekit.DisconnectReason_SIP_TRUNK_FAILURE, true},

		// 6xx global decline
		{"600 Busy Everywhere", sipStatusErr(600), callRejected, stats.ClientError("global-decline-600"), livekit.DisconnectReason_USER_REJECTED, false},
		{"603 Decline", sipStatusErr(603), callRejected, stats.ClientError("global-decline-603"), livekit.DisconnectReason_USER_REJECTED, false},

		// Carrier permanent block (Twilio 32203) — distinct from a normal 603 decline
		{"Twilio 32203 carrier block", carrierBlockedError{status: &livekit.SIPStatus{Code: 603, Status: "Decline"}, provider: "twilio", providerCode: 32203}, callRejected, stats.ClientError("carrier-blocked"), livekit.DisconnectReason_USER_REJECTED, true},
		{"Twilio 32203 carrier block (wrapped)", fmt.Errorf("INVITE blocked by carrier: %w", carrierBlockedError{status: &livekit.SIPStatus{Code: 603, Status: "Decline"}, provider: "twilio", providerCode: 32203}), callRejected, stats.ClientError("carrier-blocked"), livekit.DisconnectReason_USER_REJECTED, true},

		// SDP errors
		{"SDP no common media", SDPError{Err: sdp.ErrNoCommonMedia}, callRejected, stats.ClientError("no-common-codec"), livekit.DisconnectReason_USER_REJECTED, true},
		{"SDP no common crypto", SDPError{Err: sdp.ErrNoCommonCrypto}, callRejected, stats.ClientError("encryption-required"), livekit.DisconnectReason_USER_REJECTED, true},
		{"SDP other", SDPError{Err: errors.New("bad sdp")}, callRejected, stats.ClientError("sdp-error"), livekit.DisconnectReason_USER_REJECTED, true},

		// Sentinel-based errors
		{"SIP request timeout (no answer)", psrpc.NewError(psrpc.Canceled, ErrSIPRequestTimeout), callUnavailable, stats.ClientError("no-answer"), livekit.DisconnectReason_USER_UNAVAILABLE, false},
		{"SIP transaction timeout (silent, cnt=0)", psrpc.NewError(psrpc.Canceled, transactionTimeoutError{responses: 0}), callUnavailable, stats.Indeterminate("upstream-no-response"), livekit.DisconnectReason_SIP_TRUNK_FAILURE, true},
		{"SIP transaction timeout (no final, cnt>0)", psrpc.NewError(psrpc.Canceled, transactionTimeoutError{responses: 2}), callUnavailable, stats.ClientError("no-final-response"), livekit.DisconnectReason_SIP_TRUNK_FAILURE, true},
		{"Auth max retry", psrpc.NewError(psrpc.FailedPrecondition, ErrAuthMaxRetry), callRejected, stats.ClientError("auth-failed"), livekit.DisconnectReason_USER_REJECTED, true},
		{"Auth missing creds", psrpc.NewError(psrpc.FailedPrecondition, ErrAuthMissingCreds), callRejected, stats.ClientError("auth-failed"), livekit.DisconnectReason_USER_REJECTED, true},
		{"Auth no header", psrpc.NewError(psrpc.FailedPrecondition, ErrAuthNoHeader), callRejected, stats.ClientError("auth-failed"), livekit.DisconnectReason_USER_REJECTED, true},

		// Context cancellation / deadline
		{"context.DeadlineExceeded", context.DeadlineExceeded, callDropped, stats.ServerError("deadline-exceeded"), livekit.DisconnectReason_UNKNOWN_REASON, true},
		{"context.Canceled", context.Canceled, callRejected, stats.ClientError("canceled"), livekit.DisconnectReason_USER_UNAVAILABLE, false},

		// Net errors
		{"DNS no such host", &net.DNSError{Err: "no such host", Name: "voip.example.com", IsNotFound: true}, callDropped, stats.ClientError("dns-resolution"), livekit.DisconnectReason_SIP_TRUNK_FAILURE, true},
		{"AddrError missing port", &net.AddrError{Err: "missing port", Addr: "voip.example.com"}, callDropped, stats.ClientError("address-error"), livekit.DisconnectReason_SIP_TRUNK_FAILURE, true},
		{"OpError dial refused", &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}, callDropped, stats.ServerError("network-error"), livekit.DisconnectReason_SIP_TRUNK_FAILURE, true},

		// Request filter
		{"Destination refused", fmt.Errorf("%w: %w", transport.ErrDestinationRefused, errPrivateDestination), callRejected, stats.ClientError("destination-refused"), livekit.DisconnectReason_SIP_TRUNK_FAILURE, true},

		// Unknown — conservative default
		{"Unknown error", errors.New("something broke"), callDropped, stats.ServerError("invite-failed"), livekit.DisconnectReason_UNKNOWN_REASON, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := classifyInviteError(tc.err)
			require.Equal(t, tc.wantStatus, res.Status, "status")
			require.Equal(t, tc.wantTerm, res.Term, "termination")
			require.Equal(t, tc.wantReason, res.Reason, "disconnect reason")
			if tc.wantReport {
				require.NotNil(t, res.Report, "reportErr expected non-nil")
			} else {
				require.Nil(t, res.Report, "reportErr expected nil")
			}
		})
	}
}

func TestClassifyInviteError_SDPGRPCStatus(t *testing.T) {
	in := SDPError{Err: sdp.ErrNoCommonMedia}
	res := classifyInviteError(in)
	require.True(t, errors.Is(res.returnErr, sdp.ErrNoCommonMedia))
	code, ok := psrpc.GetErrorCode(res.returnErr)
	require.True(t, ok)
	require.Equal(t, psrpc.FailedPrecondition, code)
}

func TestParseLeadingProviderCode(t *testing.T) {
	cases := []struct {
		in   string
		want int
	}{
		{"32203 Call blocked as potential fraud", 32203},
		{"32203", 32203},
		{"  32203  ", 32203},
		{"Decline", 0},
		{"", 0},
		{"blocked 32203", 0}, // code must lead
	}
	for _, tc := range cases {
		require.Equal(t, tc.want, parseLeadingProviderCode(tc.in), tc.in)
	}
}

func TestCarrierBlockFromResponse(t *testing.T) {
	st := &livekit.SIPStatus{Code: 603, Status: "Decline"}

	// No provider header -> not a carrier block.
	resp := sip.NewResponse(603, "Decline")
	require.Nil(t, carrierBlockFromResponse(resp, st))

	// Twilio permanent-block code -> carrierBlockedError that classifies distinctly.
	resp = sip.NewResponse(603, "Decline")
	resp.AppendHeader(sip.NewHeader("X-Twilio-Error", "32203 Call blocked as potential fraud"))
	err := carrierBlockFromResponse(resp, st)
	require.NotNil(t, err)
	res := classifyInviteError(fmt.Errorf("INVITE blocked by carrier: %w", err))
	require.Equal(t, callRejected, res.Status)
	require.Equal(t, stats.ClientError("carrier-blocked"), res.Term)
	require.Equal(t, livekit.DisconnectReason_USER_REJECTED, res.Reason)
	// The SIPStatus is preserved for CallStatusCode / RPC boundary mapping.
	var sipStatus *livekit.SIPStatus
	require.True(t, errors.As(err, &sipStatus))
	require.Equal(t, livekit.SIPStatusCode(603), sipStatus.Code)

	// A non-block Twilio error code -> not suppressed here.
	resp = sip.NewResponse(486, "Busy Here")
	resp.AppendHeader(sip.NewHeader("X-Twilio-Error", "13224 Invalid phone number"))
	require.Nil(t, carrierBlockFromResponse(resp, st))
}

func TestSIPStatusFromResponse(t *testing.T) {
	// No body or provider header -> reason phrase.
	st := sipStatusFromResponse(sip.NewResponse(403, "Forbidden"))
	require.Equal(t, livekit.SIPStatusCode(403), st.Code)
	require.Equal(t, "Forbidden", st.Status)

	// X-Twilio-Error replaces the generic reason on any final status, e.g. a 403
	// for bad trunk credentials.
	resp := sip.NewResponse(403, "Forbidden")
	resp.AppendHeader(sip.NewHeader("X-Twilio-Error", "32202 Authentication failure - bad user credentials"))
	st = sipStatusFromResponse(resp)
	require.Equal(t, livekit.SIPStatusCode(403), st.Code)
	require.Equal(t, "32202 Authentication failure - bad user credentials", st.Status)
	res := classifyInviteError(fmt.Errorf("unexpected status from INVITE response: %w", st))
	require.Equal(t, stats.ClientError("forbidden"), res.Term)

	// The body is ignored, with or without the header.
	resp = sip.NewResponse(503, "Service Unavailable")
	resp.SetBody([]byte("some carrier body"))
	st = sipStatusFromResponse(resp)
	require.Equal(t, "Service Unavailable", st.Status)
	resp.AppendHeader(sip.NewHeader("X-Twilio-Error", "32011 Error forwarding call"))
	st = sipStatusFromResponse(resp)
	require.Equal(t, "32011 Error forwarding call", st.Status)

	// A 5xx reason phrase reaches the CPS matching.
	resp = sip.NewResponse(503, "CPS limit exceeded")
	resp.SetBody([]byte("some carrier body"))
	st = sipStatusFromResponse(resp)
	require.Equal(t, "CPS limit exceeded", st.Status)
	res = classifyInviteError(fmt.Errorf("unexpected status from INVITE response: %w", st))
	require.Equal(t, stats.ClientError("cps-limit-exceeded"), res.Term)
}

func TestSIPStatusFromResponseReason(t *testing.T) {
	// A carrier that answers every failure with 480 carries the cause in Reason.
	resp := sip.NewResponse(480, "Temporarily Unavailable")
	resp.AppendHeader(sip.NewHeader("Reason", `Q.850;cause=18;text="NO_USER_RESPONSE"`))
	st := sipStatusFromResponse(resp)
	require.Equal(t, livekit.SIPStatusCode(480), st.Code)
	require.Equal(t, `Temporarily Unavailable [Reason: Q.850;cause=18;text="NO_USER_RESPONSE"]`, st.Status)
	res := classifyInviteError(fmt.Errorf("unexpected status from INVITE response: %w", st))
	require.Equal(t, stats.ClientError("unavailable"), res.Term)

	// Several Reason headers are kept in the order received.
	resp = sip.NewResponse(480, "Temporarily Unavailable")
	resp.AppendHeader(sip.NewHeader("Reason", "SIP;cause=480"))
	resp.AppendHeader(sip.NewHeader("reason", "Q.850;cause=1"))
	st = sipStatusFromResponse(resp)
	require.Equal(t, "Temporarily Unavailable [Reason: SIP;cause=480, Q.850;cause=1]", st.Status)

	// X-Twilio-Error still replaces the reason phrase; Reason follows it.
	resp = sip.NewResponse(404, "Not Found")
	resp.AppendHeader(sip.NewHeader("X-Twilio-Error", "13224 Invalid phone number"))
	resp.AppendHeader(sip.NewHeader("Reason", "Q.850;cause=1"))
	st = sipStatusFromResponse(resp)
	require.Equal(t, "13224 Invalid phone number [Reason: Q.850;cause=1]", st.Status)

	// An empty Reason header adds nothing.
	resp = sip.NewResponse(486, "Busy Here")
	resp.AppendHeader(sip.NewHeader("Reason", " "))
	st = sipStatusFromResponse(resp)
	require.Equal(t, "Busy Here", st.Status)

	// A text too long for the cap is dropped; the cause is never cut.
	resp = sip.NewResponse(480, "Temporarily Unavailable")
	resp.AppendHeader(sip.NewHeader("Reason", "Q.850;cause=18;text=\""+strings.Repeat("x", 500)+"\""))
	st = sipStatusFromResponse(resp)
	require.Equal(t, "Temporarily Unavailable [Reason: Q.850;cause=18]", st.Status)

	// A long first header leaves no room for a cut-off "cause=1" from the second.
	resp = sip.NewResponse(480, "Temporarily Unavailable")
	resp.AppendHeader(sip.NewHeader("Reason", "SIP;cause=480;text=\""+strings.Repeat("y", 170)+"\""))
	resp.AppendHeader(sip.NewHeader("Reason", "Q.850;cause=18;text=\"NO_USER_RESPONSE\""))
	st = sipStatusFromResponse(resp)
	reason := strings.TrimSuffix(strings.TrimPrefix(st.Status, "Temporarily Unavailable [Reason: "), "]")
	require.LessOrEqual(t, len(reason), maxReasonLen)
	require.Equal(t, "SIP;cause=480, Q.850;cause=18", reason)

	// Parameters after the text survive; a value that cannot fit at all is left out.
	require.Equal(t, "Q.850;cause=18;x=1", withoutReasonText(`Q.850;cause=18;text="a;b";x=1`))
	require.Equal(t, "Q.850;cause=18", withoutReasonText(`Q.850;cause=18;TEXT="unterminated`))
	resp = sip.NewResponse(480, "Temporarily Unavailable")
	resp.AppendHeader(sip.NewHeader("Reason", "Q.850;cause=18;"+strings.Repeat("p=1;", 60)))
	st = sipStatusFromResponse(resp)
	require.Equal(t, "Temporarily Unavailable", st.Status)

	// Several values on one header line are budgeted one by one.
	resp = sip.NewResponse(480, "Temporarily Unavailable")
	resp.AppendHeader(sip.NewHeader("Reason", `SIP;cause=480;text="Unavailable, try later", Q.850;cause=18;text="`+strings.Repeat("z", 200)+`"`))
	st = sipStatusFromResponse(resp)
	require.Equal(t, "Temporarily Unavailable [Reason: SIP;cause=480, Q.850;cause=18]", st.Status)

	// Whitespace around ";" and "=", and escaped quotes in the text.
	resp = sip.NewResponse(480, "Temporarily Unavailable")
	resp.AppendHeader(sip.NewHeader("Reason", `Q.850;cause=18; text = "`+strings.Repeat("w", 220)+`"`))
	st = sipStatusFromResponse(resp)
	require.Equal(t, "Temporarily Unavailable [Reason: Q.850;cause=18]", st.Status)
	resp = sip.NewResponse(480, "Temporarily Unavailable")
	resp.AppendHeader(sip.NewHeader("Reason", `Q.850;text="\"`+strings.Repeat("q", 220)+`\"";cause=18`))
	st = sipStatusFromResponse(resp)
	require.Equal(t, "Temporarily Unavailable [Reason: Q.850;cause=18]", st.Status)

	// The 5xx CPS matching still sees the reason phrase.
	resp = sip.NewResponse(503, "CPS limit exceeded")
	resp.AppendHeader(sip.NewHeader("Reason", "Q.850;cause=34"))
	st = sipStatusFromResponse(resp)
	res = classifyInviteError(fmt.Errorf("unexpected status from INVITE response: %w", st))
	require.Equal(t, stats.ClientError("cps-limit-exceeded"), res.Term)
}

func TestAuthError(t *testing.T) {
	resp := sip.NewResponse(407, "Proxy Authentication Required")
	resp.AppendHeader(sip.NewHeader("X-Twilio-Error", "32202 Authentication failure - bad user credentials"))
	for _, sentinel := range []error{ErrAuthMaxRetry, ErrAuthMissingCreds, ErrAuthNoHeader} {
		err := authError(sentinel, resp)
		require.ErrorIs(t, err, sentinel)
		require.Contains(t, err.Error(), "407")
		require.Contains(t, err.Error(), "32202 Authentication failure")
		code, ok := psrpc.GetErrorCode(err)
		require.True(t, ok)
		require.Equal(t, psrpc.FailedPrecondition, code)
		// Classification is unchanged: still an auth failure, not a 407 SIPStatus bucket.
		_, isStatus := errors.AsType[*livekit.SIPStatus](err)
		require.False(t, isStatus)
		res := classifyInviteError(err)
		require.Equal(t, stats.ClientError("auth-failed"), res.Term)
		require.Equal(t, livekit.DisconnectReason_USER_REJECTED, res.Reason)
	}

	// No response yet -> bare sentinel.
	err := authError(ErrAuthMaxRetry, nil)
	require.ErrorIs(t, err, ErrAuthMaxRetry)
	require.Equal(t, stats.ClientError("auth-failed"), classifyInviteError(err).Term)
}

func TestInviteFailure_AfterInvite(t *testing.T) {
	// Post-INVITE: server-side failures downgrade to a non-retryable code;
	// client/upstream errors are left as-is. Term is always preserved.
	cases := []struct {
		name      string
		in        inviteFailure
		downgrade bool
	}{
		{"network-error", classifyInviteError(&net.OpError{Op: "write", Net: "tcp", Err: errors.New("broken pipe")}), true},
		{"invite-failed", classifyInviteError(errors.New("ack write failed")), true},
		{"client busy", classifyInviteError(&livekit.SIPStatus{Code: livekit.SIPStatusCode(486), Status: "busy"}), false},
		{"upstream 503", classifyInviteError(&livekit.SIPStatus{Code: livekit.SIPStatusCode(503), Status: "unavailable"}), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := tc.in.returnErr
			out := tc.in.afterInvite()
			require.Equal(t, tc.in.Term, out.Term)
			if !tc.downgrade {
				require.Equal(t, before, out.returnErr)
				return
			}
			code, _ := psrpc.GetErrorCode(out.returnErr)
			require.Equal(t, psrpc.FailedPrecondition, code)
			require.ErrorIs(t, out.returnErr, before)
		})
	}
}

func TestClassifyInviteError_ReturnErrWrap(t *testing.T) {
	// Refined buckets that wrap returnErr with a specific psrpc code so the
	// RPC boundary reflects the originating failure mode instead of an
	// auto-wrapped Internal/500.
	cases := []struct {
		name     string
		err      error
		wantCode psrpc.ErrorCode
	}{
		{"context.DeadlineExceeded", context.DeadlineExceeded, psrpc.DeadlineExceeded},
		{"context.Canceled", context.Canceled, psrpc.Canceled},
		{"*net.DNSError", &net.DNSError{Err: "no such host", Name: "voip.example.com", IsNotFound: true}, psrpc.InvalidArgument},
		{"*net.AddrError", &net.AddrError{Err: "missing port", Addr: "voip.example.com"}, psrpc.InvalidArgument},
		{"*net.OpError", &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}, psrpc.Unavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := classifyInviteError(tc.err)
			var psErr psrpc.Error
			require.True(t, errors.As(res.returnErr, &psErr), "returnErr should be a psrpc.Error")
			require.Equal(t, tc.wantCode, psErr.Code())
		})
	}
}

func tlsWriteError() error {
	verify := &tls.CertificateVerificationError{Err: errors.New("x509: certificate signed by unknown authority")}
	return fmt.Errorf("%w. %w", fmt.Errorf("conn 10.1.2.3:5061 write err=%w", verify), transaction.ErrTransport)
}

// Network errors name the address we dialed or our DNS resolver, so neither the
// API caller nor the call info gets their text. The code and classification
// still come from the original error.
func TestClassifyInviteError_HidesDestination(t *testing.T) {
	addr := &net.TCPAddr{IP: net.IPv4(10, 1, 2, 3), Port: 5060}
	cases := []struct {
		name     string
		err      error
		wantMsg  string
		wantCode psrpc.ErrorCode
	}{
		{"dial refused", fmt.Errorf("transport: %w", &net.OpError{Op: "dial", Net: "tcp", Addr: addr, Err: errors.New("connection refused")}),
			"cannot connect to the SIP destination", psrpc.Unavailable},
		{"dial timeout", &net.OpError{Op: "dial", Net: "tcp", Addr: addr, Err: context.DeadlineExceeded},
			"cannot connect to the SIP destination", psrpc.DeadlineExceeded},
		{"dns", &net.OpError{Op: "dial", Net: "tcp", Err: &net.DNSError{Err: "no such host", Name: "voip.example.com", Server: "10.96.0.10:53", IsNotFound: true}},
			"cannot resolve the SIP destination", psrpc.InvalidArgument},
		{"address", &net.AddrError{Err: "missing port", Addr: "10.1.2.3"},
			"invalid SIP destination address", psrpc.InvalidArgument},
		{"tls handshake", tlsWriteError(),
			"cannot send to the SIP destination", ""}, // unclassified: no code
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.ErrorContains(t, tc.err, "10.")
			res := classifyInviteError(tc.err)
			require.EqualError(t, res.returnErr, tc.wantMsg)
			code, ok := psrpc.GetErrorCode(res.returnErr)
			require.Equal(t, tc.wantCode != "", ok)
			if ok {
				require.Equal(t, tc.wantCode, code)
			}
			require.EqualError(t, res.Report, tc.wantMsg)
			require.ErrorIs(t, res.returnErr, tc.err, "original error still reachable")
		})
	}

	// Anything else keeps its text.
	other := errors.New("something else")
	require.Same(t, other, maskDestinationError(other))
}

// The post-ACK abort check in sipSignal returns the context cause. A ringing
// timeout landing there must classify like one that beats the 200 OK, and a
// caller-side cancel must stay a cancel.
func TestClassifyInviteError_AbortAfterAnswer(t *testing.T) {
	timedOut, cancel := context.WithTimeoutCause(context.Background(), time.Nanosecond, ErrSIPRequestTimeout)
	defer cancel()
	<-timedOut.Done()
	canceled, cancel2 := context.WithCancel(context.Background())
	cancel2()

	cases := []struct {
		name       string
		ctx        context.Context
		wantStatus CallStatus
		wantTerm   stats.Termination
	}{
		{"ringing timeout", timedOut, callUnavailable, stats.ClientError("no-answer")},
		{"caller cancel", canceled, callRejected, stats.ClientError("canceled")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := classifyInviteError(psrpc.NewError(psrpc.Canceled, context.Cause(tc.ctx))).afterInvite()
			require.Equal(t, tc.wantStatus, res.Status)
			require.Equal(t, tc.wantTerm, res.Term)
			require.Nil(t, res.Report)
			var psErr psrpc.Error
			require.True(t, errors.As(res.returnErr, &psErr))
			require.Equal(t, psrpc.Canceled, psErr.Code(), "must not downgrade to FailedPrecondition")
		})
	}
}
