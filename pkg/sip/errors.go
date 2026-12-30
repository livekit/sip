package sip

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/livekit/media-sdk/sdp"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/psrpc"
	"github.com/livekit/sipgo/sip"
	"github.com/livekit/sipgo/transaction"
	"github.com/livekit/sipgo/transport"

	"github.com/livekit/sip/pkg/stats"
)

// inviteFailure is the verdict for a failed outbound INVITE: how to record
// the call, how to bucket the SLI, and which error to surface back.
type inviteFailure struct {
	EndCall
	returnErr error
}

// afterInvite makes a server-side failure non-retryable once an INVITE has been
// sent, so a fallback-capable SDK won't re-dial and place a duplicate call.
// Other result classes already map to non-retryable codes; Term is unchanged.
func (f inviteFailure) afterInvite() inviteFailure {
	if f.Term.Result == stats.ResultServerError {
		cause := f.returnErr
		if cause == nil {
			cause = errors.New(f.Term.Reason)
		}
		f.returnErr = psrpc.NewError(psrpc.FailedPrecondition, cause)
	}
	return f
}

// inviteClassifier lets an error describe its own verdict instead of
// classifyInviteError carrying a switch over every variant. Source sites
// wrap raw errors in these types so the classification lives next to where
// the failure happened.
type inviteClassifier interface {
	error
	ClassifyInvite() inviteFailure
}

type SDPError struct {
	Err error
}

var _ inviteClassifier = SDPError{}

func (e SDPError) Error() string { return e.Err.Error() }
func (e SDPError) Unwrap() error { return e.Err }

// GRPCStatus lets psrpc.GetErrorCode (and any gRPC-aware caller) extract the
// failed-precondition code without manual psrpc.NewError wrapping.
func (e SDPError) GRPCStatus() *status.Status {
	return status.New(codes.FailedPrecondition, e.Err.Error())
}

func (e SDPError) ClassifyInvite() inviteFailure {
	res := inviteFailure{
		EndCall: EndCall{
			Status: callRejected,
			Reason: livekit.DisconnectReason_USER_REJECTED,
			Report: e.Err,
		},
		returnErr: e,
	}
	switch {
	case errors.Is(e.Err, sdp.ErrNoCommonMedia):
		res.Term = stats.ClientError("no-common-codec")
	case errors.Is(e.Err, sdp.ErrNoCommonCrypto):
		res.Term = stats.ClientError("encryption-required")
	default:
		res.Term = stats.ClientError("sdp-error")
	}
	return res
}

// insecureSignalingError is an answered outbound call that required secure
// signaling, but whose 200 OK didn't arrive over secure connection.
type insecureSignalingError struct {
	Err error
}

var _ inviteClassifier = insecureSignalingError{}

func (e insecureSignalingError) Error() string { return e.Err.Error() }
func (e insecureSignalingError) Unwrap() error { return e.Err }

func (e insecureSignalingError) GRPCStatus() *status.Status {
	return status.New(codes.FailedPrecondition, e.Err.Error())
}

func (e insecureSignalingError) ClassifyInvite() inviteFailure {
	return inviteFailure{
		EndCall: EndCall{
			Status: callRejected,
			Term:   stats.ClientError("insecure-signaling"),
			Reason: livekit.DisconnectReason_SIP_TRUNK_FAILURE,
			Report: e.Err,
		},
		returnErr: e,
	}
}

// transactionTimeoutError is an INVITE transaction that terminated without a
// final response. responses = 1xx provisionals seen first: 0 = upstream went
// silent (Timer B), >0 = answered but never completed.
type transactionTimeoutError struct {
	responses int
}

var _ inviteClassifier = transactionTimeoutError{}

func (e transactionTimeoutError) Error() string {
	return fmt.Sprintf("transaction failed to complete (%d intermediate responses)", e.responses)
}

