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

package gatekeeper

import (
	"context"
	"net/netip"
	"time"

	"github.com/livekit/sip/pkg/h323/h225"
)

// Admission: registered endpoints may call rooms. Their ARQ is admitted, pointing them at our
// own call signalling port, and remembered so the Setup that follows can be matched to the
// registered endpoint that placed it.

const (
	admissionTTL       = 2 * time.Minute
	admissionCacheSize = 10000
	// defaultBandwidth is granted when an ARQ asks for none (100 bit/s units: 1.28 Mbit/s).
	defaultBandwidth = 12800
)

type admission struct {
	EndpointID string
	Extension  string
	Source     netip.Addr
	Dialed     []string
}

// Caller is a registered endpoint placing a call.
type Caller struct {
	EndpointID string
	Extension  string
	Username   string
}

// CallSignalAddress is where admitted calls are sent.
func (s *Server) CallSignalAddress() netip.AddrPort {
	s.mu.Lock()
	defer s.mu.Unlock()
	return netip.AddrPortFrom(s.rasAddr.Addr(), uint16(s.conf.CallPort))
}

func (s *Server) onARQ(ctx context.Context, m *h225.AdmissionRequest, raw []byte, src netip.AddrPort) h225.Message {
	log := s.log.WithValues("source", src.String(), "endpointID", m.EndpointID, "dialed", aliasStrings(m.DestinationInfo))
	arj := func(reason int) h225.Message {
		return &h225.AdmissionReject{RequestSeqNum: m.RequestSeqNum, Reason: reason}
	}
	if m.AnswerCall {
		// Endpoints may answer the calls we place to them, and only those.
		epID, ok := s.placed.Get(m.CallIdentifier)
		if !ok || epID != m.EndpointID {
			log.Infow("ARQ to answer a call we did not place, refused")
			return arj(h225.ARJRequestDenied)
		}
		log.Debugw("H.323 answer admitted")
		return &h225.AdmissionConfirm{
			RequestSeqNum:      m.RequestSeqNum,
			BandWidth:          grantedBandwidth(m),
			CallModel:          h225.CallModelDirect,
			DestCallSignalAddr: h225.NewTransportAddress(s.CallSignalAddress()),
		}
	}
	if s.conf.DisableCalls {
		log.Infow("ARQ refused: H.323 calls are disabled")
		return arj(h225.ARJRequestDenied)
	}
	ep, err := s.eps.Get(ctx, m.EndpointID, s.now())
	if err != nil {
		log.Warnw("cannot read H.323 endpoint", err)
		return arj(h225.ARJResourceUnavailable)
	}
	if ep == nil {
		log.Infow("ARQ from an endpoint that is not registered")
		return arj(h225.ARJCallerNotRegistered)
	}
	log = log.WithValues("extension", ep.Extension)
	if ep.Mechanism != "" || len(m.CryptoTokens) > 0 {
		auth := s.authenticate(ctx, log, m.CryptoTokens, raw, src, ep.Username, "")
		switch {
		case auth.lookupE:
			return arj(h225.ARJResourceUnavailable)
		case auth.reject != "" || (ep.Mechanism != "" && !auth.verified):
			return arj(h225.ARJSecurityDenial)
		}
	}
	bw := grantedBandwidth(m)
	dialed := make([]string, 0, len(m.DestinationInfo))
	for _, a := range m.DestinationInfo {
		dialed = append(dialed, a.Value)
	}
	s.admitted.Add(m.CallIdentifier, admission{EndpointID: ep.ID, Extension: ep.Extension, Source: src.Addr(), Dialed: dialed})
	dst := s.CallSignalAddress()
	log.Infow("H.323 call admitted", "callSignal", dst.String(), "bandwidth", bw)
	return &h225.AdmissionConfirm{
		RequestSeqNum:      m.RequestSeqNum,
		BandWidth:          bw,
		CallModel:          h225.CallModelDirect,
		DestCallSignalAddr: h225.NewTransportAddress(dst),
	}
}

// grantedBandwidth is the bandwidth an ARQ gets: what it asks for, or the default.
func grantedBandwidth(m *h225.AdmissionRequest) uint32 {
	if m.BandWidth == 0 {
		return defaultBandwidth
	}
	return m.BandWidth
}

func (s *Server) onDRQ(m *h225.DisengageRequest, src netip.AddrPort) h225.Message {
	s.admitted.Remove(m.CallIdentifier)
	s.placed.Remove(m.CallIdentifier)
	s.log.Debugw("H.323 call disengaged", "source", src.String(), "endpointID", m.EndpointID, "reason", m.Reason)
	return &h225.DisengageConfirm{RequestSeqNum: m.RequestSeqNum}
}

func (s *Server) onBRQ(m *h225.BandwidthRequest) h225.Message {
	return &h225.BandwidthConfirm{RequestSeqNum: m.RequestSeqNum, BandWidth: m.BandWidth}
}

// CallerOf identifies the registered endpoint placing a call whose Setup came from src: by the
// call's admission, or by the endpoint identifier in the Setup. Calls from anyone else are
// refused.
func (s *Server) CallerOf(ctx context.Context, src netip.Addr, callID h225.GUID, endpointID string) (Caller, bool) {
	src = src.Unmap()
	if a, ok := s.admitted.Get(callID); ok && a.Source == src {
		ep, err := s.eps.Get(ctx, a.EndpointID, s.now())
		if err == nil && ep != nil {
			return Caller{EndpointID: ep.ID, Extension: ep.Extension, Username: ep.Username}, true
		}
	}
	if endpointID != "" {
		ep, err := s.eps.Get(ctx, endpointID, s.now())
		if err == nil && ep != nil {
			if a, err := netip.ParseAddrPort(ep.Source); err == nil && a.Addr().Unmap() == src {
				return Caller{EndpointID: ep.ID, Extension: ep.Extension, Username: ep.Username}, true
			}
		}
	}
	return Caller{}, false
}
