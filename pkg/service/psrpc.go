package service

import (
	"context"
	"fmt"

	"github.com/livekit/protocol/logger"
	"github.com/livekit/protocol/rpc"
	"github.com/livekit/psrpc"

	"github.com/livekit/sip/pkg/sip"
)

func GetAuthCredentials(ctx context.Context, psrpcClient rpc.IOInfoSIPClient, call *rpc.SIPCall) (sip.AuthInfo, error) {
	ctx, span := sip.Tracer.Start(ctx, "service.GetAuthCredentials")
	defer span.End()
	resp, err := psrpcClient.GetSIPTrunkAuthentication(ctx, &rpc.GetSIPTrunkAuthenticationRequest{
		Call: call,

		SipCallId:  call.LkCallId,
		From:       call.From.User,
		FromHost:   call.From.Host,
		To:         call.To.User,
		ToHost:     call.To.Host,
		SrcAddress: call.SourceIp,
	})

	if err != nil {
		if code, ok := psrpc.GetErrorCode(err); ok && isAuthRejectionCode(code) {
			logger.GetLogger().Warnw("auth service returned a rejection as an error", err,
				"callID", call.LkCallId, "code", code)
			return sip.AuthInfo{Result: sip.AuthRejectedAsError}, nil
		}
		return sip.AuthInfo{}, err
	}

	if resp.ErrorCode != rpc.SIPTrunkAuthenticationError_SIP_TRUNK_AUTH_ERROR_NONE {
		var authResult sip.AuthResult
		switch resp.ErrorCode {
		case rpc.SIPTrunkAuthenticationError_SIP_TRUNK_AUTH_ERROR_QUOTA_EXCEEDED:
			authResult = sip.AuthQuotaExceeded
		case rpc.SIPTrunkAuthenticationError_SIP_TRUNK_AUTH_ERROR_NO_TRUNK_FOUND:
			authResult = sip.AuthNoTrunkFound
		case rpc.SIPTrunkAuthenticationError_SIP_TRUNK_AUTH_ERROR_ROUTE_NOT_ALLOWED:
			authResult = sip.AuthRouteNotAllowed
		default:
			authResult = sip.AuthFailureOther
		}
		return sip.AuthInfo{
			ProjectID:     resp.ProjectId,
			Result:        authResult,
			ProviderInfo:  resp.ProviderInfo,
			Observability: resp.Observability,
		}, nil
	}

	if resp.Drop {
		return sip.AuthInfo{
			ProjectID:     resp.ProjectId,
			Result:        sip.AuthDrop,
			ProviderInfo:  resp.ProviderInfo,
			Observability: resp.Observability,
		}, nil
	}
	if resp.Username != "" && resp.Password != "" {
		return sip.AuthInfo{
			ProjectID: resp.ProjectId,
			TrunkID:   resp.SipTrunkId,
			Result:    sip.AuthPassword,
			Auth: sip.InboundAuth{
				Username: resp.Username,
				Password: resp.Password,
				Realm:    resp.Realm,
			},
			ProviderInfo:  resp.ProviderInfo,
			Observability: resp.Observability,
		}, nil
	}
	return sip.AuthInfo{
		ProjectID:     resp.ProjectId,
		TrunkID:       resp.SipTrunkId,
		Result:        sip.AuthAccept,
		ProviderInfo:  resp.ProviderInfo,
		Observability: resp.Observability,
	}, nil
}

// isAuthRejectionCode reports whether a psrpc code describes a decision about the request rather
// than an auth service availability issue.
func isAuthRejectionCode(code psrpc.ErrorCode) bool {
	switch code {
	case psrpc.InvalidArgument, psrpc.FailedPrecondition, psrpc.PermissionDenied,
		psrpc.Unauthenticated, psrpc.NotFound:
		return true
	}
	return false
}

