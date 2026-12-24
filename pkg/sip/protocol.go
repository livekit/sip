// Copyright 2024 LiveKit, Inc.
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
	"fmt"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/logger"
	"github.com/livekit/psrpc"
	lksdk "github.com/livekit/server-sdk-go/v2"
	"github.com/livekit/sip/pkg/stats"
	"github.com/livekit/sipgo/sip"

	"github.com/livekit/sip/pkg/config"
)

const (
	notifyAckTimeout = 5 * time.Second
	referByeTimeout  = time.Second
	byeRetryGrace    = 5 * time.Second
	// referResultGrace is how long a REFER result is still accepted after the
	// original call ended. Once the transfer target answers, our peer reports it
	// in the final NOTIFY and then BYEs the original leg, which is no longer
	// needed. We handle that NOTIFY and that BYE on separate goroutines, so the
	// BYE often wins the race. Without this window a transfer that actually
	// completed would be reported as aborted.
	referResultGrace = time.Second
)

type Result struct {
	Code   sip.StatusCode
	Status string
}

func (r Result) NewResponse(req *sip.Request) *sip.Response {
	if r.Code == 0 {
		r.Code = sip.StatusServiceUnavailable
	}
	return newResponse(req, r.Code, r.Status, nil)
}

// newResponse builds a response, defaulting an empty reason phrase to the standard one for the code.
func newResponse(req *sip.Request, code sip.StatusCode, reason string, body []byte) *sip.Response {
	if reason == "" {
		reason = sipStatus(code)
	}
	return sip.NewResponseFromRequest(req, code, reason, body)
}

type EndCall struct {
	Report  error      // reported to LiveKit analytics
	Status  CallStatus // TODO: legacy
	Term    stats.Termination
	Reason  livekit.DisconnectReason // disconnect reason for LiveKit participant
	Headers map[string]string        // extra headers to send to SIP peer
	Code    sip.StatusCode           // overrides the SIP status derived from Status
}

// See https://www.iana.org/assignments/sip-parameters#sip-parameters-7
var statusNamesMap = map[int]string{
	100: "Trying",
	180: "Ringing",
	181: "Call Is Being Forwarded",
	182: "Queued",
	183: "Session Progress",
	199: "Early Dialog Terminated",

	200: "OK",
	202: "Accepted",
	204: "No Notification",

	300: "Multiple Choices",
	301: "Moved Permanently",
	302: "Moved Temporarily",
	305: "Use Proxy",
	380: "Alternative Service",

	400: "Bad Request",
	401: "Unauthorized",
	402: "Payment Required",
	403: "Forbidden",
	404: "Not Found",
	405: "Method Not Allowed",
	406: "Not Acceptable",
	407: "Proxy Authentication Required",
	408: "Request Timeout",
	409: "Conflict",
	410: "Gone",
	411: "Length Required",
	412: "Conditional Request Failed",
	413: "Request Entity Too Large",
	414: "Request URI Too Long",
	415: "Unsupported Media Type",
	416: "Unsupported URI Scheme",
	417: "Unknown Resource-Priority",
	420: "Bad Extension",
	421: "Extension Required",
	422: "Session Interval Too Small",
	423: "Interval Too Brief",
	424: "Bad Location Information",
	425: "Bad Alert Message",
	428: "Use Identity Header",
	429: "Provide Referrer Identity",
	430: "Flow Failed",
	433: "Anonymity Disallowed",
	436: "Bad Identity Info",
	437: "Unsupported Credential",
	438: "Invalid Identity Header",
	439: "First Hop Lacks Outbound Support",
	440: "Max-Breadth Exceeded",
	469: "Bad Info Package",
	470: "Consent Needed",
	480: "Temporarily Unavailable",
	481: "Call Does Not Exist",
	482: "Loop Detected",
	483: "Too Many Hops",
	484: "Address Incomplete",
	485: "Ambiguous",
	486: "Busy Here",
	487: "Request Terminated",
	488: "Not Acceptable Here",
	489: "Bad Event",
	491: "Request Pending",
	493: "Undecipherable",
	494: "Security Agreement Required",

	500: "Internal Server Error",
	501: "Not Implemented",
	502: "Bad Gateway",
	503: "Service Unavailable",
	504: "Gateway Timeout",
	505: "Version Not Supported",
	513: "Message Too Large",
	555: "Push Notification Service Not Supported",
	580: "Precondition Failure",

	600: "Busy Everywhere",
	603: "Decline",
	604: "Does Not Exist Anywhere",
	606: "Not Acceptable Anywhere",
	607: "Unwanted",
	608: "Rejected",
}

