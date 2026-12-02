package settings

import "os"

// Service Identifiers (Constants to avoid magic strings)
const (
	ServiceExplorerAPI     = "explorer_api"
	ServiceBlockIngestHTTP = "block_ingest_http"
	ServiceEthRPC          = "eth_rpc"
	ServiceCLI             = "cli_admin" // Bind: 127.0.0.1
	ServiceBlockIngestGRPC = "block_ingest_grpc"
	ServiceDID             = "did_service"
	ServiceMempool         = "mempool_service"
	ServiceEthGRPC         = "eth_grpc"
	ServiceBFTBuddy        = "bft_buddy"
	ServiceBFTSequencer    = "bft_sequencer"
	// ServiceAdminHTTP is not a listener: it is the policy for admin-only
	// operations served on other listeners (POST /sync/reconcile, and
	// solc_compile / debug_traceTransaction when enabled).
	ServiceAdminHTTP = "admin_http"
)

// AuthType defines the authentication method required for a service
type AuthType string

const (
	AuthTypeNone   AuthType = "none"
	AuthTypeToken  AuthType = "token"
	AuthTypeMTLS   AuthType = "mtls"
	AuthTypeHybrid AuthType = "hybrid" // Prefer mTLS, accept Token
)

// Policy defines the security rules for a specific service
type Policy struct {
	// TLS Configuration
	TLS bool `mapstructure:"tls" yaml:"tls"`

	// Authentication
	AuthType AuthType `mapstructure:"auth_type" yaml:"auth_type"`
	TokenEnv string   `mapstructure:"token_env" yaml:"token_env"` // Env var name containing the token

	// Rate Limiting
	RateLimit float64 `mapstructure:"rate_limit" yaml:"rate_limit"` // Requests per second
	Burst     int     `mapstructure:"burst" yaml:"burst"`

	// Certificate Overrides (Optional - Enterprise Feature)
	CertFile string `mapstructure:"cert_file" yaml:"cert_file"`
	KeyFile  string `mapstructure:"key_file" yaml:"key_file"`
	CAFile   string `mapstructure:"ca_file" yaml:"ca_file"` // For mTLS
}

// SecurityConfig is the master security configuration
// It replaces the old scattered env vars and simple structs.
type SecurityConfig struct {
	// Global Settings
	//
	// Enabled=false makes the gatekeeper skip every service policy (auth, TLS,
	// rate limiting). Production posture refuses to boot with it (SEC-03,
	// ValidateSecurityPosture).
	Enabled     bool   `mapstructure:"enabled" yaml:"enabled"`
	CertDir     string `mapstructure:"cert_dir" yaml:"cert_dir"`
	IPCacheSize int    `mapstructure:"ip_cache_size" yaml:"ip_cache_size"` // Size of the LRU cache for Rate Limiting

	// StrictPosture (SEC-03): when true, the node REFUSES to boot if any
	// gatekeeper-mediated service is bound to a non-loopback address with
	// auth_type=none (an open public/remote service). Default false: the same
	// condition is logged as a loud boot WARNING instead of being fatal, so a
	// deliberately-open deployment (e.g. public RPC behind an external gateway)
	// still starts. Set true to fail closed.
	StrictPosture bool `mapstructure:"strict_posture" yaml:"strict_posture"`

	// AllowUnprotectedTxs accepts submitted legacy transactions signed without
	// a chain ID (pre-EIP-155, v = 27/28). Off by default: such a signature is
	// valid on every chain, so it can be replayed from another network.
	AllowUnprotectedTxs bool `mapstructure:"allow_unprotected_txs" yaml:"allow_unprotected_txs"`

	// Global Rate Limit (Layer 1: aggregate per-IP cap across all services)
	GlobalRateLimit float64 `mapstructure:"global_rate_limit" yaml:"global_rate_limit"` // 0 = disabled
	GlobalBurst     int     `mapstructure:"global_burst" yaml:"global_burst"`

	// Proxy Configuration (Cloud Native / Load Balancer Support)
	TrustForwardedHeaders bool     `mapstructure:"trust_forwarded_headers" yaml:"trust_forwarded_headers"` // Helper to enable X-Forwarded-For logic
	TrustedProxies        []string `mapstructure:"trusted_proxies" yaml:"trusted_proxies"`                 // IP/CIDR of proxies whose X-Forwarded-For entries are trusted (e.g. LB ranges and frontend IPs)
	// CloudflareProxies — Cloudflare edge ranges. CF-Connecting-IP is honoured
	// only from these peers (Cloudflare overwrites it; other proxies pass a
	// client's own copy through). Empty: the header is ignored.
	CloudflareProxies []string `mapstructure:"cloudflare_proxies" yaml:"cloudflare_proxies"`

	// Trusted Clients — IPs/CIDRs that bypass rate limiting entirely.
	// Use for co-located internal services (e.g. orchestrator on localhost, VPC peers).
	// Conceptually distinct from TrustedProxies (which controls header trust, not rate-limit bypass).
	TrustedClients []string `mapstructure:"trusted_clients" yaml:"trusted_clients"`

	// Legacy Secrets (Moved here for unification)
	ExplorerAPIKey string `mapstructure:"explorer_api_key" yaml:"explorer_api_key"`
	JWTSecret      string `mapstructure:"jwt_secret" yaml:"jwt_secret"`
	// AdminToken authorizes admin-only operations (admin_http policy). Empty
	// means no request is authorized: those operations are refused.
	AdminToken string `mapstructure:"admin_token" yaml:"admin_token"`

	// Services map service name (e.g., "block_api") to its policy
	Services map[string]Policy `mapstructure:"services" yaml:"services"`

	// resolvedTokens caches env-var lookups done once at startup.
	// Key = TokenEnv (e.g. "SEQUENCER_TOKEN"), Value = resolved secret.
	// Not YAML-mapped — populated by ResolveTokens().
	resolvedTokens map[string]string `mapstructure:"-" yaml:"-"`
}