func DispatchCall(ctx context.Context, psrpcClient rpc.IOInfoSIPClient, log logger.Logger, info *sip.CallInfo) sip.CallDispatch {
	ctx, span := sip.Tracer.Start(ctx, "service.DispatchCall")
	defer span.End()
	resp, err := psrpcClient.EvaluateSIPDispatchRules(ctx, &rpc.EvaluateSIPDispatchRulesRequest{
		SipTrunkId: info.TrunkID,
		Call:       info.Call,
		Pin:        info.Pin,
		NoPin:      info.NoPin,

		SipCallId:     info.Call.LkCallId,
		CallingNumber: info.Call.From.User,
		CallingHost:   info.Call.From.Host,
		CalledNumber:  info.Call.To.User,
		CalledHost:    info.Call.To.Host,
		SrcAddress:    info.Call.SourceIp,

		ExtraAttributes: info.ExtraAttributes,
	})

	if err != nil {
		log.Warnw("SIP handle dispatch rule error", err)
		return sip.CallDispatch{Result: sip.DispatchServiceUnavailable}
	}
	resp.Upgrade()
	switch resp.Result {
	default:
		log.Errorw("SIP handle dispatch rule error", fmt.Errorf("unexpected dispatch result: %v", resp.Result))
		return sip.CallDispatch{
			ProjectID: resp.ProjectId,
			TrunkID:   resp.SipTrunkId,
			Result:    sip.DispatchNoRuleReject,
		}
	case rpc.SIPDispatchResult_LEGACY_ACCEPT_OR_PIN:
		if resp.RequestPin {
			return sip.CallDispatch{
				ProjectID:      resp.ProjectId,
				TrunkID:        resp.SipTrunkId,
				DispatchRuleID: resp.SipDispatchRuleId,
				Result:         sip.DispatchRequestPin,
				MediaConfig:    resp.Media,
			}
		}
		// TODO: finally deprecate and drop
		return sip.CallDispatch{
			ProjectID: resp.ProjectId,
			Result:    sip.DispatchAccept,
			Room: sip.RoomConfig{
				WsUrl:    resp.WsUrl,
				Token:    resp.Token,
				RoomName: resp.RoomName,
				Participant: sip.ParticipantConfig{
					Identity:   resp.ParticipantIdentity,
					Name:       resp.ParticipantName,
					Metadata:   resp.ParticipantMetadata,
					Attributes: resp.ParticipantAttributes,
				},
				RoomPreset: resp.RoomPreset,
				RoomConfig: resp.RoomConfig,
			},
			TrunkID:              resp.SipTrunkId,
			DispatchRuleID:       resp.SipDispatchRuleId,
			Headers:              resp.Headers,
			IncludeHeaders:       resp.IncludeHeaders,
			HeadersToAttributes:  resp.HeadersToAttributes,
			AttributesToHeaders:  resp.AttributesToHeaders,
			EnabledFeatures:      resp.EnabledFeatures,
			RingingTimeout:       resp.RingingTimeout.AsDuration(),
			RingingTimeoutStatus: resp.RingingTimeoutStatus,
			MaxCallDuration:      resp.MaxCallDuration.AsDuration(),
			MediaConfig:          resp.Media,
		}
	case rpc.SIPDispatchResult_ACCEPT:
		return sip.CallDispatch{
			ProjectID: resp.ProjectId,
			Result:    sip.DispatchAccept,
			Room: sip.RoomConfig{
				WsUrl:    resp.WsUrl,
				Token:    resp.Token,
				RoomName: resp.RoomName,
				Participant: sip.ParticipantConfig{
					Identity:   resp.ParticipantIdentity,
					Name:       resp.ParticipantName,
					Metadata:   resp.ParticipantMetadata,
					Attributes: resp.ParticipantAttributes,
				},
				RoomPreset: resp.RoomPreset,
				RoomConfig: resp.RoomConfig,
			},
			TrunkID:              resp.SipTrunkId,
			DispatchRuleID:       resp.SipDispatchRuleId,
			Headers:              resp.Headers,
			IncludeHeaders:       resp.IncludeHeaders,
			HeadersToAttributes:  resp.HeadersToAttributes,
			AttributesToHeaders:  resp.AttributesToHeaders,
			EnabledFeatures:      resp.EnabledFeatures,
			FeatureFlags:         resp.FeatureFlags,
			RingingTimeout:       resp.RingingTimeout.AsDuration(),
			RingingTimeoutStatus: resp.RingingTimeoutStatus,
			MaxCallDuration:      resp.MaxCallDuration.AsDuration(),
			MediaConfig:          resp.Media,
		}
	case rpc.SIPDispatchResult_REQUEST_PIN:
		return sip.CallDispatch{
			ProjectID:    resp.ProjectId,
			Result:       sip.DispatchRequestPin,
			TrunkID:      resp.SipTrunkId,
			FeatureFlags: resp.FeatureFlags,
			MediaConfig:  resp.Media,
		}
	case rpc.SIPDispatchResult_REJECT:
		return sip.CallDispatch{
			ProjectID: resp.ProjectId,
			Result:    sip.DispatchNoRuleReject,
			TrunkID:   resp.SipTrunkId,
		}
	case rpc.SIPDispatchResult_DROP:
		return sip.CallDispatch{
			ProjectID: resp.ProjectId,
			Result:    sip.DispatchNoRuleDrop,
			TrunkID:   resp.SipTrunkId,
		}
	}
}