func sipStatus(code sip.StatusCode) string {
	if name := statusNamesMap[int(code)]; name != "" {
		return name
	}
	return fmt.Sprintf("Status %d", int(code))
}

func sipStatusOr(code sip.StatusCode, defaultStatus string) string {
	if name := statusNamesMap[int(code)]; name != "" {
		return name
	}
	return defaultStatus
}

func statusName(status int) string {
	if name := statusNamesMap[status]; name != "" {
		return fmt.Sprintf("%d-%s", status, strings.ReplaceAll(name, " ", ""))
	}
	return fmt.Sprintf("status-%d", status)
}

// Sentinel errors emitted on outbound dial failure paths so callers can match
// them with errors.Is without depending on the human-readable message.
var (
	ErrSIPRequestTimeout = errors.New("sip request timed out")
	ErrAuthMaxRetry      = errors.New("max auth retry attempts reached for SIP invite")
	ErrAuthMissingCreds  = errors.New("sip server required auth, but no username or password was provided")
	ErrAuthNoHeader      = errors.New("no auth header in sip invite response")
)

// Sentinel errors for cold transfer outcomes the bridge decides on its own,
// without a SIP status from the peer. Wrapped in psrpc errors at the point they
// are produced; errors.Is still matches through the wrapper.
var (
	errTransferCallEnded           = errors.New("call ended before transfer completed")
	errReferSubscriptionTerminated = errors.New("REFER subscription terminated without a final status")
)

type setHeadersFunc func(headers map[string]string) map[string]string

type Signaling interface {
	Address() sip.Uri
	From() sip.Uri
	To() sip.Uri
	ID() LocalTag
	Tag() RemoteTag
	SIPCallID() string
	RemoteHeaders() Headers

	WriteRequest(req *sip.Request) error
	Transaction(req *sip.Request) (sip.ClientTransaction, error)

	Drop()
}

func transportFromURI(u *sip.Uri) Transport {
	if tr, _ := u.UriParams.Get("transport"); tr != "" {
		return Transport(strings.ToLower(tr))
	}
	return ""
}

// callTransportFromReq returns the SIP transport used between LK SIP and the provider.
// For the actual transport used between SIP server and the edge, see legTransportFromReq.
func callTransportFromReq(req *sip.Request) Transport {
	if to := req.To(); to != nil {
		if tr := transportFromURI(&to.Address); tr != "" {
			return tr
		}
		if tr, _ := to.Params.Get("transport"); tr != "" {
			return Transport(strings.ToLower(tr))
		}
	}
	if via := req.Via(); via != nil {
		return Transport(strings.ToLower(via.Transport))
	}
	return ""
}

// legTransportFromReq returns the SIP transport used between SIP server and LK SIP edge.
// For the transport used between LK SIP and the provider, see callTransportFromReq.
func legTransportFromReq(req *sip.Request) Transport {
	if via := req.Via(); via != nil {
		return Transport(strings.ToLower(via.Transport))
	}
	if tr := transportFromURI(&req.Recipient); tr != "" {
		return tr
	}
	if to := req.To(); to != nil {
		if tr := transportFromURI(&to.Address); tr != "" {
			return tr
		}
		if tr, _ := to.Params.Get("transport"); tr != "" {
			return Transport(strings.ToLower(tr))
		}
	}
	return ""
}

func transportPort(c *config.Config, t Transport) int {
	if t == TransportTLS {
		if tc := c.TLS; tc != nil {
			return tc.Port
		}
	}
	return c.SIPPort
}

func getContactURI(c *config.Config, ip netip.Addr, t Transport) URI {
	hostname := "" // use signaling IP by default, it's more robust
	if t == TransportTLS {
		hostname = c.SIPHostname
	}
	return URI{
		Host:      hostname,
		Addr:      netip.AddrPortFrom(ip, uint16(transportPort(c, t))),
		Transport: t,
	}
}

// sendBye sends a BYE and waits for its final response. BYE is a non-INVITE
// transaction (RFC 3261 §17.1.2): the response ends it, no ACK is sent.
// It returns the response, or the error if the BYE could not be sent or got
// no response. byeSucceeded tells whether the BYE was accepted.
func sendBye(ctx context.Context, log logger.Logger, c Signaling, req *sip.Request) (*sip.Response, error) {
	tx, err := c.Transaction(req)
	if err != nil {
		log.Infow("cannot send BYE", "error", err)
		return nil, err
	}
	defer tx.Terminate()
	res, _, err := sipResponse(ctx, tx, nil, nil)
	if err != nil {
		log.Infow("no response to BYE", "error", err)
		return nil, err
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		log.Infow("BYE rejected", "status", res.StatusCode)
	}
	return res, nil
}