// DefaultSecurityConfig returns a safe-by-default configuration
func DefaultSecurityConfig() SecurityConfig {
	return SecurityConfig{
		Enabled:     true,
		CertDir:     "certs",
		IPCacheSize: 1000,
		// SEC-05: ship a conservative per-IP anti-abuse floor instead of 0
		// (disabled). 50 req/s sustained, burst 100 — generous for legitimate
		// clients, a floor against trivial floods. Operators raise/lower via YAML
		// (security.global_rate_limit / global_burst); 0 disables.
		GlobalRateLimit: 50,
		GlobalBurst:     100,

		Services: map[string]Policy{
			// 1. Explorer API (HTTP public - Had basic token auth before)
			ServiceExplorerAPI: {
				TLS:      false,
				AuthType: AuthTypeToken,
				TokenEnv: "EXPLORER_API_KEY",
				// SEC-05: per-service anti-abuse floor for the public read API.
				RateLimit: 20,
				Burst:     40,
			},
			// 2. Block/Sequencer API (Internal)
			// SECURITY (Ibnu76 / review B5): default CLOSED, not open. This service
			// carries /api/l1-commit(-range), which the sequencer re-broadcasts under
			// its own libp2p identity — so an unauthenticated POST is a confused-deputy
			// that launders a forged L1-finality flag past the gossip check. The shipped
			// jmdn_default.yaml already token-gates it; making the COMPILED default match
			// means the guarantee no longer depends on that YAML being present. Empty
			// SEQUENCER_TOKEN is fail-closed (token.go rejects when the resolved token is
			// ""), so a node without the env var refuses block-ingest rather than opening
			// it. Operators who intentionally run it open must set auth_type: none.
			ServiceBlockIngestHTTP: {
				TLS:      false,
				AuthType: AuthTypeToken,
				TokenEnv: "SEQUENCER_TOKEN",
			},
			// 3. JSON-RPC (HTTP public)
			//
			// This is the most exposed surface the node has — binds.facade
			// defaults to 0.0.0.0 and there is no auth — and it was the only
			// public service with no per-service limit of its own: with
			// RateLimit unset, gatekeeper's ratelimit.go skips the per-service
			// limiter entirely and the endpoint falls back to
			// security.global_rate_limit. ServiceExplorerAPI, which is strictly
			// less exposed, already carries 20/40.
			//
			// 50/100 keeps it at the global default it was effectively getting
			// while making the limit explicit and tunable per node: an archive
			// node fronted by a CDN wants a different number from a validator
			// that serves RPC incidentally. Batch requests are charged per
			// element (http_server.go AllowAdditional), so this bounds work,
			// not just HTTP calls.
			ServiceEthRPC: {
				TLS:       false,
				AuthType:  AuthTypeNone,
				RateLimit: 50,
				Burst:     100,
			},
			// 4. CLI Admin (gRPC local)
			ServiceCLI: {
				TLS:      false,
				AuthType: AuthTypeNone,
			},
			// 5. Validator P2P
			ServiceBlockIngestGRPC: {
				TLS:      false,
				AuthType: AuthTypeNone,
			},
			// 6. DID Service
			ServiceDID: {
				TLS:      false,
				AuthType: AuthTypeNone,
			},
			// 7. Mempool/Routing Service
			ServiceMempool: {
				TLS:      false,
				AuthType: AuthTypeNone,
			},
			// 8. gETH gRPC Service
			ServiceEthGRPC: {
				TLS:      false,
				AuthType: AuthTypeNone,
			},
			// 9. BFT Buddy Service
			ServiceBFTBuddy: {
				TLS:      false,
				AuthType: AuthTypeNone,
			},
			// 10. BFT Sequencer gRPC Server
			ServiceBFTSequencer: {
				TLS:      false,
				AuthType: AuthTypeNone,
			},
			// Admin-only operations: always token-gated. An empty
			// security.admin_token refuses every request (fail closed).
			ServiceAdminHTTP: {
				TLS:      false,
				AuthType: AuthTypeToken,
				TokenEnv: "ADMIN_TOKEN",
			},
		},
	}
}

