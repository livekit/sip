package sip

import (
	"context"
	"strings"
	"unicode"

	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/livekit/roomrpc/siprpc"
	"github.com/livekit/psrpc"
	lksdk "github.com/livekit/server-sdk-go/v2"
	"github.com/livekit/sipgo/sip"
)

// getHeadersIgnore is a set of header that are filtered out of the participant RPC response.
var getHeadersIgnore = map[string]struct{}{
	"route":               {},
	"record-route":        {},
	"via":                 {},
	"supported":           {},
	"accept":              {},
	"allow":               {},
	"allow-events":        {},
	"content-type":        {},
	"content-length":      {},
	"content-encoding":    {},
	"content-disposition": {},
	"cseq":                {},
	"event":               {},
	"expires":             {},
	"session-expires":     {},
	"min-se":              {},
	"max-forwards":        {},
}

func rpcGetHeaders(ctx context.Context, cc Signaling, r *siprpc.GetRemoteHeadersV1Request) (*siprpc.GetRemoteHeadersV1Response, error) {
	var (
		only map[string]struct{}
		skip map[string]struct{}
	)
	if list := r.Include; len(list) != 0 {
		only = make(map[string]struct{}, len(list))
		for _, h := range list {
			only[strings.ToLower(h)] = struct{}{}
		}
	}
	if list := r.Exclude; len(list) != 0 {
		skip = make(map[string]struct{}, len(list))
		for _, h := range list {
			skip[strings.ToLower(h)] = struct{}{}
		}
	}
	out := make(map[string]string)
	for _, h := range cc.RemoteHeaders() {
		name := strings.ToLower(h.Name())
		if _, ok := getHeadersIgnore[name]; ok {
			continue
		}
		if _, ok := skip[name]; ok {
			continue
		}
		if _, ok := only[name]; !ok && only != nil {
			continue
		}
		out[h.Name()] = h.Value()
	}
	return &siprpc.GetRemoteHeadersV1Response{
		Headers: out,
	}, nil
}

func rpcEndCall(ctx context.Context, call CallInterface, r *siprpc.EndCallV1Request) (*siprpc.EndCallV1Response, error) {
	err := call.EndCall(ctx, r.Headers)
	if err != nil {
		return nil, err
	}
	return &siprpc.EndCallV1Response{}, nil
}

// SendInfoOptions are the agent-provided parameters of the lk.sip.SendInfo RPC.
type SendInfoOptions struct {
	ContentType string            // Content-Type of the INFO body; required
	Body        []byte            // INFO body, at most maxInfoBodySize
	Headers     map[string]string // extra headers; none of infoReservedHeaders
}

func rpcSendInfo(ctx context.Context, call CallInterface, r *siprpc.SendInfoV1Request) (*siprpc.SendInfoV1Response, error) {
	contentType := r.GetContentType()
	if contentType == "" {
		return nil, psrpc.NewErrorf(psrpc.InvalidArgument, "content_type is required")
	}
	if strings.ContainsFunc(contentType, unicode.IsControl) {
		// The content type goes into a SIP header verbatim; control characters
		// would allow header injection.
		return nil, psrpc.NewErrorf(psrpc.InvalidArgument, "content_type must not contain control characters")
	}
	if len(r.GetBody()) > maxInfoRPCBodySize {
		return nil, psrpc.NewErrorf(psrpc.InvalidArgument, "body must not exceed %d bytes over the room RPC, got %d", maxInfoRPCBodySize, len(r.GetBody()))
	}
	for k, v := range r.GetHeaders() {
		if _, ok := infoReservedHeaders[strings.ToLower(k)]; ok {
			return nil, psrpc.NewErrorf(psrpc.InvalidArgument, "header %q is managed by the service and cannot be set", k)
		}
		if strings.ContainsFunc(k, unicode.IsControl) || strings.ContainsFunc(v, unicode.IsControl) {
			// Header names and values go into the SIP message verbatim; control
			// characters would allow header injection.
			return nil, psrpc.NewErrorf(psrpc.InvalidArgument, "header %q must not contain control characters", k)
		}
	}
	resp, err := call.SendInfo(ctx, SendInfoOptions{
		ContentType: contentType,
		Body:        r.GetBody(),
		Headers:     r.GetHeaders(),
	})
	if err != nil {
		return nil, err
	}
	// Any final status is the peer's answer to the INFO and goes back to the
	// caller as data, not as an RPC error. The body is truncated to the RPC
	// limit so the status and reason still reach the agent when the peer's
	// reply is oversized.
	body := resp.Body()
	if len(body) > maxInfoRPCBodySize {
		body = body[:maxInfoRPCBodySize]
	}
	return &siprpc.SendInfoV1Response{
		StatusCode: livekit.SIPStatusCode(resp.StatusCode),
		Reason:     resp.Reason,
		Body:       body,
	}, nil
}

func registerSignalingRPC(r RoomInterface, cc Signaling) error {
	err := lksdk.RegisterRPCMethodJSON(r, "lk.sip.GetRemoteHeaders", func(ctx context.Context, r *siprpc.GetRemoteHeadersV1Request) (*siprpc.GetRemoteHeadersV1Response, error) {
		return rpcGetHeaders(ctx, cc, r)
	})
	if err != nil {
		return err
	}
	return nil
}

type CallInterface interface {
	EndCall(ctx context.Context, headers map[string]string) error
	// SendInfo sends an in-dialog INFO and waits for the peer's final
	// response, which it returns for any status. It fails only if the call
	// has no established dialog or the INFO got no final response.
	SendInfo(ctx context.Context, opts SendInfoOptions) (*sip.Response, error)
}

func registerCallRPC(r RoomInterface, call CallInterface) error {
	err := lksdk.RegisterRPCMethodJSON(r, "lk.sip.EndCall", func(ctx context.Context, r *siprpc.EndCallV1Request) (*siprpc.EndCallV1Response, error) {
		return rpcEndCall(ctx, call, r)
	})
	if err != nil {
		return err
	}
	return lksdk.RegisterRPCMethodJSON(r, "lk.sip.SendInfo", func(ctx context.Context, r *siprpc.SendInfoV1Request) (*siprpc.SendInfoV1Response, error) {
		return rpcSendInfo(ctx, call, r)
	})
}
