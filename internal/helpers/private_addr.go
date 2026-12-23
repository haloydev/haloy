package helpers

import (
	"fmt"
	"net/netip"
	"syscall"
)

// sharedAddressSpace is the carrier-grade NAT range (RFC 6598), which
// Tailscale assigns node addresses from.
var sharedAddressSpace = netip.MustParsePrefix("100.64.0.0/10")

// IsPrivateAddr reports whether addr is not publicly routable: loopback,
// link-local, RFC 1918, IPv6 unique local, or shared address space.
func IsPrivateAddr(addr netip.Addr) bool {
	addr = addr.Unmap()
	return addr.IsLoopback() || addr.IsLinkLocalUnicast() || addr.IsPrivate() || sharedAddressSpace.Contains(addr)
}

// RequirePrivateAddr is a net.Dialer Control function for plain HTTP
// connections that carry the API token. It runs after name resolution, so it
// also covers host names that resolve to a public address.
func RequirePrivateAddr(_, address string, _ syscall.RawConn) error {
	addrPort, err := netip.ParseAddrPort(address)
	if err != nil {
		return fmt.Errorf("invalid address %q: %w", address, err)
	}
	if !IsPrivateAddr(addrPort.Addr()) {
		return fmt.Errorf("refusing to send the API token over plain HTTP to public address %s; remove 'http://' from the server address to use HTTPS", addrPort.Addr())
	}
	return nil
}
