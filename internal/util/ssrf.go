package util

import (
	"fmt"
	"net/netip"
	"net/url"
	"os"
	"strings"
)

// privatePrefixes are the IPv4/IPv6 ranges the gateway refuses by default
// (port of utils/ssrf.ts).
var privatePrefixes = []netip.Prefix{
	netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("169.254.0.0/16"),
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("::1/128"),
	netip.MustParsePrefix("fc00::/7"),
	netip.MustParsePrefix("fe80::/10"),
}

var blockedHostnames = map[string]bool{
	"localhost":                true,
	"metadata.google.internal": true,
}

// PrivateUpstreamsAllowed reports whether the SSRF private-host check is
// relaxed. It is on by default (local/private upstreams such as Ollama or a
// service on the same box just work); set ALLOW_PRIVATE_UPSTREAMS to
// 0/false/no/off to re-enable the restriction. Truthy and unset values both
// keep it enabled.
func PrivateUpstreamsAllowed() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("ALLOW_PRIVATE_UPSTREAMS"))) {
	case "0", "false", "no", "off":
		return false
	default:
		return true
	}
}

// IsPrivateHost reports whether a hostname resolves (syntactically) to a
// private/internal target.
func IsPrivateHost(host string) bool {
	h := strings.ToLower(strings.Trim(host, "[]"))
	if h == "" {
		return false
	}
	if blockedHostnames[h] {
		return true
	}
	if strings.HasSuffix(h, ".localhost") || strings.HasSuffix(h, ".local") {
		return true
	}
	if addr, err := netip.ParseAddr(h); err == nil {
		for _, prefix := range privatePrefixes {
			if prefix.Contains(addr) {
				return true
			}
		}
		return false
	}
	return false
}

// ParseUpstreamURL parses an upstream URL and applies the checks that do not
// depend on the process environment: the scheme must be http/https and the URL
// must carry a hostname. The result can be cached for the lifetime of a config,
// unlike the private-host policy below (ALLOW_PRIVATE_UPSTREAMS can be flipped
// between requests in tests and reloaded by restarting the process).
func ParseUpstreamURL(raw string) (*url.URL, error) {
	parsed, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("invalid URL: %s", raw)
	}
	switch parsed.Scheme {
	case "http", "https":
	case "ws":
		// A WebSocket config is reached with a normal HTTP/1.1 Upgrade request,
		// so ws/wss are just http/https with the upgrade headers the tunnel
		// adds. Normalising here keeps the cached upstream URL ready to fetch.
		parsed.Scheme = "http"
	case "wss":
		parsed.Scheme = "https"
	default:
		return nil, fmt.Errorf("blocked URL scheme: %s", parsed.Scheme)
	}
	if parsed.Hostname() == "" {
		return nil, fmt.Errorf("URL has no hostname: %s", raw)
	}
	return parsed, nil
}

// CheckUpstreamHost applies the SSRF host policy to an already-parsed URL.
func CheckUpstreamHost(parsed *url.URL) error {
	host := parsed.Hostname()
	if PrivateUpstreamsAllowed() || !IsPrivateHost(host) {
		return nil
	}
	return fmt.Errorf(
		"blocked private/internal host: %s - private upstreams are allowed by default; "+
			"this gateway sets ALLOW_PRIVATE_UPSTREAMS=0, so remove it or set it to 1 "+
			"to allow local/private upstreams such as Ollama or another service on the same box.",
		host,
	)
}

// ValidateUpstreamURL parses and validates an upstream URL for SSRF safety:
// only http/https to non-private hosts is allowed unless
// ALLOW_PRIVATE_UPSTREAMS is on.
func ValidateUpstreamURL(raw string) (*url.URL, error) {
	parsed, err := ParseUpstreamURL(raw)
	if err != nil {
		return nil, err
	}
	if err := CheckUpstreamHost(parsed); err != nil {
		return nil, err
	}
	return parsed, nil
}