// byeSucceeded reports whether sendBye got a 2xx response.
func byeSucceeded(res *sip.Response, err error) bool {
	return err == nil && res != nil && res.StatusCode >= 200 && res.StatusCode < 300
}

// newDialogRequest builds an in-dialog request for method on the dialog
// established by invite/inviteOk: the dialog identifiers (Via with a fresh
// branch, Route or the reversed Record-Route set, From, To, Call-ID) are
// copied, CSeq is bumped to method, contact is appended and the INVITE's
// transport addressing is kept. Callers finish the request: the dialog CSeq
// counter (setCSeq), inbound src/dst swap, method-specific headers and body.
func newDialogRequest(inviteRequest *sip.Request, inviteResponse *sip.Response, contactHeader *sip.ContactHeader, method sip.RequestMethod) *sip.Request {
	req := sip.NewRequest(method, inviteRequest.Recipient)

	req.SipVersion = inviteRequest.SipVersion
	sip.CopyHeaders("Via", inviteRequest, req)
	// if inviteResponse.IsSuccess() {
	// update branch, 2xx ACK is separate Tx
	viaHop := req.Via()
	viaHop.Params.Add("branch", sip.GenerateBranch())
	// }

	if len(inviteRequest.GetHeaders("Route")) > 0 {
		sip.CopyHeaders("Route", inviteRequest, req)
	} else {
		hdrs := inviteResponse.GetHeaders("Record-Route")
		for i := len(hdrs) - 1; i >= 0; i-- {
			rrh, ok := hdrs[i].(*sip.RecordRouteHeader)
			if !ok {
				continue
			}

			h := rrh.Clone()
			req.AppendHeader(h)
		}
	}

	maxForwardsHeader := sip.MaxForwardsHeader(70)
	req.AppendHeader(&maxForwardsHeader)

	if h := inviteRequest.From(); h != nil {
		sip.CopyHeaders("From", inviteRequest, req)
	}

	if h := inviteResponse.To(); h != nil {
		sip.CopyHeaders("To", inviteResponse, req)
	}

	if h := inviteRequest.CallID(); h != nil {
		sip.CopyHeaders("Call-ID", inviteRequest, req)
	}

	if h := inviteRequest.CSeq(); h != nil {
		sip.CopyHeaders("CSeq", inviteRequest, req)
	}

	req.AppendHeader(contactHeader)

	cseq := req.CSeq()
	cseq.SeqNo = cseq.SeqNo + 1
	cseq.MethodName = method

	req.SetTransport(inviteRequest.Transport())
	req.SetSource(inviteRequest.Source())
	req.SetDestination(inviteRequest.Destination())

	return req
}

func NewReferRequest(inviteRequest *sip.Request, inviteResponse *sip.Response, contactHeader *sip.ContactHeader, referToUrl string, headers map[string]string) *sip.Request {
	req := newDialogRequest(inviteRequest, inviteResponse, contactHeader, sip.REFER)

	// Set Refer-To header
	referTo := sip.NewHeader("Refer-To", referToUrl)
	req.AppendHeader(referTo)
	req.AppendHeader(sip.NewHeader("Allow", "INVITE, ACK, CANCEL, BYE, NOTIFY, REFER, MESSAGE, OPTIONS, INFO, SUBSCRIBE"))

	for k, v := range headers {
		req.AppendHeader(sip.NewHeader(k, v))
	}

	req.SetBody(nil)

	return req
}

// maxInfoBodySize caps the INFO body in both directions: an outbound body
// larger than this is rejected by the RPC, an inbound one with 413. RFC 2976
// puts no limit on the body, but INFO is hop-by-hop signaling, not a data
// channel; 64 KiB leaves ample room for any realistic INFO package.
const maxInfoBodySize = 64 << 10

// maxInfoRPCBodySize caps INFO bodies that cross the room RPC. The SDK
// JSON-encodes the protobuf (base64 for bytes) and rejects payloads over
// 15 KiB in both directions, so the raw limit keeps an encoded body, plus the
// status and reason of a reply, under that transport cap.
const maxInfoRPCBodySize = 10 << 10

// infoReservedHeaders are the headers the service builds itself for an
// in-dialog request. They are rejected in lk.sip.SendInfo and filtered out of
// an inbound INFO before it reaches the room.
var infoReservedHeaders = map[string]struct{}{
	"via":            {},
	"route":          {},
	"record-route":   {},
	"from":           {},
	"to":             {},
	"call-id":        {},
	"cseq":           {},
	"contact":        {},
	"max-forwards":   {},
	"content-type":   {},
	"content-length": {},
}

