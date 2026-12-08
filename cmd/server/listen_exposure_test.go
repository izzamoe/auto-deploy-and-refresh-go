package main

import (
	"net"
	"testing"
)

// 003 FR-065 (LV-01, LV-02): the server warns at start, and the detailed agent context
// reports it, when it listens on a non-loopback address although TRUSTED_PROXY_CIDRS says
// a proxy sits in front of it: a client can reach the port directly and forge the headers
// that the proxy would set.

func cidrs(t *testing.T, list ...string) []*net.IPNet {
	t.Helper()
	var out []*net.IPNet
	for _, c := range list {
		_, n, err := net.ParseCIDR(c)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, n)
	}
	return out
}

func TestListenExposure(t *testing.T) {
	trusted := cidrs(t, "127.0.0.1/32")
	for _, tc := range []struct {
		name    string
		addr    string
		trusted []*net.IPNet
		want    bool
	}{
		{"wildcard with a trusted proxy", ":9000", trusted, true},
		{"all interfaces with a trusted proxy", "0.0.0.0:9000", trusted, true},
		{"v6 wildcard with a trusted proxy", "[::]:9000", trusted, true},
		{"public address with a trusted proxy", "203.0.113.7:9000", trusted, true},
		{"loopback with a trusted proxy", "127.0.0.1:9000", trusted, false},
		{"v6 loopback with a trusted proxy", "[::1]:9000", trusted, false},
		{"localhost with a trusted proxy", "localhost:9000", trusted, false},
		{"wildcard without a proxy configured", ":9000", nil, false},
		{"garbage address", "not an address", trusted, false},
	} {
		if got := listenExposed(tc.addr, tc.trusted); got != tc.want {
			t.Errorf("%s: listenExposed(%q) = %v, want %v", tc.name, tc.addr, got, tc.want)
		}
	}
}
