package helpers

import (
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"strings"
)

const plainHTTPPrefix = "http://"

// NormalizeServerURL normalizes a server address to the form used for storage
// and lookups: host[:port]. HTTPS is implied, so an explicit http:// is kept,
// except for localhost, which always uses HTTP.
func NormalizeServerURL(rawURL string) (string, error) {
	// If no protocol specified, assume https://
	if !strings.Contains(rawURL, "://") {
		rawURL = "https://" + rawURL
	}

	parsed, err := url.Parse(rawURL)
	if err != nil {
		return "", fmt.Errorf("invalid URL: %w", err)
	}

	switch parsed.Scheme {
	case "https":
		return parsed.Host, nil
	case "http":
		if parsed.Host == "" || isLocalHostPort(parsed.Host) {
			return parsed.Host, nil
		}
		return plainHTTPPrefix + parsed.Host, nil
	default:
		return "", fmt.Errorf("invalid URL: unsupported scheme %q, use https or http", parsed.Scheme)
	}
}

// BuildServerURL constructs the full URL for API calls from a normalized
// server address.
func BuildServerURL(normalizedURL string) string {
	if strings.HasPrefix(normalizedURL, plainHTTPPrefix) {
		return normalizedURL
	}
	// Default to HTTPS for API calls, HTTP for localhost
	if IsLocalhost(normalizedURL) {
		return plainHTTPPrefix + normalizedURL
	}
	return "https://" + normalizedURL
}

// IsLocalhost checks if the given server URL refers to the local machine.
// It handles various formats: with/without port, IPv4, IPv6.
func IsLocalhost(serverURL string) bool {
	normalized, err := NormalizeServerURL(serverURL)
	if err != nil {
		return false
	}
	return isLocalHostPort(strings.TrimPrefix(normalized, plainHTTPPrefix))
}

func isLocalHostPort(hostPort string) bool {
	host := hostPort
	// Handle host:port format (works for both IPv4 and IPv6)
	if h, _, err := net.SplitHostPort(hostPort); err == nil {
		host = h
	}

	// Remove brackets from IPv6 (e.g., "[::1]" -> "::1")
	host = strings.Trim(host, "[]")

	return host == "localhost" || host == "127.0.0.1" || host == "::1"
}

// ValidateServerAddress checks that a normalized server address is a domain or
// IP address with an optional port. Plain HTTP to a public IP is rejected here
// for an early error; RequirePrivateAddr enforces it for every connection.
func ValidateServerAddress(normalizedURL string) error {
	hostPort, plainHTTP := strings.CutPrefix(normalizedURL, plainHTTPPrefix)

	host := hostPort
	if h, port, err := net.SplitHostPort(hostPort); err == nil {
		if err := ValidatePort(port); err != nil {
			return fmt.Errorf("invalid port %q: %w", port, err)
		}
		host = h
	} else if inner, ok := strings.CutPrefix(hostPort, "["); ok {
		host = strings.TrimSuffix(inner, "]")
	} else if strings.Contains(hostPort, ":") {
		return fmt.Errorf("invalid address %q: put IPv6 addresses in brackets, e.g. [fd00::1]:9922", hostPort)
	}

	addr, err := netip.ParseAddr(host)
	if err != nil {
		return IsValidDomain(host)
	}
	if plainHTTP && !IsPrivateAddr(addr) {
		return fmt.Errorf("%s is a public address; plain HTTP is only allowed for private addresses, such as a VPN", addr)
	}
	return nil
}