// NewInfoRequest builds an in-dialog INFO (RFC 2976) carrying body as
// contentType. headers must not contain any of infoReservedHeaders; the caller
// finishes the request with setCSeq and, inbound, swapSrcDst.
// applyRemoteTarget points an in-dialog request at the Contact recorded by the
// last accepted re-INVITE (RFC 3261 §12.2.2). Without a proxy route set the
// request would otherwise keep going to the original dialog address and miss
// a peer that moved.
func applyRemoteTarget(req *sip.Request, target *sip.Uri) {
	if target == nil {
		return
	}
	req.Recipient = *target.Clone()
}

func NewInfoRequest(inviteRequest *sip.Request, inviteResponse *sip.Response, contactHeader *sip.ContactHeader, contentType string, body []byte, headers map[string]string) *sip.Request {
	req := newDialogRequest(inviteRequest, inviteResponse, contactHeader, sip.INFO)

	if contentType != "" {
		typ := sip.ContentTypeHeader(contentType)
		req.AppendHeader(&typ)
	}

	for k, v := range headers {
		req.AppendHeader(sip.NewHeader(k, v))
	}

	req.SetBody(body)

	return req
}

func sendRefer(ctx context.Context, c Signaling, req *sip.Request, stop <-chan struct{}) (*sip.Response, error) {
	ctx, span := Tracer.Start(ctx, "sip.sendRefer")
	defer span.End()
	tx, err := c.Transaction(req)
	if err != nil {
		// TransferSIPParticipant returns this to the caller.
		return nil, maskDestinationError(err)
	}
	defer tx.Terminate()

	ctx = context.WithoutCancel(ctx)
	resp, _, err := sipResponse(ctx, tx, stop, nil)
	if err != nil {
		return nil, err
	}

	switch resp.StatusCode {
	case sip.StatusOK, 202: // 202 is Accepted
		return resp, nil
	default:
		return resp, &livekit.SIPStatus{
			Code:   livekit.SIPStatusCode(resp.StatusCode),
			Status: resp.Reason,
		}
	}
}

// sendInfo sends an in-dialog INFO and waits for its final response. INFO is
// a non-INVITE transaction: the final response ends it, no ACK is sent. Any
// final status is returned in the response — whether the peer accepted the
// INFO is for the caller to report — so unlike sendRefer a non-2xx is not an
// error here. It fails only when the INFO could not be sent or got no final
// response.
func sendInfo(ctx context.Context, c Signaling, req *sip.Request, stop <-chan struct{}) (*sip.Response, error) {
	ctx, span := Tracer.Start(ctx, "sip.sendInfo")
	defer span.End()
	if err := ctx.Err(); err != nil {
		// The RPC expired while waiting for the dialog: never start a SIP
		// transaction for a request nobody is waiting on anymore.
		return nil, psrpc.NewError(psrpc.Canceled, err)
	}
	tx, err := c.Transaction(req)
	if err != nil {
		return nil, maskDestinationError(err)
	}
	defer tx.Terminate()

	resp, _, err := sipResponse(ctx, tx, stop, nil)
	if err != nil {
		return nil, err
	}
	return resp, nil
}

// handleInboundInfo answers an in-dialog INFO and forwards it to the room as
// a livekit.SipInfo data packet. The 200 never waits on the room publish:
// INFO is hop-by-hop signaling (RFC 2976) and the peer only needs to know it
// arrived. A body over maxInfoBodySize is rejected with 413 and not forwarded.
// Dialog and content headers stay out of the packet; the rest is passed
// through as-is.
func handleInboundInfo(log logger.Logger, room RoomInterface, req *sip.Request, tx sip.ServerTransaction) {
	body := req.Body()
	if len(body) > maxInfoBodySize {
		log.Infow("INFO body too large, rejecting", "size", len(body), "limit", maxInfoBodySize)
		_ = tx.Respond(newResponse(req, sip.StatusRequestEntityTooLarge, "", nil))
		return
	}
	_ = tx.Respond(newResponse(req, sip.StatusOK, "", nil))

	contentType := ""
	if h := req.ContentType(); h != nil {
		contentType = string(*h)
	}
	var headers map[string]string
	for _, h := range req.Headers() {
		if _, ok := infoReservedHeaders[strings.ToLower(h.Name())]; ok {
			continue
		}
		if headers == nil {
			headers = make(map[string]string)
		}
		headers[h.Name()] = h.Value()
	}

	log.Infow("INFO", "contentType", contentType, "bodySize", len(body))
	if room == nil {
		return
	}
	if err := room.SendData(&livekit.SipInfo{
		ContentType: contentType,
		Body:        body,
		Headers:     headers,
	}, lksdk.WithDataPublishReliable(true)); err != nil {
		log.Infow("cannot forward INFO to the room", "error", err)
	}
}

