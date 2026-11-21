package upstream

import (
	"errors"
	"net"
	"testing"
)

func TestStrictIPPolicyRejectsForbiddenAddresses(t *testing.T) {
	policy := NewStrictIPPolicy()
	forbidden := []string{
		// Unspecified and loopback.
		"0.0.0.0",
		"0.2.3.4",
		"127.0.0.1",
		"127.255.255.255",
		// RFC 1918 private space.
		"10.0.0.1",
		"10.255.255.255",
		"172.16.0.1",
		"172.31.255.255",
		"192.168.0.1",
		"192.168.255.255",
		// Carrier-grade NAT and the Alibaba metadata endpoint inside it.
		"100.64.0.1",
		"100.100.100.200",
		// Link-local space and cloud metadata endpoints.
		"169.254.0.1",
		"169.254.169.254",
		"169.254.170.2",
		// IETF protocol assignments, including the Oracle metadata endpoint.
		"192.0.0.1",
		"192.0.0.192",
		// Documentation and benchmarking ranges.
		"192.0.2.1",
		"198.18.0.1",
		"198.51.100.1",
		"203.0.113.1",
		"2001:db8::1",
		// 6to4 relay and multicast/reserved space.
		"192.88.99.1",
		"224.0.0.1",
		"240.0.0.1",
		"255.255.255.255",
		// Azure WireServer.
		"168.63.129.16",
		// IPv6 loopback, unspecified and unique-local/link-local/multicast.
		"::",
		"::1",
		"fc00::1",
		"fd12:3456:789a::1",
		"fe80::1",
		"ff02::1",
		"fec0::1",
		// IPv4-compatible and IPv4-mapped IPv6 forms.
		"::8.8.8.8",
		"::ffff:127.0.0.1",
		"::ffff:10.1.2.3",
		"::ffff:169.254.169.254",
		"::ffff:192.168.0.1",
		// NAT64 and other translation prefixes that embed IPv4.
		"64:ff9b::1",
		"2001::1",
		"2002::1",
		"100::1",
	}
	for _, raw := range forbidden {
		t.Run(raw, func(t *testing.T) {
			ip := net.ParseIP(raw)
			if ip == nil {
				t.Fatalf("test case %q is not an IP", raw)
			}
			err := policy.CheckIP(ip)
			if err == nil {
				t.Fatalf("CheckIP(%s) = nil, want forbidden", raw)
			}
			if !errors.Is(err, ErrForbiddenAddress) {
				t.Fatalf("CheckIP(%s) error = %v, want ErrForbiddenAddress", raw, err)
			}
		})
	}
}

func TestStrictIPPolicyAllowsPublicAddresses(t *testing.T) {
	policy := NewStrictIPPolicy()
	public := []string{
		"1.1.1.1",
		"8.8.8.8",
		"93.184.216.34",
		"2606:4700:4700::1111",
		"2001:4860:4860::8888",
	}
	for _, raw := range public {
		t.Run(raw, func(t *testing.T) {
			ip := net.ParseIP(raw)
			if ip == nil {
				t.Fatalf("test case %q is not an IP", raw)
			}
			if err := policy.CheckIP(ip); err != nil {
				t.Fatalf("CheckIP(%s) = %v, want nil", raw, err)
			}
		})
	}
}

func TestLoopbackDevPolicyAllowsOnlyLoopback(t *testing.T) {
	policy := NewLoopbackDevPolicy()
	for _, raw := range []string{"127.0.0.1", "::1"} {
		if err := policy.CheckIP(net.ParseIP(raw)); err != nil {
			t.Fatalf("CheckIP(%s) = %v", raw, err)
		}
	}
	for _, raw := range []string{"10.1.2.3", "169.254.169.254", "192.168.1.1"} {
		if err := policy.CheckIP(net.ParseIP(raw)); err == nil {
			t.Fatalf("CheckIP(%s) = nil, want forbidden", raw)
		}
	}
}

func TestStrictIPPolicyRejectsNil(t *testing.T) {
	if err := NewStrictIPPolicy().CheckIP(nil); err == nil {
		t.Fatal("CheckIP(nil) = nil, want error")
	}
}

func TestForbiddenHost(t *testing.T) {
	forbidden := []string{
		"localhost",
		"LOCALHOST",
		"localhost.",
		"api.localhost",
		"localhost.localdomain",
		"metadata.google.internal",
		"metadata",
		"instance-data.ec2.internal",
		"metadata.azure.internal",
		"",
	}
	for _, host := range forbidden {
		if !forbiddenHost(host) {
			t.Errorf("forbiddenHost(%q) = false, want true", host)
		}
	}
	allowed := []string{"upstream-a.example.invalid", "api.openai.com", "relay.example.com"}
	for _, host := range allowed {
		if forbiddenHost(host) {
			t.Errorf("forbiddenHost(%q) = true, want false", host)
		}
	}
}
