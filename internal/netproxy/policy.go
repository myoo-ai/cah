package netproxy

import (
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
)

// Policy decides which destinations the proxy lets through.
type Policy struct {
	// Allow lists destinations as "api.anthropic.com", "*.example.com"
	// (subdomains only, not example.com itself) or "host:8443". Entries
	// without a port allow ports 80 and 443 only. IP literals are allowed
	// only when listed exactly.
	Allow []string
	// AllowPrivate lets destinations resolve to loopback, private,
	// link-local, CGNAT, cloud-metadata or this host's addresses. Only
	// tests and local fixtures need it.
	AllowPrivate bool
}

type rule struct {
	name     string // lower-case host name, or a ".suffix" when wildcard is set
	wildcard bool
	ip       netip.Addr // set for IP literal entries, name is empty then
	port     int        // 0 allows 80 and 443
}

type ruleSet []rule

// Validate checks allow entries.
func Validate(allow []string) error {
	_, err := compile(allow)
	return err
}

func compile(allow []string) (ruleSet, error) {
	rules := make(ruleSet, 0, len(allow))
	for _, entry := range allow {
		r, err := parseEntry(entry)
		if err != nil {
			return nil, fmt.Errorf("allow entry %q: %w", entry, err)
		}
		rules = append(rules, r)
	}
	return rules, nil
}

func parseEntry(entry string) (rule, error) {
	s := strings.ToLower(strings.TrimSpace(entry))
	host, port := s, 0
	if strings.HasPrefix(s, "[") || strings.Count(s, ":") == 1 {
		h, p, err := net.SplitHostPort(s)
		if err != nil {
			return rule{}, fmt.Errorf("split host and port: %w", err)
		}
		n, err := parsePort(p)
		if err != nil {
			return rule{}, err
		}
		host, port = h, n
	}
	host = strings.TrimSuffix(host, ".")
	if ip, err := netip.ParseAddr(host); err == nil {
		if ip.Zone() != "" {
			return rule{}, fmt.Errorf("ip %s has a zone", host)
		}
		return rule{ip: ip.Unmap(), port: port}, nil
	}
	name, wildcard := strings.CutPrefix(host, "*.")
	if !validHostname(name) {
		return rule{}, fmt.Errorf("invalid host name %q", host)
	}
	if wildcard {
		name = "." + name
	}
	return rule{name: name, wildcard: wildcard, port: port}, nil
}

func parsePort(s string) (int, error) {
	n, err := strconv.Atoi(s)
	if err != nil || n < 1 || n > 65535 {
		return 0, fmt.Errorf("invalid port %q", s)
	}
	return n, nil
}

// validHostname accepts lower-case DNS names made of letters, digits,
// hyphens and underscores, with no empty labels.
func validHostname(s string) bool {
	if s == "" || len(s) > 253 {
		return false
	}
	for label := range strings.SplitSeq(s, ".") {
		if label == "" || len(label) > 63 {
			return false
		}
		for _, c := range label {
			ok := c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_'
			if !ok {
				return false
			}
		}
	}
	return true
}

func (r rule) portOK(port int) bool {
	if r.port == 0 {
		return port == 80 || port == 443
	}
	return port == r.port
}

// check returns why host:port is refused, or "" when a rule allows it.
// The host must already be normalized by normalizeHost.
func (rs ruleSet) check(host string, port int) string {
	if ip, err := netip.ParseAddr(host); err == nil {
		ip = ip.Unmap()
		for _, r := range rs {
			if r.ip.IsValid() && r.ip == ip && r.portOK(port) {
				return ""
			}
		}
		return "ip literal not in allowlist"
	}
	if !validHostname(host) {
		return "invalid host name"
	}
	for _, r := range rs {
		if r.name == "" || !r.portOK(port) {
			continue
		}
		if r.wildcard && strings.HasSuffix(host, r.name) || host == r.name {
			return ""
		}
	}
	return "host not in allowlist"
}

func normalizeHost(host string) string {
	return strings.TrimSuffix(strings.ToLower(host), ".")
}

// connectTarget parses the authority of a CONNECT request, which must name
// a port.
func connectTarget(authority string) (string, int, error) {
	host, portText, err := net.SplitHostPort(authority)
	if err != nil {
		return "", 0, fmt.Errorf("parse connect target %q: %w", authority, err)
	}
	port, err := parsePort(portText)
	if err != nil {
		return "", 0, fmt.Errorf("parse connect target %q: %w", authority, err)
	}
	return normalizeHost(host), port, nil
}

// urlTarget returns the host and port of an absolute http URL, port 80 when
// the URL names none.
func urlTarget(u *url.URL) (string, int, error) {
	port := 80
	if p := u.Port(); p != "" {
		n, err := parsePort(p)
		if err != nil {
			return "", 0, fmt.Errorf("parse url host %q: %w", u.Host, err)
		}
		port = n
	}
	if u.Hostname() == "" {
		return "", 0, fmt.Errorf("url %q has no host", u.Redacted())
	}
	return normalizeHost(u.Hostname()), port, nil
}

var blockedPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("2001::/32"),
	netip.MustParsePrefix("2002::/16"),
	netip.MustParsePrefix("fec0::/10"),
}

// publicAddr reports whether ip is a globally routed unicast address. It
// refuses loopback, private, link-local (which holds cloud metadata at
// 169.254.169.254), CGNAT, multicast, reserved ranges and the IPv6
// translation prefixes that embed IPv4 addresses.
func publicAddr(ip netip.Addr) bool {
	ip = ip.Unmap()
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsMulticast() || ip.IsUnspecified() {
		return false
	}
	for _, p := range blockedPrefixes {
		if p.Contains(ip) {
			return false
		}
	}
	return true
}

func localAddrs() (map[netip.Addr]bool, error) {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil, fmt.Errorf("list interface addresses: %w", err)
	}
	local := make(map[netip.Addr]bool, len(addrs))
	for _, a := range addrs {
		prefix, err := netip.ParsePrefix(a.String())
		if err != nil {
			continue // not an IP network address, nothing to compare against
		}
		local[prefix.Addr().Unmap().WithZone("")] = true
	}
	return local, nil
}