func (e transactionTimeoutError) ClassifyInvite() inviteFailure {
	// 0 provisionals: silent after transmit (Timer B), unattributable -> indeterminate.
	// >0: a 1xx proved the path works, so a later stall is client-side.
	term := stats.Indeterminate("upstream-no-response")
	if e.responses > 0 {
		term = stats.ClientError("no-final-response")
	}
	return inviteFailure{
		EndCall: EndCall{
			Status: callUnavailable,
			Term:   term,
			Reason: livekit.DisconnectReason_SIP_TRUNK_FAILURE,
			Report: e, // keep so the customer sees their destination didn't complete
		},
		returnErr: psrpc.NewError(psrpc.Canceled, e),
	}
}

// twilioPermanentBlockCodes are Twilio X-Twilio-Error codes for calls a carrier
// permanently blocks for fraud/regulatory reasons. Twilio surfaces these as a
// generic SIP 603 Decline, which is indistinguishable from an ordinary callee
// rejection, so we key off the proprietary error code instead. The distinct
// classification lets callers suppress the destination rather than retrying it.
//
// This lives alongside the Twilio rate-limit handling in classifyInviteError.
var twilioPermanentBlockCodes = map[int]struct{}{
	32203: {}, // call blocked as potential fraud / regulatory block
}

// carrierBlockedError is an outbound INVITE that a carrier permanently rejected
// (e.g. Twilio X-Twilio-Error 32203). It self-classifies so the failure reads
// distinctly from a normal decline, and unwraps to the underlying SIPStatus so
// the SIP code/text is still recorded on the call (CallStatusCode). SIPStatus.Status
// carries the X-Twilio-Error text (see sipStatusFromResponse); the block is also
// surfaced via the reported error and the SLI term.
type carrierBlockedError struct {
	status       *livekit.SIPStatus
	provider     string // e.g. "twilio"
	providerCode int    // e.g. 32203
}

var _ inviteClassifier = carrierBlockedError{}

func (e carrierBlockedError) Error() string {
	return fmt.Sprintf("carrier blocked call (%s error %d): %s", e.provider, e.providerCode, e.status.Error())
}

func (e carrierBlockedError) Unwrap() error { return e.status }

func (e carrierBlockedError) ClassifyInvite() inviteFailure {
	return inviteFailure{
		EndCall: EndCall{
			Status: callRejected,
			// Distinct SLI bucket: a carrier fraud/regulatory block is a
			// customer-side outcome, not upstream breakage.
			Term: stats.ClientError("carrier-blocked"),
			// No dedicated DisconnectReason enum exists yet; USER_REJECTED is the
			// closest fit. The differentiator is the term and the reported error,
			// which carry the provider block code for downstream consumers.
			Reason: livekit.DisconnectReason_USER_REJECTED,
			Report: e, // keep so the block (and provider code) is recorded
		},
		// Preserve the SIPStatus at the RPC boundary so ApplySIPStatus still maps
		// the SIP code (e.g. 603) for the caller, matching other SIPStatus paths.
		returnErr: e.status,
	}
}

// sipStatusFromResponse builds the SIPStatus for a non-2xx final INVITE
// response. The reason phrase is often generic ("Forbidden", "Decline"), so the
// X-Twilio-Error header replaces it when present (e.g. Twilio 32202 bad trunk
// credentials on a 403). The 5xx CPS/concurrency matching in
// classifyInviteError reads it from Status.
//
// Any Reason header (RFC 3326) is appended as " [Reason: ...]". Some carriers
// answer every failed call with one generic status (e.g. 480) and carry the
// actual cause only there, e.g. Q.850 cause 1 (unallocated number) versus 18
// (no user responding), so the caller needs it to tell the two apart.
func sipStatusFromResponse(resp *sip.Response) *livekit.SIPStatus {
	st := &livekit.SIPStatus{
		Code:   livekit.SIPStatusCode(resp.StatusCode),
		Status: resp.Reason,
	}
	if h := resp.GetHeader("X-Twilio-Error"); h != nil {
		st.Status = h.Value()
	}
	if r := reasonHeaders(resp); r != "" {
		st.Status += " [Reason: " + r + "]"
	}
	return st
}

// maxReasonLen caps the Reason header text appended to SIPStatus.Status: the
// remote side controls it.
const maxReasonLen = 200