func parseNotifyBody(body string) (int, string, error) {
	v := strings.SplitN(body, " ", 3)

	if len(v) < 2 {
		return 0, "", psrpc.NewErrorf(psrpc.InvalidArgument, "invalid notify body: not enough tokens")
	}

	if strings.ToUpper(v[0]) != "SIP/2.0" {
		return 0, "", psrpc.NewErrorf(psrpc.InvalidArgument, "invalid notify body: wrong prefix or SIP version")
	}

	// The status line is remote input and ends up narrowed to a SIPStatusCode,
	// which is 32-bit, so parse it at that width and reject anything that is not
	// a SIP response code rather than carrying a bogus value forward.
	code, err := strconv.ParseInt(v[1], 10, 32)
	if err != nil {
		return 0, "", psrpc.NewError(psrpc.InvalidArgument, err)
	}
	if code < 100 || code > 699 {
		return 0, "", psrpc.NewErrorf(psrpc.InvalidArgument, "invalid notify body: status %d out of range", code)
	}
	c := int(code)
	if len(v) < 3 {
		return c, "", nil
	}
	reason := v[2]
	if i := strings.Index(reason, "\n"); i != -1 {
		reason = strings.TrimSuffix(reason[:i], "\r")
	}
	return c, reason, nil
}

// notifyInfo is the parsed content of a NOTIFY, for the event packages we
// implement (currently only "refer").
type notifyInfo struct {
	Method sip.RequestMethod // event package; sip.REFER for "refer[;id=N]"
	CSeq   uint32            // REFER CSeq from the event id param, 0 if absent
	Status int               // sipfrag status code, 0 if the NOTIFY carried no body
	Reason string            // sipfrag reason phrase
	Sub    SubscriptionState // Subscription-State header, zero value if absent
}

// splitEventParams splits an Event header value on the semicolons that are
// outside quoted strings, since a quoted param value may contain one.
func splitEventParams(v string) []string {
	var params []string
	start, quoted := 0, false
	for i := 0; i < len(v); i++ {
		switch v[i] {
		case '\\':
			if quoted {
				i++
			}
		case '"':
			quoted = !quoted
		case ';':
			if !quoted {
				params = append(params, v[start:i])
				start = i + 1
			}
		}
	}
	return append(params, v[start:])
}

func handleNotify(req *sip.Request) (notifyInfo, error) {
	event := req.GetHeader("Event")
	if event == nil {
		event = req.GetHeader("o")
	}
	if event == nil {
		return notifyInfo{}, psrpc.NewErrorf(psrpc.MalformedRequest, "no event in NOTIFY request")
	}

	// Event: event-type *( SEMI event-param ). SEMI and EQUAL allow whitespace
	// around them, and generic params other than id may follow (RFC 6665).
	params := splitEventParams(event.Value())
	if !strings.EqualFold(strings.TrimSpace(params[0]), "refer") {
		return notifyInfo{}, psrpc.NewErrorf(psrpc.Unimplemented, "unknown event")
	}

	// REFER Notify
	info := notifyInfo{Method: sip.REFER}
	for _, p := range params[1:] {
		key, val, _ := strings.Cut(p, "=")
		if !strings.EqualFold(strings.TrimSpace(key), "id") {
			continue
		}
		cseq64, err := strconv.ParseUint(strings.TrimSpace(val), 10, 32)
		if err != nil {
			return notifyInfo{}, psrpc.NewErrorf(psrpc.MalformedRequest, "invalid event id %q", val)
		}
		info.CSeq = uint32(cseq64)
	}
	if h := req.GetHeader("Subscription-State"); h != nil {
		info.Sub = ParseSubscriptionState(h.Value())
	}
	// RFC 3515 requires a sipfrag body, but RFC 6665 lets a notifier omit the
	// state from the NOTIFY that terminates the subscription, and providers do.
	// Status 0 then means "no status reported" and Subscription-State decides.
	if body := strings.TrimSpace(string(req.Body())); body != "" {
		status, reason, err := parseNotifyBody(body)
		if err != nil {
			return notifyInfo{}, err
		}
		info.Status, info.Reason = status, reason
	}
	return info, nil
}

