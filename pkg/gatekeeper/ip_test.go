package gatekeeper

import (
	"context"
	"net"
	"net/http"
	"testing"

	"gossipnode/config/settings"

	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
)

func TestGetClientIPFromRequest_DirectIP(t *testing.T) {
	cfg := &settings.SecurityConfig{
		TrustForwardedHeaders: false,
	}
	ext := NewIPExtractor(cfg)

	req := &http.Request{
		RemoteAddr: "192.168.1.1:12345",
	}
	got := ext.GetClientIPFromRequest(req)
	if got != "192.168.1.1" {
		t.Errorf("GetClientIPFromRequest = %q, want %q", got, "192.168.1.1")
	}
}

func TestGetClientIPFromRequest_IgnoresXFFWhenUntrusted(t *testing.T) {
	cfg := &settings.SecurityConfig{
		TrustForwardedHeaders: true,
		TrustedProxies:        []string{"10.0.0.0/8"}, // Only trust 10.x
	}
	ext := NewIPExtractor(cfg)

	req := &http.Request{
		RemoteAddr: "192.168.1.1:12345", // NOT a trusted proxy
		Header: http.Header{
			"X-Forwarded-For": []string{"1.2.3.4"},
		},
	}
	// Should return the direct IP because 192.168.1.1 is not in 10.0.0.0/8
	got := ext.GetClientIPFromRequest(req)
	if got != "192.168.1.1" {
		t.Errorf("expected direct IP, got %q", got)
	}
}

func TestGetClientIPFromRequest_TrustsXFFFromTrustedProxy(t *testing.T) {
	cfg := &settings.SecurityConfig{
		TrustForwardedHeaders: true,
		TrustedProxies:        []string{"10.0.0.0/8"},
	}
	ext := NewIPExtractor(cfg)

	req := &http.Request{
		RemoteAddr: "10.0.0.1:12345", // Trusted proxy
		Header: http.Header{
			"X-Forwarded-For": []string{"1.2.3.4, 10.0.0.1"},
		},
	}
	got := ext.GetClientIPFromRequest(req)
	if got != "1.2.3.4" {
		t.Errorf("expected forwarded IP %q, got %q", "1.2.3.4", got)
	}
}

// CF-Connecting-IP is honoured only from a Cloudflare peer (cloudflare_proxies).
func TestGetClientIPFromRequest_CloudflareOnlyFromCloudflarePeer(t *testing.T) {
	hdr := http.Header{
		"Cf-Connecting-Ip": []string{"5.5.5.5"},
		"X-Forwarded-For":  []string{"6.6.6.6"},
		"X-Real-Ip":        []string{"7.7.7.7"},
	}
	cf := NewIPExtractor(&settings.SecurityConfig{
		TrustForwardedHeaders: true,
		CloudflareProxies:     []string{"173.245.48.0/20"},
	})
	if got := cf.GetClientIPFromRequest(&http.Request{RemoteAddr: "173.245.48.1:443", Header: hdr}); got != "5.5.5.5" {
		t.Errorf("Cloudflare peer: got %q, want 5.5.5.5", got)
	}
	// A trusted non-Cloudflare proxy (a cloud load balancer) passes the
	// client's own CF-Connecting-IP through: it must be ignored.
	lb := NewIPExtractor(&settings.SecurityConfig{
		TrustForwardedHeaders: true,
		TrustedProxies:        []string{"10.0.0.1"},
	})
	if got := lb.GetClientIPFromRequest(&http.Request{RemoteAddr: "10.0.0.1:12345", Header: hdr}); got != "6.6.6.6" {
		t.Errorf("non-Cloudflare proxy: got %q, want the X-Forwarded-For client 6.6.6.6", got)
	}
}

func xffReq(remote string, xff ...string) *http.Request {
	return &http.Request{RemoteAddr: remote, Header: http.Header{"X-Forwarded-For": xff}}
}

// Google Cloud load balancer: the header ends "<client>,<frontend IP>" and the
// connection comes from Google's proxy ranges. A client-supplied value on the
// left must not be believed.
func TestResolveForwardedIP_GCPLoadBalancer(t *testing.T) {
	gcp := NewIPExtractor(&settings.SecurityConfig{
		TrustForwardedHeaders: true,
		TrustedProxies:        []string{"35.191.0.0/16", "130.211.0.0/22", "34.120.1.2"},
	})
	if got := gcp.GetClientIPFromRequest(xffReq("35.191.10.20:5000", "1.2.3.4, 203.0.113.7, 34.120.1.2")); got != "203.0.113.7" {
		t.Errorf("GCP with a spoofed left entry: got %q, want 203.0.113.7", got)
	}
	if got := gcp.GetClientIPFromRequest(xffReq("130.211.1.1:5000", "203.0.113.7, 34.120.1.2")); got != "203.0.113.7" {
		t.Errorf("GCP: got %q, want 203.0.113.7", got)
	}
	// Frontend IP not listed: the walk stops at it (documented; never a
	// client-chosen value).
	noVIP := NewIPExtractor(&settings.SecurityConfig{
		TrustForwardedHeaders: true,
		TrustedProxies:        []string{"35.191.0.0/16", "130.211.0.0/22"},
	})
	if got := noVIP.GetClientIPFromRequest(xffReq("35.191.10.20:5000", "1.2.3.4, 203.0.113.7, 34.120.1.2")); got != "34.120.1.2" {
		t.Errorf("GCP without the frontend IP: got %q, want 34.120.1.2", got)
	}
}