// reasonHeaders joins the values of every Reason header in resp, in the order
// received (e.g. `SIP;cause=480, Q.850;cause=18;text="NO_USER_RESPONSE"`),
// within maxReasonLen bytes. A value is never cut, so a cut can never turn
// cause=18 into cause=1: when they do not all fit, every value loses its text
// parameter first, and a value that still does not fit is left out. Empty when
// there is none.
func reasonHeaders(resp *sip.Response) string {
	var vals []string
	for _, h := range resp.GetHeaders("Reason") {
		if v := strings.TrimSpace(h.Value()); v != "" {
			vals = append(vals, v)
		}
	}
	if s := strings.Join(vals, ", "); len(s) <= maxReasonLen {
		return s
	}
	// One header line may carry several comma-separated values.
	var split []string
	for _, v := range vals {
		split = append(split, splitOutsideQuotes(v, ',')...)
	}
	var b strings.Builder
	for _, v := range split {
		v = withoutReasonText(v)
		sep := 0
		if b.Len() > 0 {
			sep = len(", ")
		}
		if b.Len()+sep+len(v) > maxReasonLen {
			continue
		}
		if sep > 0 {
			b.WriteString(", ")
		}
		b.WriteString(v)
	}
	return b.String()
}

// withoutReasonText drops the free-form text parameter of a Reason value
// (RFC 3326 reason-text), keeping the protocol, the cause and any other
// parameter. Parameter names are case-insensitive and SIP allows whitespace
// around ";" and "=" (RFC 3261 25.1).
func withoutReasonText(v string) string {
	parts := splitOutsideQuotes(v, ';')
	kept := parts[:0]
	for i, p := range parts {
		name, _, _ := strings.Cut(p, "=")
		if i > 0 && strings.EqualFold(strings.TrimSpace(name), "text") {
			continue
		}
		kept = append(kept, p)
	}
	return strings.Join(kept, ";")
}

// splitOutsideQuotes splits s at sep, except inside a quoted string (where a
// backslash escapes the next byte), and drops empty parts. A quoted string
// left open runs to the end of s.
func splitOutsideQuotes(s string, sep byte) []string {
	var parts []string
	start, quoted, escaped := 0, false, false
	add := func(p string) {
		if p = strings.TrimSpace(p); p != "" {
			parts = append(parts, p)
		}
	}
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case escaped:
			escaped = false
		case quoted && c == '\\':
			escaped = true
		case c == '"':
			quoted = !quoted
		case c == sep && !quoted:
			add(s[start:i])
			start = i + 1
		}
	}
	add(s[start:])
	return parts
}

// authError wraps an auth sentinel with the last 401/407 response's detail
// (see sipStatusFromResponse). The sentinel stays in
// the chain so classifyInviteError still buckets it as "auth-failed"; no
// SIPStatus is wrapped, which would re-bucket it by status code instead.
func authError(sentinel error, resp *sip.Response) error {
	if resp == nil {
		return psrpc.NewError(psrpc.FailedPrecondition, sentinel)
	}
	st := sipStatusFromResponse(resp)
	return psrpc.NewError(psrpc.FailedPrecondition, fmt.Errorf("%w (last response %d: %s)", sentinel, int(st.Code), st.Status))
}

// carrierBlockFromResponse returns a carrierBlockedError if resp carries a
// provider error code known to be a permanent carrier block, else nil. st is
// the SIPStatus already built for resp and is retained on the returned error.
func carrierBlockFromResponse(resp *sip.Response, st *livekit.SIPStatus) error {
	if h := resp.GetHeader("X-Twilio-Error"); h != nil {
		// Header format is "<code> <description>"; parse the leading code.
		if code := parseLeadingProviderCode(h.Value()); code != 0 {
			if _, ok := twilioPermanentBlockCodes[code]; ok {
				return carrierBlockedError{status: st, provider: "twilio", providerCode: code}
			}
		}
	}
	return nil
}

// parseLeadingProviderCode extracts the leading integer code from a provider
// error header value (e.g. "32203 Call blocked as potential fraud" -> 32203).
// Returns 0 when the value does not start with a number.
func parseLeadingProviderCode(v string) int {
	fields := strings.Fields(v)
	if len(fields) == 0 {
		return 0
	}
	n, err := strconv.Atoi(fields[0])
	if err != nil {
		return 0
	}
	return n
}

