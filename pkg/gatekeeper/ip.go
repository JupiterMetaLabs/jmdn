package gatekeeper

import (
	"context"
	"net"
	"net/http"
	"strings"

	"gossipnode/config/settings"

	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
)

// ── Shared CIDR helpers ─────────────────────────────────────────
// Used by IPExtractor (proxy trust) and RateLimiter (client trust)
// to avoid duplicating CIDR parsing and matching logic.

// ParseCIDRList parses a mixed list of CIDR notations ("10.0.0.0/8")
// and bare IPs ("10.0.0.1" → /32 or /128) into a slice of *net.IPNet.
// Invalid entries are silently skipped (logged at the call site if needed).
func ParseCIDRList(entries []string) []*net.IPNet {
	nets := make([]*net.IPNet, 0, len(entries))
	for _, entry := range entries {
		// Try CIDR first ("10.0.0.0/8")
		_, ipNet, err := net.ParseCIDR(entry)
		if err == nil {
			nets = append(nets, ipNet)
			continue
		}
		// Try single IP ("10.0.0.1" → "10.0.0.1/32")
		ip := net.ParseIP(entry)
		if ip != nil {
			mask := net.CIDRMask(128, 128)
			if ip.To4() != nil {
				mask = net.CIDRMask(32, 32)
			}
			nets = append(nets, &net.IPNet{IP: ip, Mask: mask})
		}
	}
	return nets
}

// MatchesAnyNet reports whether ip belongs to any of the given networks.
// Returns false for empty nets or unparseable IPs (safe default).
func MatchesAnyNet(nets []*net.IPNet, ip string) bool {
	if len(nets) == 0 {
		return false
	}
	parsed := net.ParseIP(ip)
	if parsed == nil {
		return false
	}
	for _, cidrNet := range nets {
		if cidrNet.Contains(parsed) {
			return true
		}
	}
	return false
}

// ── IPExtractor ─────────────────────────────────────────────────

// IPExtractor handles the logic of resolving the True Client IP
// while defending against X-Forwarded-For spoofing.
type IPExtractor struct {
	config      *settings.SecurityConfig
	trustedNets []*net.IPNet // Pre-parsed CIDR networks (trusted_proxies)
	cfNets      []*net.IPNet // Pre-parsed CIDR networks (cloudflare_proxies)
}

// NewIPExtractor creates a new extractor with pre-parsed trusted proxy CIDRs.
func NewIPExtractor(cfg *settings.SecurityConfig) *IPExtractor {
	return &IPExtractor{
		config:      cfg,
		trustedNets: ParseCIDRList(cfg.TrustedProxies),
		cfNets:      ParseCIDRList(cfg.CloudflareProxies),
	}
}

// headerGetter returns every value of a header, in the order received.
// This abstracts the difference between gRPC metadata and HTTP headers.
type headerGetter func(name string) []string

// GetClientIP extracts the client IP from gRPC context, respecting Proxy headers
// ONLY if the direct connection comes from a trusted proxy.
func (e *IPExtractor) GetClientIP(ctx context.Context) string {
	// 1. Start with Direct IP (Peer)
	directIP := "unknown"
	if p, ok := peer.FromContext(ctx); ok {
		host, _, err := net.SplitHostPort(p.Addr.String())
		if err == nil {
			directIP = host
		} else {
			directIP = p.Addr.String()
		}
	}

	// 2. Resolve real IP using shared logic
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return directIP
	}
	return e.resolveForwardedIP(directIP, md.Get)
}

// GetClientIPFromRequest extracts the client IP from an HTTP request (for Gin/HTTP).
// Same trust-proxy logic as GetClientIP.
func (e *IPExtractor) GetClientIPFromRequest(req *http.Request) string {
	// 1. Start with Direct IP (RemoteAddr)
	var directIP string
	host, _, err := net.SplitHostPort(req.RemoteAddr)
	if err == nil {
		directIP = host
	} else {
		directIP = req.RemoteAddr
	}

	// 2. Resolve real IP using shared logic
	return e.resolveForwardedIP(directIP, req.Header.Values)
}

