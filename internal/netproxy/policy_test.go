package netproxy

import (
	"net/netip"
	"testing"
)

func TestRuleSetCheck(t *testing.T) {
	tests := []struct {
		allow   []string
		host    string
		port    int
		allowed bool
	}{
		{[]string{"api.anthropic.com"}, "api.anthropic.com", 443, true},
		{[]string{"api.anthropic.com"}, "api.anthropic.com", 80, true},
		{[]string{"api.anthropic.com"}, "api.anthropic.com", 8443, false},
		{[]string{"API.Anthropic.com."}, normalizeHost("Api.ANTHROPIC.com."), 443, true},
		{[]string{"api.anthropic.com"}, "x.api.anthropic.com", 443, false},
		{[]string{"api.anthropic.com"}, "anthropic.com", 443, false},
		{[]string{"*.example.com"}, "a.example.com", 443, true},
		{[]string{"*.example.com"}, "a.b.example.com", 80, true},
		{[]string{"*.example.com"}, "example.com", 443, false},
		{[]string{"*.example.com"}, "badexample.com", 443, false},
		{[]string{"*.example.com"}, "a.example.com", 22, false},
		{[]string{"*.example.com:8443"}, "a.example.com", 8443, true},
		{[]string{"*.example.com:8443"}, "a.example.com", 443, false},
		{[]string{"host.test:8443"}, "host.test", 8443, true},
		{[]string{"host.test:8443"}, "host.test", 443, false},
		{[]string{"10.1.2.3"}, "10.1.2.3", 443, true},
		{[]string{"10.1.2.3"}, "10.1.2.4", 443, false},
		{[]string{"10.1.2.3:8080"}, "10.1.2.3", 8080, true},
		{[]string{"localhost"}, "127.0.0.1", 443, false},
		{[]string{"*.example.com"}, "1.2.3.4", 443, false},
		{[]string{"[::1]:8080"}, "::1", 8080, true},
		{[]string{"::1"}, "::1", 443, true},
		{[]string{"127.0.0.1"}, "::ffff:127.0.0.1", 443, true},
		{[]string{"api.anthropic.com"}, "api.anthropic.com\x00.evil", 443, false},
		{nil, "api.anthropic.com", 443, false},
	}
	for _, tt := range tests {
		rules, err := compile(tt.allow)
		if err != nil {
			t.Fatalf("compile(%q) error %v", tt.allow, err)
		}
		reason := rules.check(tt.host, tt.port)
		if got := reason == ""; got != tt.allowed {
			t.Errorf("compile(%q).check(%q, %d) = %q, want allowed %v", tt.allow, tt.host, tt.port, reason, tt.allowed)
		}
	}
}

func TestCompileRejectsBadEntries(t *testing.T) {
	for _, entry := range []string{"", "*", "*.", "a b", "host:0", "host:99999", "host:x", "fe80::1%en0", "a..b", "*.*.example.com", "ex*ample.com"} {
		if _, err := compile([]string{entry}); err == nil {
			t.Errorf("compile(%q) error = nil, want an error", entry)
		}
	}
}

func TestPublicAddr(t *testing.T) {
	tests := []struct {
		ip     string
		public bool
	}{
		{"1.1.1.1", true},
		{"2606:4700:4700::1111", true},
		{"127.0.0.1", false},
		{"10.0.0.1", false},
		{"172.16.5.4", false},
		{"192.168.1.1", false},
		{"169.254.169.254", false},
		{"100.64.0.1", false},
		{"0.0.0.0", false},
		{"224.0.0.1", false},
		{"255.255.255.255", false},
		{"::1", false},
		{"::", false},
		{"fe80::1", false},
		{"fd00:ec2::254", false},
		{"::ffff:10.0.0.1", false},
		{"64:ff9b::a00:1", false},
		{"2002:a00:1::", false},
	}
	for _, tt := range tests {
		if got := publicAddr(netip.MustParseAddr(tt.ip)); got != tt.public {
			t.Errorf("publicAddr(%s) = %v, want %v", tt.ip, got, tt.public)
		}
	}
}