func TestResolveForwardedIP_RightToLeft(t *testing.T) {
	ext := NewIPExtractor(&settings.SecurityConfig{
		TrustForwardedHeaders: true,
		TrustedProxies:        []string{"10.0.0.0/8"},
	})
	cases := []struct {
		name string
		req  *http.Request
		want string
	}{
		{"spoofed left entry", xffReq("10.0.0.1:1", "1.2.3.4, 9.9.9.9"), "9.9.9.9"},
		{"two trusted hops", xffReq("10.0.0.1:1", "9.9.9.9, 10.0.0.5"), "9.9.9.9"},
		{"header lines joined in order", xffReq("10.0.0.1:1", "1.2.3.4", "9.9.9.9, 10.0.0.5"), "9.9.9.9"},
		{"every hop trusted: left-most", xffReq("10.0.0.1:1", "10.0.0.7, 10.0.0.5"), "10.0.0.7"},
		{"malformed entry: stop at last trusted hop", xffReq("10.0.0.1:1", "garbage, 10.0.0.5"), "10.0.0.5"},
		{"malformed right-most: the proxy", xffReq("10.0.0.1:1", "9.9.9.9, garbage"), "10.0.0.1"},
		{"ports", xffReq("10.0.0.1:1", "9.9.9.9:443, 10.0.0.5:80"), "9.9.9.9"},
		{"IPv6", xffReq("10.0.0.1:1", "[2001:db8::1]:443"), "2001:db8::1"},
		{"untrusted peer: header ignored", xffReq("192.0.2.1:1", "9.9.9.9"), "192.0.2.1"},
	}
	for _, c := range cases {
		if got := ext.GetClientIPFromRequest(c.req); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

func TestResolveForwardedIP_XRealIPOnlyWithoutXFF(t *testing.T) {
	ext := NewIPExtractor(&settings.SecurityConfig{
		TrustForwardedHeaders: true,
		TrustedProxies:        []string{"10.0.0.1"},
	})
	req := &http.Request{RemoteAddr: "10.0.0.1:1", Header: http.Header{
		"X-Forwarded-For": []string{"9.9.9.9"},
		"X-Real-Ip":       []string{"7.7.7.7"},
	}}
	if got := ext.GetClientIPFromRequest(req); got != "9.9.9.9" {
		t.Errorf("got %q, want the X-Forwarded-For client 9.9.9.9", got)
	}
}

func TestResolveForwardedIP_DisabledIgnoresEverything(t *testing.T) {
	ext := NewIPExtractor(&settings.SecurityConfig{
		TrustForwardedHeaders: false,
		TrustedProxies:        []string{"10.0.0.0/8"},
		CloudflareProxies:     []string{"10.0.0.0/8"},
	})
	req := &http.Request{RemoteAddr: "10.0.0.1:1", Header: http.Header{
		"Cf-Connecting-Ip": []string{"5.5.5.5"},
		"X-Forwarded-For":  []string{"9.9.9.9"},
	}}
	if got := ext.GetClientIPFromRequest(req); got != "10.0.0.1" {
		t.Errorf("got %q, want the direct peer", got)
	}
}

func TestGetClientIPFromRequest_XRealIPFallback(t *testing.T) {
	cfg := &settings.SecurityConfig{
		TrustForwardedHeaders: true,
		TrustedProxies:        []string{"10.0.0.1"},
	}
	ext := NewIPExtractor(cfg)

	req := &http.Request{
		RemoteAddr: "10.0.0.1:12345",
		Header: http.Header{
			"X-Real-Ip": []string{"7.7.7.7"},
		},
	}
	got := ext.GetClientIPFromRequest(req)
	if got != "7.7.7.7" {
		t.Errorf("expected X-Real-IP %q, got %q", "7.7.7.7", got)
	}
}

func TestIsTrustedProxy_EmptyList(t *testing.T) {
	cfg := &settings.SecurityConfig{}
	ext := NewIPExtractor(cfg)
	if ext.IsTrustedProxy("10.0.0.1") {
		t.Error("expected IsTrustedProxy=false for empty list")
	}
}

func TestIsTrustedProxy_CIDRMatch(t *testing.T) {
	cfg := &settings.SecurityConfig{
		TrustedProxies: []string{"10.0.0.0/8"},
	}
	ext := NewIPExtractor(cfg)

	if !ext.IsTrustedProxy("10.255.0.1") {
		t.Error("expected 10.255.0.1 to match 10.0.0.0/8")
	}
	if ext.IsTrustedProxy("192.168.1.1") {
		t.Error("expected 192.168.1.1 to NOT match 10.0.0.0/8")
	}
}

func TestIsTrustedProxy_SingleIPMatch(t *testing.T) {
	cfg := &settings.SecurityConfig{
		TrustedProxies: []string{"10.0.0.1"}, // Single IP, not CIDR
	}
	ext := NewIPExtractor(cfg)

	if !ext.IsTrustedProxy("10.0.0.1") {
		t.Error("expected exact match for single IP")
	}
	if ext.IsTrustedProxy("10.0.0.2") {
		t.Error("expected no match for different IP")
	}
}

func TestIsTrustedProxy_InvalidIP(t *testing.T) {
	cfg := &settings.SecurityConfig{
		TrustedProxies: []string{"10.0.0.0/8"},
	}
	ext := NewIPExtractor(cfg)
	if ext.IsTrustedProxy("not-an-ip") {
		t.Error("expected false for invalid IP")
	}
}

func TestGetClientIPFromRequest_NoForwardedHeaders(t *testing.T) {
	cfg := &settings.SecurityConfig{
		TrustForwardedHeaders: true,
		TrustedProxies:        []string{"10.0.0.1"},
	}
	ext := NewIPExtractor(cfg)

	req := &http.Request{
		RemoteAddr: "10.0.0.1:12345",
		Header:     http.Header{}, // No forwarding headers
	}
	// Falls back to direct IP
	got := ext.GetClientIPFromRequest(req)
	if got != "10.0.0.1" {
		t.Errorf("expected direct IP when no forwarded headers, got %q", got)
	}
}

// gRPC: same rules, every x-forwarded-for metadata value in order.
func TestGetClientIP_GRPCMetadata(t *testing.T) {
	ext := NewIPExtractor(&settings.SecurityConfig{
		TrustForwardedHeaders: true,
		TrustedProxies:        []string{"10.0.0.0/8"},
	})
	ctx := peer.NewContext(context.Background(), &peer.Peer{Addr: &net.TCPAddr{IP: net.ParseIP("10.0.0.1"), Port: 5000}})
	ctx = metadata.NewIncomingContext(ctx, metadata.Pairs(
		"x-forwarded-for", "1.2.3.4",
		"x-forwarded-for", "9.9.9.9, 10.0.0.5",
		"cf-connecting-ip", "5.5.5.5",
	))
	if got := ext.GetClientIP(ctx); got != "9.9.9.9" {
		t.Errorf("gRPC: got %q, want 9.9.9.9", got)
	}
}

// Cloudflare in front of a Google Cloud load balancer: the peer is Google, so
// CF-Connecting-IP is ignored; the Cloudflare edge is a hop in X-Forwarded-For
// and is skipped like a trusted proxy.
func TestResolveForwardedIP_CloudflareBehindAnotherProxy(t *testing.T) {
	ext := NewIPExtractor(&settings.SecurityConfig{
		TrustForwardedHeaders: true,
		TrustedProxies:        []string{"35.191.0.0/16", "130.211.0.0/22", "34.120.1.2"},
		CloudflareProxies:     []string{"173.245.48.0/20"},
	})
	req := &http.Request{RemoteAddr: "35.191.10.20:5000", Header: http.Header{
		"X-Forwarded-For":  []string{"1.2.3.4, 203.0.113.7, 173.245.48.9, 34.120.1.2"},
		"Cf-Connecting-Ip": []string{"6.6.6.6"},
	}}
	if got := ext.GetClientIPFromRequest(req); got != "203.0.113.7" {
		t.Errorf("got %q, want 203.0.113.7", got)
	}
}

// Only the last maxForwardedHops entries are read.
func TestResolveForwardedIP_HopCap(t *testing.T) {
	ext := NewIPExtractor(&settings.SecurityConfig{
		TrustForwardedHeaders: true,
		TrustedProxies:        []string{"10.0.0.0/8"},
	})
	xff := "9.9.9.9"
	for i := 0; i < maxForwardedHops+5; i++ {
		xff += ", 10.0.0.5"
	}
	if got := ext.GetClientIPFromRequest(xffReq("10.0.0.1:1", xff)); got != "10.0.0.5" {
		t.Errorf("past the cap: got %q, want the left-most read hop 10.0.0.5", got)
	}
}
