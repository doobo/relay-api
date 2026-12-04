package util

import "testing"

// TestParseUpstreamURLSchemes locks the ws/wss normalisation: a WebSocket
// config is reached with a normal HTTP upgrade, so the cached fetch URL must
// be http/https while every other non-HTTP scheme stays rejected.
func TestParseUpstreamURLSchemes(t *testing.T) {
	tests := []struct {
		raw    string
		scheme string
		ok     bool
	}{
		{raw: "http://example.com/ws", scheme: "http", ok: true},
		{raw: "https://example.com/ws", scheme: "https", ok: true},
		{raw: "ws://example.com/ws", scheme: "http", ok: true},
		{raw: "wss://example.com/ws", scheme: "https", ok: true},
		{raw: "ftp://example.com/file", ok: false},
		{raw: "http:///no-host", ok: false},
	}
	for _, test := range tests {
		parsed, err := ParseUpstreamURL(test.raw)
		if test.ok {
			if err != nil {
				t.Fatalf("ParseUpstreamURL(%q): %v", test.raw, err)
			}
			if parsed.Scheme != test.scheme {
				t.Fatalf("ParseUpstreamURL(%q) scheme = %q, want %q", test.raw, parsed.Scheme, test.scheme)
			}
			continue
		}
		if err == nil {
			t.Fatalf("ParseUpstreamURL(%q) = %+v, want error", test.raw, parsed)
		}
	}
}