// isNotifyForRefer reports whether a NOTIFY is for the REFER with CSeq
// referCseq. A NOTIFY without an event id is taken to be for it.
func isNotifyForRefer(info notifyInfo, referCseq uint32) bool {
	return info.CSeq == 0 || info.CSeq == referCseq
}

func handleReferNotify(info notifyInfo, referCseq uint32, referDone chan<- error) {
	if !isNotifyForRefer(info, referCseq) {
		// NOTIFY for a different REFER, skip
		return
	}
	var result error
	switch {
	case info.Status == 200:
		// Success. Checked before the terminated subscription below: the final
		// NOTIFY of a successful transfer also terminates the subscription.
		result = nil
	case info.Status == 0 || (info.Status >= 100 && info.Status < 200):
		// No final status yet, but if this NOTIFY ended the subscription, no
		// further NOTIFY can arrive and the provisional status we have is all
		// we will ever get, so fail now rather than waiting out the transfer
		// deadline. RFC 3515 lets an agent that does not want to hold subscription
		// state terminate with its very first NOTIFY, and for a call still in
		// progress, that NOTIFY carries a 100. A subscription that expires, or
		// whose notifier gives up, ends the same way.
		if !info.Sub.Terminated() {
			// still trying
			return
		}
		reason := info.Sub.Reason
		if reason == "" {
			reason = "unspecified"
		}
		result = psrpc.NewErrorf(psrpc.UpstreamServerError, "call transfer failed: %w (reason %q, last status %d)",
			errReferSubscriptionTerminated, reason, info.Status)
	default:
		// Failure
		st := &livekit.SIPStatus{
			Code:   livekit.SIPStatusCode(info.Status),
			Status: info.Reason,
		}
		// Converts SIP status to GRPC via SIPStatus.GRPCStatus(), then converts to psrpc via ErrorCodeFromGRPC()
		errorCode, _ := psrpc.GetErrorCode(st)
		if errorCode == psrpc.Internal || errorCode == psrpc.Unavailable {
			// Temporarily overwrite the code until we support a direct SIPStatus -> psrpc.ErrorCode conversion
			errorCode = psrpc.UpstreamServerError
			if info.Status < 500 || info.Status >= 600 { // Common 6xx codes: 603 Declined, 608 Rejected
				errorCode = psrpc.UpstreamClientError
			}
		}
		result = psrpc.NewErrorf(errorCode, "call transfer failed: %w", st)
	}
	select {
	case referDone <- result:
	case <-time.After(notifyAckTimeout):
	}
}

// waitReferResult waits for the outcome of an accepted REFER: a NOTIFY carrying
// a final status, or the subscription ending before one arrives.
//
// callDone fires when the call itself ends (remote BYE, room deletion, local
// hangup). That leaves the transfer outcome unknown, which is a failure and not
// a success. A result that is already on its way wins over it, because a
// successful transfer ends this call too: our peer BYEs the original leg right
// after reporting the outcome. referDone is unbuffered, so its NOTIFY handler
// can still be parked on the handoff while the BYE is processed elsewhere.
func waitReferResult(ctx context.Context, log logger.Logger, callDone <-chan struct{}, referDone <-chan error) error {
	select {
	case <-ctx.Done():
		// Wrap ctx.Err() so callers can still tell a blown deadline from a cancel.
		return psrpc.NewErrorf(psrpc.Canceled, "refer canceled: %w", ctx.Err())
	case err := <-referDone:
		return err
	case <-callDone:
		select {
		case err := <-referDone:
			log.Infow("refer result raced call end", "error", err)
			return err
		case <-time.After(referResultGrace):
		}
		log.Infow("refer failed: call ended before transfer completed")
		return psrpc.NewError(psrpc.Aborted, errTransferCallEnded)
	}
}

func sipStatusForErrorCode(code psrpc.ErrorCode) sip.StatusCode {
	switch code {
	case psrpc.OK:
		return sip.StatusOK
	case psrpc.Canceled, psrpc.DeadlineExceeded:
		return sip.StatusRequestTimeout
	case psrpc.Unknown, psrpc.MalformedResponse, psrpc.Internal, psrpc.DataLoss:
		return sip.StatusInternalServerError
	case psrpc.InvalidArgument, psrpc.MalformedRequest:
		return sip.StatusBadRequest
	case psrpc.NotFound:
		return sip.StatusNotFound
	case psrpc.NotAcceptable:
		return sip.StatusNotAcceptable
	case psrpc.AlreadyExists, psrpc.Aborted:
		return sip.StatusConflict
	case psrpc.PermissionDenied:
		return sip.StatusForbidden
	case psrpc.ResourceExhausted:
		return sip.StatusTemporarilyUnavailable
	case psrpc.FailedPrecondition:
		return sip.StatusCallTransactionDoesNotExists
	case psrpc.OutOfRange:
		return sip.StatusRequestedRangeNotSatisfiable
	case psrpc.Unimplemented:
		return sip.StatusNotImplemented
	case psrpc.Unavailable:
		return sip.StatusServiceUnavailable
	case psrpc.Unauthenticated:
		return sip.StatusUnauthorized
	case psrpc.UpstreamServerError:
		return sip.StatusBadGateway
	case psrpc.UpstreamClientError:
		return sip.StatusTemporarilyUnavailable
	default:
		return sip.StatusInternalServerError
	}
}