// ResolveTokens eagerly resolves all service token env vars into a cached map.
// Must be called once at startup after SecurityConfig is fully populated.
// This eliminates per-request os.Getenv calls on the hot path.
func (c *SecurityConfig) ResolveTokens() {
	c.resolvedTokens = make(map[string]string, len(c.Services))
	for _, policy := range c.Services {
		if policy.TokenEnv == "" {
			continue
		}
		// Already resolved? Skip.
		if _, ok := c.resolvedTokens[policy.TokenEnv]; ok {
			continue
		}
		// Priority: well-known config fields → env var
		switch policy.TokenEnv {
		case "EXPLORER_API_KEY":
			if c.ExplorerAPIKey != "" {
				c.resolvedTokens[policy.TokenEnv] = c.ExplorerAPIKey
				continue
			}
		case "JWT_SECRET":
			if c.JWTSecret != "" {
				c.resolvedTokens[policy.TokenEnv] = c.JWTSecret
				continue
			}
		case "ADMIN_TOKEN":
			if c.AdminToken != "" {
				c.resolvedTokens[policy.TokenEnv] = c.AdminToken
				continue
			}
		}
		// Fallback: env var lookup (done once, not per request)
		c.resolvedTokens[policy.TokenEnv] = os.Getenv(policy.TokenEnv)
	}
}

// GetResolvedToken returns the cached token for a given TokenEnv key.
// Falls back to well-known config fields if cache is not populated (defensive).
func (c *SecurityConfig) GetResolvedToken(tokenEnv string) string {
	if c.resolvedTokens != nil {
		if val, ok := c.resolvedTokens[tokenEnv]; ok {
			return val
		}
	}
	// Defensive fallback if ResolveTokens wasn't called
	switch tokenEnv {
	case "EXPLORER_API_KEY":
		return c.ExplorerAPIKey
	case "JWT_SECRET":
		return c.JWTSecret
	case "ADMIN_TOKEN":
		if c.AdminToken != "" {
			return c.AdminToken
		}
		return os.Getenv(tokenEnv)
	default:
		return os.Getenv(tokenEnv)
	}
}
