package sip

import (
	"errors"
	"net/netip"

	"github.com/livekit/sipgo/sip"
	"github.com/livekit/sipgo/transport"
)

var errPrivateDestination = errors.New("destination is not a public address")

// sharedAddressSpace is the carrier-grade NAT range (RFC 6598), which
// netip.Addr.IsPrivate does not cover.
var sharedAddressSpace = netip.MustParsePrefix("100.64.0.0/10")

// PrivateIPFilter refuses requests to anything but a public unicast address:
// loopback, private, link-local, shared (CGNAT), multicast and unspecified
// addresses are refused.
func PrivateIPFilter(_ *sip.Request, _ string, raddr transport.Addr) error {
	addr, _ := netip.AddrFromSlice(raddr.IP)
	if !isPublicAddr(addr) {
		return errPrivateDestination
	}
	return nil
}

func isPublicAddr(a netip.Addr) bool {
	a = a.Unmap()
	return a.IsGlobalUnicast() && !a.IsPrivate() && !sharedAddressSpace.Contains(a)
}