// resolveForwardedIP contains the shared header-checking logic used by both
// gRPC and HTTP extractors. Forwarded headers count only when
// trust_forwarded_headers is on, and then only as far as the chain of trusted
// hops reaches: everything a client sends itself is attacker-controlled.
//
//   - CF-Connecting-IP: only when the direct peer is in cloudflare_proxies.
//     Cloudflare overwrites it; any other proxy (a cloud load balancer) passes
//     a client's own copy through.
//   - X-Forwarded-For (all header lines, joined in order): read from the
//     RIGHT. Each proxy appends the address it received the request from, so
//     the entries on the right were added by proxies and the left ones may be
//     the client's own. Starting from the direct peer, skip entries inside
//     trusted_proxies or cloudflare_proxies (Cloudflare in front of another
//     proxy shows up as a hop); the first one that is not trusted is the
//     client. If every entry is trusted, the left-most is. A malformed entry
//     ends the walk at the last trusted hop (never at a client-chosen value).
//     Only the last maxForwardedHops entries are read.
//     Behind a Google Cloud load balancer the header ends
//     "<client>,<load-balancer frontend IP>", so trusted_proxies must list the
//     frontend IP(s) as well as Google's proxy ranges.
//   - X-Real-IP: only when there is no X-Forwarded-For, from a trusted peer.
//     The proxy must set (overwrite) it.
func (e *IPExtractor) resolveForwardedIP(directIP string, getHeader headerGetter) string {
	if !e.config.TrustForwardedHeaders {
		return directIP
	}
	first := func(name string) string {
		if vals := getHeader(name); len(vals) > 0 {
			return strings.TrimSpace(vals[0])
		}
		return ""
	}

	// Cloudflare: its edge sets CF-Connecting-IP on every request it forwards.
	if MatchesAnyNet(e.cfNets, directIP) {
		if cf := first("cf-connecting-ip"); net.ParseIP(cf) != nil {
			return cf
		}
	}

	if !e.IsTrustedProxy(directIP) {
		return directIP
	}

	// X-Forwarded-For, right to left.
	var hops []string
	for _, line := range getHeader("x-forwarded-for") {
		for _, part := range strings.Split(line, ",") {
			if part = strings.TrimSpace(part); part != "" {
				hops = append(hops, part)
			}
		}
	}
	if len(hops) > maxForwardedHops {
		hops = hops[len(hops)-maxForwardedHops:]
	}
	if len(hops) > 0 {
		client := directIP
		for i := len(hops) - 1; i >= 0; i-- {
			ip := forwardedHopIP(hops[i])
			if ip == "" {
				return client // malformed: stop at the last trusted hop
			}
			client = ip
			if !e.IsTrustedProxy(ip) && !MatchesAnyNet(e.cfNets, ip) {
				return ip
			}
		}
		return client // every hop trusted: the left-most is the client
	}

	// X-Real-IP (Nginx/Envoy), set by the trusted proxy itself.
	if real := first("x-real-ip"); net.ParseIP(real) != nil {
		return real
	}

	return directIP
}

// maxForwardedHops bounds the X-Forwarded-For entries read per request (from
// the right): real proxy chains are a few hops long.
const maxForwardedHops = 32

// forwardedHopIP returns the IP of one X-Forwarded-For entry ("1.2.3.4",
// "2001:db8::1", or with a port: "1.2.3.4:80", "[2001:db8::1]:80"), or "" if
// it is not an IP.
func forwardedHopIP(hop string) string {
	if ip := net.ParseIP(hop); ip != nil {
		return ip.String()
	}
	if host, _, err := net.SplitHostPort(hop); err == nil {
		if ip := net.ParseIP(host); ip != nil {
			return ip.String()
		}
	}
	return ""
}

// IsTrustedProxy checks if an IP belongs to the trusted proxy list using CIDR matching.
// If TrustedProxies is empty, returns false (trust nobody — safe default).
func (e *IPExtractor) IsTrustedProxy(ip string) bool {
	return MatchesAnyNet(e.trustedNets, ip)
}
