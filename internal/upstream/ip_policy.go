package upstream

import (
	"fmt"
	"net"
	"strings"
)

// strictIPPolicy implements the address rules in docs/security.md. It rejects
// every address that is not clearly public: unspecified, loopback, private,
// link-local, carrier-grade NAT, documentation/test ranges, multicast,
// reserved space and the well-known cloud metadata endpoints.
//
// IPv4-mapped IPv6 addresses (::ffff:a.b.c.d) are evaluated as their embedded
// IPv4 address, so ::ffff:127.0.0.1 and ::ffff:169.254.169.254 are rejected
// just like the plain IPv4 forms. IPv4-compatible IPv6 addresses (::a.b.c.d,
// deprecated) are rejected as a block.
type strictIPPolicy struct{}

// NewStrictIPPolicy returns the production IP policy. Tests and the simulation
// mode may inject a narrower policy through WithIPPolicy.
func NewStrictIPPolicy() IPPolicy { return strictIPPolicy{} }

// loopbackDevPolicy is the production policy plus loopback addresses. It still
// rejects private, link-local and metadata ranges. It is for a local process
// whose listen address is loopback and whose upstream is 127.0.0.1. It is not
// the production default.
type loopbackDevPolicy struct{}

// NewLoopbackDevPolicy allows loopback IPs and otherwise applies NewStrictIPPolicy.
func NewLoopbackDevPolicy() IPPolicy { return loopbackDevPolicy{} }

func (loopbackDevPolicy) CheckIP(ip net.IP) error {
	if ip != nil && ip.IsLoopback() {
		return nil
	}
	return strictIPPolicy{}.CheckIP(ip)
}

// CheckIP implements IPPolicy.
func (strictIPPolicy) CheckIP(ip net.IP) error {
	if ip == nil {
		return fmt.Errorf("%w: nil address", ErrForbiddenAddress)
	}
	if ip4 := ip.To4(); ip4 != nil {
		if isForbiddenIPv4(ip4) {
			return fmt.Errorf("%w: %s", ErrForbiddenAddress, ip4)
		}
		return nil
	}
	if len(ip) != net.IPv6len {
		return fmt.Errorf("%w: malformed address %v", ErrForbiddenAddress, ip)
	}
	if isForbiddenIPv6(ip) {
		return fmt.Errorf("%w: %s", ErrForbiddenAddress, ip)
	}
	return nil
}

// forbiddenIPv4Nets is the IPv4 rejection table. 169.254.169.254 and
// 169.254.170.2 are covered by 169.254.0.0/16; 100.100.100.200 by
// 100.64.0.0/10; 192.0.0.192 by 192.0.0.0/24.
var forbiddenIPv4Nets = mustCIDRs(
	"0.0.0.0/8",        // "this network", unspecified
	"10.0.0.0/8",       // RFC 1918
	"100.64.0.0/10",    // carrier-grade NAT, includes Alibaba metadata
	"127.0.0.0/8",      // loopback
	"169.254.0.0/16",   // link-local, includes AWS/GCP/Azure/ECS metadata
	"172.16.0.0/12",    // RFC 1918
	"192.0.0.0/24",     // IETF protocol assignments, includes Oracle metadata
	"192.0.2.0/24",     // TEST-NET-1
	"192.88.99.0/24",   // deprecated 6to4 relay anycast
	"192.168.0.0/16",   // RFC 1918
	"198.18.0.0/15",    // benchmarking
	"198.51.100.0/24",  // TEST-NET-2
	"203.0.113.0/24",   // TEST-NET-3
	"224.0.0.0/4",      // multicast
	"240.0.0.0/4",      // reserved, includes broadcast
	"168.63.129.16/32", // Azure WireServer metadata endpoint
)

// forbiddenIPv6Nets is the IPv6 rejection table beyond the IPv4-mapped check.
var forbiddenIPv6Nets = mustCIDRs(
	"::/96",          // IPv4-compatible (deprecated), covers :: and ::1 too
	"100::/64",       // discard-only
	"2001::/32",      // Teredo, embeds IPv4
	"2001:db8::/32",  // documentation
	"2002::/16",      // 6to4, embeds IPv4
	"fc00::/7",       // unique local
	"fec0::/10",      // deprecated site-local
	"fe80::/10",      // link-local
	"ff00::/8",       // multicast
	"64:ff9b::/96",   // well-known NAT64 prefix
	"64:ff9b:1::/48", // local-use NAT64 prefix
)

func mustCIDRs(cidrs ...string) []*net.IPNet {
	nets := make([]*net.IPNet, 0, len(cidrs))
	for _, cidr := range cidrs {
		_, n, err := net.ParseCIDR(cidr)
		if err != nil {
			panic("upstream: invalid CIDR " + cidr + ": " + err.Error())
		}
		nets = append(nets, n)
	}
	return nets
}

func isForbiddenIPv4(ip net.IP) bool {
	for _, n := range forbiddenIPv4Nets {
		if n.Contains(ip) {
			return true
		}
	}
	// 0.0.0.0/8 already rejects unspecified. Keep the explicit check so a
	// table edit cannot silently allow the wildcard address.
	return ip.Equal(net.IPv4zero)
}

func isForbiddenIPv6(ip net.IP) bool {
	for _, n := range forbiddenIPv6Nets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// forbiddenUpstreamHosts are host names that must never be contacted even if
// they resolve to a public address. The check is on the configured host, not
// on the resolved address, so a metadata alias cannot slip through.
var forbiddenUpstreamHosts = map[string]struct{}{
	"localhost":                  {},
	"localhost.localdomain":      {},
	"ip6-localhost":              {},
	"ip6-loopback":               {},
	"metadata":                   {},
	"metadata.google.internal":   {},
	"metadata.goog":              {},
	"instance-data":              {},
	"instance-data.ec2.internal": {},
	"metadata.azure.internal":    {},
	"metadata.packet.net":        {},
	"metadata.hetzner.cloud":     {},
	"kubernetes.default.svc":     {},
	"kubernetes.default":         {},
}

// forbiddenHost reports whether host is on the metadata/localhost denylist.
// It normalizes case and a trailing dot.
func forbiddenHost(host string) bool {
	h := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if h == "" {
		return true
	}
	if _, ok := forbiddenUpstreamHosts[h]; ok {
		return true
	}
	return strings.HasSuffix(h, ".localhost")
}
