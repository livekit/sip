package sip

import (
	"net"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/livekit/sipgo"
	"github.com/livekit/sipgo/sip"
	"github.com/livekit/sipgo/transport"
)

func TestPrivateIPFilter(t *testing.T) {
	for _, tc := range []struct {
		addr    string
		allowed bool
	}{
		{"203.0.113.10", true}, // documentation ranges count as global unicast
		{"8.8.8.8", true},
		{"2001:4860:4860::8888", true},
		{"127.0.0.1", false},
		{"::1", false},
		{"::ffff:127.0.0.1", false},
		{"10.1.2.3", false},
		{"172.16.0.1", false},
		{"192.168.1.1", false},
		{"100.64.0.1", false},
		{"169.254.169.254", false},
		{"fe80::1", false},
		{"fd00::1", false},
		{"0.0.0.0", false},
		{"::", false},
		{"224.0.0.1", false},
		{"ff02::1", false},
		{"255.255.255.255", false},
	} {
		t.Run(tc.addr, func(t *testing.T) {
			err := PrivateIPFilter(nil, "udp", transport.Addr{IP: net.ParseIP(tc.addr), Port: 5060})
			if tc.allowed {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, errPrivateDestination)
			}
		})
	}
}

func TestPrivateIPFilterInvalidIP(t *testing.T) {
	require.ErrorIs(t, PrivateIPFilter(nil, "udp", transport.Addr{Port: 5060}), errPrivateDestination)
}

func TestPrivateIPFilterRefusesRequest(t *testing.T) {
	ua, err := sipgo.NewUA(sipgo.WithUserAgentRequestFilter(PrivateIPFilter))
	require.NoError(t, err)
	t.Cleanup(func() { _ = ua.Close() })
	cli, err := sipgo.NewClient(ua)
	require.NoError(t, err)

	req := sip.NewRequest(sip.OPTIONS, sip.Uri{Scheme: "sip", Host: "127.0.0.1", Port: 2019})
	_, err = cli.TransactionRequest(req)
	require.ErrorIs(t, err, transport.ErrDestinationRefused)
	require.ErrorIs(t, err, errPrivateDestination)
}
