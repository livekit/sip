package sip

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/livekit/protocol/rpc"
)

func TestNonStandardUsers(t *testing.T) {
	// Callee values seen in production that carriers accept. They must still be placed; the ones
	// outside the RFC 3261 user set are only logged.
	for _, tc := range []struct {
		callTo      string
		nonStandard bool
	}{
		{"to=+12012320274__this_call_id=a__b__c=None", false},
		{"+123456789,+987654321", false},
		{"(800)555-5555", false},
		{"sip:+3335557777", true},
		{"1111#0111444444", true},
	} {
		req := &rpc.InternalCreateSIPParticipantRequest{
			Address: "sip.test.com",
			Number:  "111",
			CallTo:  tc.callTo,
		}
		uri, from, to, err := buildOutboundHeaders(req, "sip.default.test")
		require.NoError(t, err, tc.callTo)
		require.Equal(t, "sip:"+tc.callTo+"@sip.test.com", uri.String())
		require.Equal(t, `From: "111" <sip:111@sip.default.test>`, from.String())
		require.Equal(t, "To: <sip:"+tc.callTo+"@sip.test.com>", to.String())
		if tc.nonStandard {
			require.Equal(t, []string{"request URI", "To"}, nonStandardUsers(uri, from, to), tc.callTo)
		} else {
			require.Empty(t, nonStandardUsers(uri, from, to), tc.callTo)
		}
	}
}

func TestIsRFC3261User(t *testing.T) {
	require.True(t, isRFC3261User(""))
	require.True(t, isRFC3261User("+1(800)555-5555;ext=1?x=y/z&a=b$,%20"))
	for _, s := range []string{"a b", "a#b", "a:b", "a@b", "a<b", "café", "a\x00b", "a\x7fb"} {
		require.False(t, isRFC3261User(s), "%q", s)
	}
}