func sipCodeAndMessageFromError(err error) (code sip.StatusCode, msg string) {
	code = 200
	var psrpcErr psrpc.Error
	if errors.As(err, &psrpcErr) {
		code = sipStatusForErrorCode(psrpcErr.Code())
	} else if err != nil {
		code = 500
	}

	msg = "success"
	if err != nil {
		msg = err.Error()
	}

	return code, msg
}

func setCSeq(req *sip.Request, cseq uint32) {
	h := &sip.CSeqHeader{
		MethodName: req.Method,
		SeqNo:      cseq,
	}

	req.RemoveHeader(h.Name())
	req.AppendHeader(h)
}

func ToSIPUri(ip string, u sip.Uri) *livekit.SIPUri {
	tr, _ := u.UriParams.Get("transport")
	user := u.User
	if user == "" && strings.EqualFold(u.Scheme, "tel") {
		user, _, _ = strings.Cut(u.Raw(), ";")
	}
	url := &livekit.SIPUri{
		User:      user,
		Host:      u.Host,
		Ip:        ip,
		Port:      uint32(u.Port),
		Transport: SIPTransportFrom(Transport(tr)),
	}
	return url
}

// SubscriptionState is a parsed Subscription-State header. Every NOTIFY must
// carry one, including the NOTIFYs of the subscription a REFER creates
// implicitly, but not every provider sends it.
type SubscriptionState struct {
	State   string // substate: "active", "pending", "terminated", or an extension
	Reason  string // reason param: noresource, giveup, timeout, rejected, ...
	Expires int    // expires param in seconds, 0 if absent
}

// Terminated reports whether the notifier ended the subscription, meaning no
// further NOTIFY will arrive for it.
func (s SubscriptionState) Terminated() bool {
	return s.State == "terminated"
}

func (s SubscriptionState) String() string {
	if s.State == "" {
		return "<none>"
	}
	if s.Reason == "" {
		return s.State
	}
	return s.State + ";reason=" + s.Reason
}

// ParseSubscriptionState parses a Subscription-State header value. It has no
// error return on purpose: a handleNotify error becomes a non-2xx answer to the
// NOTIFY, and an odd value in this header is no reason to reject one. An
// unrecognized state yields the zero value, which is not Terminated, so the
// transfer keeps waiting.
func ParseSubscriptionState(header string) SubscriptionState {
	list := strings.Split(header, ";")
	st := SubscriptionState{State: strings.ToLower(strings.TrimSpace(list[0]))}
	for _, line := range list[1:] {
		line = strings.TrimSpace(line)
		i := strings.Index(line, "=")
		if i < 0 {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(line[:i]))
		val := strings.TrimSpace(line[i+1:])
		switch key {
		case "reason":
			st.Reason = strings.ToLower(val)
		case "expires":
			st.Expires, _ = strconv.Atoi(val)
		}
	}
	return st
}

type ReasonHeader struct {
	Type  string
	Cause int
	Text  string
}

func (r ReasonHeader) IsZero() bool {
	return r == ReasonHeader{}
}

func (r ReasonHeader) IsNormal() bool {
	if r.IsZero() {
		return true // assume there's no specific reason
	}
	switch r.Type {
	case "q.850":
		switch r.Cause {
		case 16: // Normal call clearing
			return true
		}
	case "x.int":
		switch r.Cause {
		case 0x00:
			return true
		}
	case "release_cause":
		switch r.Cause {
		case 1:
			return true
		}
	case "sip":
		switch r.Cause {
		case 0: // not set, assume success
			return true
		case 200:
			return true
		}
	}
	return false
}

