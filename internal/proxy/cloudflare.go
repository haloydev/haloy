package proxy

import (
	"net/http"
	"net/netip"
	"strings"
)

// Cloudflare's published origin peers. Update from both lists together:
// https://www.cloudflare.com/ips-v4/ and https://www.cloudflare.com/ips-v6/
var cloudflareNetworks = []netip.Prefix{
	netip.MustParsePrefix("173.245.48.0/20"),
	netip.MustParsePrefix("103.21.244.0/22"),
	netip.MustParsePrefix("103.22.200.0/22"),
	netip.MustParsePrefix("103.31.4.0/22"),
	netip.MustParsePrefix("141.101.64.0/18"),
	netip.MustParsePrefix("108.162.192.0/18"),
	netip.MustParsePrefix("190.93.240.0/20"),
	netip.MustParsePrefix("188.114.96.0/20"),
	netip.MustParsePrefix("197.234.240.0/22"),
	netip.MustParsePrefix("198.41.128.0/17"),
	netip.MustParsePrefix("162.158.0.0/15"),
	netip.MustParsePrefix("104.16.0.0/13"),
	netip.MustParsePrefix("104.24.0.0/14"),
	netip.MustParsePrefix("172.64.0.0/13"),
	netip.MustParsePrefix("131.0.72.0/22"),
	netip.MustParsePrefix("2400:cb00::/32"),
	netip.MustParsePrefix("2606:4700::/32"),
	netip.MustParsePrefix("2803:f800::/32"),
	netip.MustParsePrefix("2405:b500::/32"),
	netip.MustParsePrefix("2405:8100::/32"),
	netip.MustParsePrefix("2a06:98c0::/29"),
	netip.MustParsePrefix("2c0f:f248::/32"),
}

// Called only after authenticating the client certificate. RemoteAddr is the
// actual socket peer and stays unchanged for access logging.
func validateCloudflareRequest(r *http.Request) bool {
	peer, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil || peer.Addr().Zone() != "" {
		return false
	}
	values := r.Header.Values("CF-Connecting-IP")
	if len(values) != 1 {
		return false
	}
	visitor, err := netip.ParseAddr(values[0])
	if err != nil || visitor.Zone() != "" {
		return false
	}
	for _, network := range cloudflareNetworks {
		if network.Contains(peer.Addr().Unmap()) {
			r.Header.Set("CF-Connecting-IP", visitor.Unmap().String())
			return true
		}
	}
	return false
}

// Also remove underscore variants, which some backends normalize to the
// same name. Rebuild authoritative forwarding headers after this step.
func stripVisitorHeaders(h http.Header) {
	for key := range h {
		name := http.CanonicalHeaderKey(strings.ReplaceAll(key, "_", "-"))
		switch name {
		case "Forwarded", "Cf-Connecting-Ip", "Cf-Connecting-Ipv6", "Cf-Pseudo-Ipv4",
			"True-Client-Ip", "Client-Ip", "X-Client-Ip", "X-Cluster-Client-Ip",
			"X-Original-Forwarded-For", "Fastly-Client-Ip", "X-Forwarded-For",
			"X-Forwarded-Host", "X-Forwarded-Proto", "X-Forwarded-Ip",
			"X-Real-Ip", "X-Envoy-External-Address":
			delete(h, key)
		}
	}
}