// destinationError is a network error with its text replaced, because that
// text names the address we dialed or our DNS resolver.
type destinationError struct {
	msg string
	err error
}

func (e destinationError) Error() string { return e.msg }
func (e destinationError) Unwrap() error { return e.err }

// maskDestinationError replaces the text of a network or transport error, and
// returns any other error unchanged.
func maskDestinationError(err error) error {
	var msg string
	// A DNS or address error is usually wrapped in an *net.OpError.
	if _, ok := errors.AsType[*net.DNSError](err); ok {
		msg = "cannot resolve the SIP destination"
	} else if _, ok := errors.AsType[*net.AddrError](err); ok {
		msg = "invalid SIP destination address"
	} else if _, ok := errors.AsType[*net.OpError](err); ok {
		msg = "cannot connect to the SIP destination"
	} else if errors.Is(err, transaction.ErrTransport) {
		msg = "cannot send to the SIP destination"
	} else {
		return err
	}
	return destinationError{msg: msg, err: err}
}

// classifyInviteError buckets an outbound INVITE error. Self-classifying
// errors describe themselves; the residual switch covers external types we
// can't extend (SIPStatus, net.*, context.*) and falls back to
// ServerError("invite-failed") so unknown modes still flag the SLI.
func classifyInviteError(err error) inviteFailure {
	if ic, ok := errors.AsType[inviteClassifier](err); ok {
		return ic.ClassifyInvite()
	}
	// Both the API caller and the call info get err, so hide the addresses.
	err = maskDestinationError(err)

	res := inviteFailure{
		EndCall: EndCall{
			Status: callDropped,
			Term:   stats.ServerError("invite-failed"),
			Reason: livekit.DisconnectReason_UNKNOWN_REASON,
			Report: err,
		},
		returnErr: err,
	}

	if sipStatus, ok := errors.AsType[*livekit.SIPStatus](err); ok {
		code := int(sipStatus.Code)
		switch code {
		case int(sip.StatusUnauthorized), int(sip.StatusProxyAuthRequired):
			res.Status, res.Term, res.Reason = callRejected, stats.ClientError("auth-required"), livekit.DisconnectReason_USER_REJECTED
			res.Report = nil
		case int(sip.StatusForbidden):
			res.Status, res.Term, res.Reason = callRejected, stats.ClientError("forbidden"), livekit.DisconnectReason_USER_REJECTED
			res.Report = nil
		case int(sip.StatusNotFound):
			res.Status, res.Term, res.Reason = callUnavailable, stats.ClientError("not-found"), livekit.DisconnectReason_USER_UNAVAILABLE
			res.Report = nil
		case int(sip.StatusRequestTimeout):
			res.Status, res.Term, res.Reason = callUnavailable, stats.ClientError("request-timeout"), livekit.DisconnectReason_USER_UNAVAILABLE
			res.Report = nil
		case int(sip.StatusTemporarilyUnavailable):
			res.Status, res.Term, res.Reason = callUnavailable, stats.ClientError("unavailable"), livekit.DisconnectReason_USER_UNAVAILABLE
			res.Report = nil
		case int(sip.StatusBusyHere):
			res.Status, res.Term, res.Reason = callRejected, stats.ClientError("busy"), livekit.DisconnectReason_USER_REJECTED
			res.Report = nil
		case int(sip.StatusNotAcceptableHere):
			res.Status, res.Term, res.Reason = callRejected, stats.ClientError("not-acceptable"), livekit.DisconnectReason_USER_REJECTED
			res.Report = nil
		default:
			switch {
			case code >= 400 && code < 500:
				res.Status, res.Term, res.Reason = callRejected, stats.ClientError(fmt.Sprintf("client-error-%d", code)), livekit.DisconnectReason_USER_UNAVAILABLE
				res.Report = nil
			case code >= 500 && code < 600:
				// Some upstreams (notably Twilio) return a 5xx when the customer's own trunk exceeds its configured CPS or
				// concurrent-call cap. That's a customer-side rate limit, not upstream infrastructure breakage, so it must not count
				// against the server-error SLI. Match on the response body — brittle, so kept narrow to the known phrases.
				body := strings.ToLower(sipStatus.GetStatus())
				switch {
				case strings.Contains(body, "cps limit exceeded"):
					res.Status, res.Term, res.Reason = callRejected, stats.ClientError("cps-limit-exceeded"), livekit.DisconnectReason_SIP_TRUNK_FAILURE
					// keep reportErr so the customer can see they hit their cap
				case strings.Contains(body, "concurrent call limit exceeded"):
					res.Status, res.Term, res.Reason = callRejected, stats.ClientError("concurrent-limit-exceeded"), livekit.DisconnectReason_SIP_TRUNK_FAILURE
					// keep reportErr so the customer can see they hit their cap
				default:
					// Carrier-side 5xx; keep reportErr for the detail.
					res.Status, res.Term, res.Reason = callDropped, stats.UpstreamError(fmt.Sprintf("upstream-server-error-%d", code)), livekit.DisconnectReason_SIP_TRUNK_FAILURE
				}
			case code >= 600 && code < 700:
				res.Status, res.Term, res.Reason = callRejected, stats.ClientError(fmt.Sprintf("global-decline-%d", code)), livekit.DisconnectReason_USER_REJECTED
				res.Report = nil
			}
		}
		return res
	}

	if errors.Is(err, ErrSIPRequestTimeout) {
		res.Status, res.Term, res.Reason = callUnavailable, stats.ClientError("no-answer"), livekit.DisconnectReason_USER_UNAVAILABLE
		res.Report = nil
		return res
	}

	// Context cancellation / deadline. Check before *net.OpError because an
	// op error can wrap a context error, and the context cause is more
	// informative.
	if errors.Is(err, context.DeadlineExceeded) {
		res.Status, res.Term, res.Reason = callDropped, stats.ServerError("deadline-exceeded"), livekit.DisconnectReason_UNKNOWN_REASON
		res.returnErr = psrpc.NewError(psrpc.DeadlineExceeded, err)
		return res
	}
	if errors.Is(err, context.Canceled) {
		res.Status, res.Term, res.Reason = callRejected, stats.ClientError("canceled"), livekit.DisconnectReason_USER_UNAVAILABLE
		res.Report = nil
		res.returnErr = psrpc.NewError(psrpc.Canceled, err)
		return res
	}

	if errors.Is(err, transport.ErrDestinationRefused) {
		res.Status, res.Term, res.Reason = callRejected, stats.ClientError("destination-refused"), livekit.DisconnectReason_SIP_TRUNK_FAILURE
		res.returnErr = psrpc.NewError(psrpc.InvalidArgument, err)
		return res
	}

	// Specific net error types before *net.OpError (which wraps them).
	if _, ok := errors.AsType[*net.AddrError](err); ok {
		res.Status, res.Term, res.Reason = callDropped, stats.ClientError("address-error"), livekit.DisconnectReason_SIP_TRUNK_FAILURE
		res.returnErr = psrpc.NewError(psrpc.InvalidArgument, err)
		return res
	}
	if _, ok := errors.AsType[*net.DNSError](err); ok {
		res.Status, res.Term, res.Reason = callDropped, stats.ClientError("dns-resolution"), livekit.DisconnectReason_SIP_TRUNK_FAILURE
		res.returnErr = psrpc.NewError(psrpc.InvalidArgument, err)
		return res
	}
	if _, ok := errors.AsType[*net.OpError](err); ok {
		res.Status, res.Term, res.Reason = callDropped, stats.ServerError("network-error"), livekit.DisconnectReason_SIP_TRUNK_FAILURE
		res.returnErr = psrpc.NewError(psrpc.Unavailable, err)
		return res
	}

	if errors.Is(err, ErrAuthMaxRetry) || errors.Is(err, ErrAuthMissingCreds) || errors.Is(err, ErrAuthNoHeader) {
		res.Status, res.Term, res.Reason = callRejected, stats.ClientError("auth-failed"), livekit.DisconnectReason_USER_REJECTED
		// keep reportErr so the auth detail is recorded
		return res
	}

	return res
}