func (r ReasonHeader) String() string {
	if r.IsZero() {
		return "<none>"
	}
	text := r.Text
	if text == "" && r.Type == "q.850" {
		// Many carriers send only the cause number, so fill in the standard name.
		text = q850CauseNames[r.Cause]
	}
	if text == "" {
		return fmt.Sprintf("%s-%d", r.Type, r.Cause)
	}
	return fmt.Sprintf("%s-%d: %s", r.Type, r.Cause, text)
}

// q850CauseNames maps ITU-T Q.850 cause values to their standard names.
var q850CauseNames = map[int]string{
	1:   "Unallocated (unassigned) number",
	2:   "No route to specified transit network",
	3:   "No route to destination",
	4:   "Send special information tone",
	5:   "Misdialled trunk prefix",
	6:   "Channel unacceptable",
	7:   "Call awarded and being delivered in an established channel",
	8:   "Preemption",
	9:   "Preemption - circuit reserved for reuse",
	16:  "Normal call clearing",
	17:  "User busy",
	18:  "No user responding",
	19:  "No answer from user (user alerted)",
	20:  "Subscriber absent",
	21:  "Call rejected",
	22:  "Number changed",
	23:  "Redirection to new destination",
	25:  "Exchange routing error",
	26:  "Non-selected user clearing",
	27:  "Destination out of order",
	28:  "Invalid number format (address incomplete)",
	29:  "Facility rejected",
	30:  "Response to STATUS ENQUIRY",
	31:  "Normal, unspecified",
	34:  "No circuit/channel available",
	38:  "Network out of order",
	39:  "Permanent frame mode connection out of service",
	40:  "Permanent frame mode connection operational",
	41:  "Temporary failure",
	42:  "Switching equipment congestion",
	43:  "Access information discarded",
	44:  "Requested circuit/channel not available",
	46:  "Precedence call blocked",
	47:  "Resource unavailable, unspecified",
	49:  "Quality of service not available",
	50:  "Requested facility not subscribed",
	53:  "Outgoing calls barred within CUG",
	55:  "Incoming calls barred within CUG",
	57:  "Bearer capability not authorized",
	58:  "Bearer capability not presently available",
	62:  "Inconsistency in designated outgoing access information and subscriber class",
	63:  "Service or option not available, unspecified",
	65:  "Bearer capability not implemented",
	66:  "Channel type not implemented",
	69:  "Requested facility not implemented",
	70:  "Only restricted digital information bearer capability is available",
	79:  "Service or option not implemented, unspecified",
	81:  "Invalid call reference value",
	82:  "Identified channel does not exist",
	83:  "A suspended call exists, but this call identity does not",
	84:  "Call identity in use",
	85:  "No call suspended",
	86:  "Call having the requested call identity has been cleared",
	87:  "User not member of CUG",
	88:  "Incompatible destination",
	90:  "Non-existent CUG",
	91:  "Invalid transit network selection",
	95:  "Invalid message, unspecified",
	96:  "Mandatory information element is missing",
	97:  "Message type non-existent or not implemented",
	98:  "Message not compatible with call state or message type non-existent or not implemented",
	99:  "Information element/parameter non-existent or not implemented",
	100: "Invalid information element contents",
	101: "Message not compatible with call state",
	102: "Recovery on timer expiry",
	103: "Parameter non-existent or not implemented, passed on",
	110: "Message with unrecognized parameter, discarded",
	111: "Protocol error, unspecified",
	127: "Interworking, unspecified",
}

func ParseReasonHeader(header string) (ReasonHeader, error) {
	list := strings.Split(header, ";")
	if len(list) < 2 {
		return ReasonHeader{}, errors.New("no fields in the reason")
	}
	typ := strings.TrimSpace(list[0])
	typ = strings.ToLower(typ)
	r := ReasonHeader{Type: typ}
	var reasonCode string
	for _, line := range list[1:] {
		line = strings.TrimSpace(line)
		i := strings.Index(line, "=")
		if i < 0 {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(line[:i]))
		val := strings.TrimSpace(line[i+1:])
		switch key {
		case "cause":
			r.Cause, _ = strconv.Atoi(val)
		case "text":
			r.Text, _ = strconv.Unquote(val)
		case "description":
			if r.Text == "" {
				r.Text, _ = strconv.Unquote(val)
			}
		case "reasoncode":
			reasonCode = val
		}
	}
	switch typ {
	case "x.int":
		if r.Cause == 0 {
			if reasonCode != "" {
				v, _ := strconv.ParseUint(reasonCode, 0, 64)
				r.Cause = int(v)
			} else if r.Text != "" {
				v, err := strconv.ParseUint(r.Text, 0, 64)
				r.Cause = int(v)
				if err == nil {
					r.Text = ""
				}
			}
		}
	}
	return r, nil
}
