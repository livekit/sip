package sip

import "strconv"

const (
	signalLoggingFeatureFlag        = "sip.signal_logging"
	outboundRouteHeadersFeatureFlag = "sip.outbound_route_headers"
	lateOfferFeatureFlag            = "sip.late_offer"
	outboundPreferSRVFeatureFlag    = "sip.outbound_prefer_srv"
	// videoFeatureFlag turns SIP video on ("true") or off ("false") for a call, overriding config.
	videoFeatureFlag = "sip.video"
)

// featureFlagEnabled reports whether a boolean feature flag is set to true.
// Missing or unparsable values count as disabled.
func featureFlagEnabled(flags map[string]string, flag string) bool {
	enabled, _ := strconv.ParseBool(flags[flag])
	return enabled
}
