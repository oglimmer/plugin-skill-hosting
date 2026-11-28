// Package config loads and validates process configuration from environment
// variables. It is the only place getenv-style defaults live.
package config

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// defaultJWTSecret is the placeholder used when JWT_SECRET is unset. Load()
// rejects it (and any secret shorter than minJWTSecretLen) at startup unless
// ALLOW_INSECURE_JWT_SECRET=true, so a real deployment can never silently sign
// tokens with a value that is published in this source tree.
const defaultJWTSecret = "dev-secret-change-me-please-32-chars-min"

// minJWTSecretLen is the smallest accepted JWT_SECRET. `openssl rand -hex 32`
// yields 64 chars and is the documented way to generate one.
const minJWTSecretLen = 32

type Config struct {
	DatabaseURL   string
	JWTSecret     string
	ListenAddr    string
	DataDir       string
	PublicBaseURL string

	// APITokenKey is the 32-byte AES key used to encrypt API tokens at rest
	// (see deriveAPITokenKey). API-token authentication uses a separate SHA-256
	// hash, so this key only governs re-display, never auth.
	APITokenKey []byte

	// AllowedOrigins is the CORS allowlist for browser cross-origin requests.
	// Derived from CORS_ALLOWED_ORIGINS (comma-separated, may be "*") when set;
	// otherwise from PublicBaseURL — permissive ("*") for localhost dev so the
	// Vite dev server can reach the API, locked to the app's own origin in
	// production (where the SPA is served same-origin behind nginx). Non-browser
	// clients (git, curl, server-side MCP) don't send Origin and are unaffected.
	AllowedOrigins []string

	MarketplaceName string
	DefaultLicense  string

	// EnterpriseMode flips the "connect" UI from a per-user, personal-token
	// setup to a team-managed one: the Connect tab and a plugin's connect info
	// lead with how an admin rolls the marketplace / plugins / MCP server out
	// via Claude Code managed settings, and the per-user token instructions move
	// behind an "expert mode" toggle. Purely presentational — it changes no auth
	// or capability, so it's safe to expose to the unauthenticated config call.
	EnterpriseMode bool

	AuthMode string // "password" (default) or "oidc"

	OIDCIssuerURL    string
	OIDCClientID     string
	OIDCClientSecret string
	OIDCRedirectURL  string // defaults to PublicBaseURL + "/auth/callback/oidc"
	OIDCScopes       string // space-separated; defaults to "openid email profile"

	// AllowedGoogleWorkspaceDomains, when non-empty, restricts Google sign-in
	// to ID tokens whose `hd` claim is in this list. Only applied when the
	// issuer is Google — generic OIDC providers (e.g. dev/test IdPs) are not
	// affected, so an empty list also means "no restriction".
	AllowedGoogleWorkspaceDomains []string

	AnthropicAPIKey string
	AnthropicModel  string

	// MetricsToken, when non-empty, gates /metrics with Bearer auth. Default
	// is open — relies on the public ingress not routing /metrics.
	MetricsToken string

	// RematerializeOnStartup, when true, re-builds all git repos from the
	// database in a background goroutine after the server starts. Use this
	// when the data dir is ephemeral (emptyDir / no PVC).
	RematerializeOnStartup bool

	// ExternalGitRemoteURL, when non-empty, enables one-way sync of the whole
	// marketplace to a single external git repository (GitHub, GitLab, etc.).
	// On every plugin materialize or delete the backend rewrites the
	// plugins/<name>/ subtree in a checked-out clone of this remote, commits,
	// and pushes. Internal per-plugin repos under /data/repos/ are unaffected.
	// Push failures always log a WARN and let the internal write succeed —
	// the database remains the source of truth.
	ExternalGitRemoteURL string
	ExternalGitBranch    string
	ExternalGitUsername  string
	ExternalGitToken     string
	// ExternalGitProvider forces "github" or "gitlab" for hosts that can't
	// be recognised by name (e.g. self-hosted GitLab at git.example.com).
	// Empty means detect from the remote host.
	ExternalGitProvider string

	// MCPOAuthClientID / MCPOAuthClientSecret enable OAuth 2.1 Authorization
	// Code + PKCE on the /mcp endpoint. Both must be set or both empty.
	// MCPOAuthRedirectURIs is the allowlist of callback URIs the OAuth client
	// may request; defaults to Claude.ai's hosted MCP connector callback URL.
	MCPOAuthClientID     string
	MCPOAuthClientSecret string
	MCPOAuthRedirectURIs []string

	// Skill security audit. When AuditEnabled is true and an Anthropic API key
	// is configured, a background job re-evaluates every skill on AuditInterval
	// for malicious/harmful behavior and stores the verdict. Results whose risk
	// score reaches AuditThreshold (0-100) trigger an alert email to
	// AuditAlertEmails (requires SMTP to be configured).
	AuditEnabled     bool
	AuditInterval    time.Duration
	AuditThreshold   int
	AuditAlertEmails []string

	// AuditOnChange, when true (and an Anthropic API key is configured),
	// audits a single skill immediately whenever it is created or changed
	// (its SKILL.md, metadata, or any attached file), independent of the
	// scheduled sweep. Off by default. Verdicts reuse AuditThreshold and
	// AuditAlertEmails.
	AuditOnChange bool

	// SMTP settings for outbound notification email. Empty SMTPHost disables
	// all email; the audit job then logs alerts instead of sending them.
	SMTPHost     string
	SMTPPort     int
	SMTPUsername string
	SMTPPassword string
	SMTPFrom     string
	SMTPUseTLS   bool
}

// RequiresUserApproval reports whether new users must be approved by an
// existing approved user before they can access the system. The flow is
// engaged only for OIDC mode without a Google Workspace domain allowlist —
// password and "corporate" (domain-restricted) OIDC deployments still admit
// users immediately.
func (c Config) RequiresUserApproval() bool {
	return c.AuthMode == "oidc" && len(c.AllowedGoogleWorkspaceDomains) == 0
}

func Load() Config {
	c := Config{
		DatabaseURL:   getenv("DATABASE_URL", "postgres://marketplace:marketplace@localhost:5432/marketplace?sslmode=disable"),
		JWTSecret:     getenv("JWT_SECRET", defaultJWTSecret),
		ListenAddr:    getenv("LISTEN_ADDR", ":8080"),
		DataDir:       getenv("DATA_DIR", "./data"),
		PublicBaseURL: getenv("PUBLIC_BASE_URL", "http://localhost:8080"),

		MarketplaceName: getenv("MARKETPLACE_NAME", "oglimmer-marketplace"),
		DefaultLicense:  getenv("DEFAULT_LICENSE", "MIT"),

		EnterpriseMode: getenv("ENTERPRISE_MODE", "false") == "true",

		AuthMode: strings.ToLower(getenv("AUTH_MODE", "password")),

		OIDCIssuerURL:    strings.TrimRight(getenv("OIDC_ISSUER_URL", ""), "/"),
		OIDCClientID:     getenv("OIDC_CLIENT_ID", ""),
		OIDCClientSecret: getenv("OIDC_CLIENT_SECRET", ""),
		OIDCRedirectURL:  getenv("OIDC_REDIRECT_URL", ""),
		OIDCScopes:       getenv("OIDC_SCOPES", "openid email profile"),

		AllowedGoogleWorkspaceDomains: parseDomainList(getenv("OIDC_GOOGLE_WORKSPACE_DOMAINS", "")),

		AnthropicAPIKey: getenv("ANTHROPIC_API_KEY", ""),
		AnthropicModel:  getenv("ANTHROPIC_MODEL", "claude-sonnet-4-6"),

		MetricsToken: getenv("METRICS_TOKEN", ""),

		RematerializeOnStartup: os.Getenv("REMATERIALIZE_ON_STARTUP") == "true",

		ExternalGitRemoteURL: strings.TrimSpace(getenv("EXTERNAL_GIT_REMOTE_URL", "")),
		ExternalGitBranch:    strings.TrimSpace(getenv("EXTERNAL_GIT_BRANCH", "main")),
		ExternalGitUsername:  strings.TrimSpace(getenv("EXTERNAL_GIT_USERNAME", "")),
		ExternalGitToken:     getenv("EXTERNAL_GIT_TOKEN", ""),
		ExternalGitProvider:  strings.ToLower(strings.TrimSpace(getenv("EXTERNAL_GIT_PROVIDER", ""))),

		MCPOAuthClientID:     getenv("MCP_OAUTH_CLIENT_ID", ""),
		MCPOAuthClientSecret: getenv("MCP_OAUTH_CLIENT_SECRET", ""),
		MCPOAuthRedirectURIs: parseURIList(getenv("MCP_OAUTH_REDIRECT_URIS",
			"https://claude.ai/api/mcp/auth_callback")),

		AuditEnabled:     getenv("AUDIT_ENABLED", "true") != "false",
		AuditInterval:    parseDuration(getenv("AUDIT_INTERVAL", "24h"), 24*time.Hour),
		AuditThreshold:   parseInt(getenv("AUDIT_ALERT_THRESHOLD", "70"), 70),
		AuditAlertEmails: parseDomainList(getenv("AUDIT_ALERT_EMAILS", "")),
		AuditOnChange:    getenv("AUDIT_ON_CHANGE", "false") == "true",

		SMTPHost:     strings.TrimSpace(getenv("SMTP_HOST", "")),
		SMTPPort:     parseInt(getenv("SMTP_PORT", "587"), 587),
		SMTPUsername: getenv("SMTP_USERNAME", ""),
		SMTPPassword: getenv("SMTP_PASSWORD", ""),
		SMTPFrom:     strings.TrimSpace(getenv("SMTP_FROM", "")),
		SMTPUseTLS:   getenv("SMTP_USE_TLS", "true") == "true",
	}
	if c.AuditThreshold < 0 {
		c.AuditThreshold = 0
	}
	if c.AuditThreshold > 100 {
		c.AuditThreshold = 100
	}
	if c.ExternalGitBranch == "" {
		c.ExternalGitBranch = "main"
	}
	if (c.MCPOAuthClientID == "") != (c.MCPOAuthClientSecret == "") {
		log.Fatalf("MCP_OAUTH_CLIENT_ID and MCP_OAUTH_CLIENT_SECRET must both be set or both be empty")
	}
	if c.AuthMode != "password" && c.AuthMode != "oidc" {
		log.Fatalf("AUTH_MODE must be 'password' or 'oidc', got %q", c.AuthMode)
	}
	if c.AuthMode == "password" {
		// password mode is a dev-only convenience: no login rate limiting and
		// open self-service registration. Production must run AUTH_MODE=oidc.
		// See README.md ("Authentication") and docs/security-hardening-plan.md.
		log.Printf("WARN: AUTH_MODE=password is for local development only — set AUTH_MODE=oidc for any production deployment")
	}
	// Refuse to boot with a forgeable JWT signing key. The default value lives
	// in this repo, so signing real tokens with it lets anyone mint a session
	// for any user. ALLOW_INSECURE_JWT_SECRET=true is a local-dev escape hatch.
	if insecureJWTSecret(c.JWTSecret) {
		if getenv("ALLOW_INSECURE_JWT_SECRET", "") != "true" {
			log.Fatalf("JWT_SECRET is the in-repo default or shorter than %d characters — set a unique value generated with `openssl rand -hex 32`. For local development only, set ALLOW_INSECURE_JWT_SECRET=true.", minJWTSecretLen)
		}
		log.Printf("WARN: JWT_SECRET is insecure (default or under %d chars) — permitted only because ALLOW_INSECURE_JWT_SECRET=true; never do this in production", minJWTSecretLen)
	}
	if err := checkAuditGateConfig(c); err != nil {
		log.Fatalf("%v", err)
	}
	// DataDir is used as a git remote URL for the per-plugin work tree's
	// `origin`; a relative path would be resolved against the work tree's
	// cwd at push time and fail. Absolute paths from Docker/Helm pass
	// through unchanged.
	if abs, err := filepath.Abs(c.DataDir); err == nil {
		c.DataDir = abs
	}
	if c.OIDCRedirectURL == "" {
		c.OIDCRedirectURL = strings.TrimRight(c.PublicBaseURL, "/") + "/api/auth/oidc/callback"
	}
	if c.AuthMode == "oidc" && len(c.AllowedGoogleWorkspaceDomains) == 0 {
		log.Printf("WARN: AUTH_MODE=oidc but OIDC_GOOGLE_WORKSPACE_DOMAINS is empty — Google Workspace domain restriction is disabled")
	}
	c.APITokenKey = deriveAPITokenKey(getenv("API_TOKEN_ENC_KEY", ""), c.JWTSecret)
	c.AllowedOrigins = deriveAllowedOrigins(c.PublicBaseURL, getenv("CORS_ALLOWED_ORIGINS", ""))
	if len(c.AllowedOrigins) == 1 && c.AllowedOrigins[0] == "*" {
		log.Printf("WARN: CORS allows any origin (*) — set CORS_ALLOWED_ORIGINS or a non-localhost PUBLIC_BASE_URL to lock this down in production")
	}
	return c
}

// deriveAPITokenKey returns the 32-byte AES-256 key used to encrypt API tokens
// at rest. An explicit API_TOKEN_ENC_KEY (64 hex chars) is used verbatim;
// otherwise the key is derived from JWT_SECRET with a domain-separation label.
//
// Deriving from JWT_SECRET is safe because API-token *authentication* uses a
// separate SHA-256 hash, not this key — so a key change never locks anyone out.
// The only consequence of rotating JWT_SECRET without a dedicated key is that
// previously stored tokens become non-displayable (the holder regenerates to
// get a freshly shown token; the old token keeps authenticating until then).
func deriveAPITokenKey(explicit, jwtSecret string) []byte {
	if explicit != "" {
		b, err := hex.DecodeString(strings.TrimSpace(explicit))
		if err != nil || len(b) != 32 {
			log.Fatalf("API_TOKEN_ENC_KEY must be 64 hex characters (32 bytes); generate with `openssl rand -hex 32`")
		}
		return b
	}
	sum := sha256.Sum256([]byte("api-token-enc:v1\x00" + jwtSecret))
	return sum[:]
}

// checkAuditGateConfig refuses the audit gate without an API key. The gate
// (AUDIT_ON_CHANGE=true) promises that no changed skill or agent is published
// before the security check passed; without a key no check can run, and the
// operator asked for a guarantee the server could not keep. Starting anyway
// would publish every write at once, so the server does not start.
func checkAuditGateConfig(c Config) error {
	if c.AuditOnChange && strings.TrimSpace(c.AnthropicAPIKey) == "" {
		return errors.New("AUDIT_ON_CHANGE=true needs ANTHROPIC_API_KEY: the audit gate publishes changed skills and agents only after the security check, which cannot run without a key — set ANTHROPIC_API_KEY or set AUDIT_ON_CHANGE=false")
	}
	return nil
}

// insecureJWTSecret reports whether a JWT signing secret is unsafe to sign real
// tokens with — i.e. it's the in-repo default or shorter than minJWTSecretLen.
func insecureJWTSecret(s string) bool {
	return s == defaultJWTSecret || len(s) < minJWTSecretLen
}

// deriveAllowedOrigins builds the CORS allowlist. An explicit
// CORS_ALLOWED_ORIGINS (comma-separated, may be "*") always wins. Otherwise it
// derives from the public base URL: localhost/loopback deployments get "*" so
// the Vite dev server (served from a different port) can call the API, while a
// real host is locked to its own origin. Production serves the SPA same-origin
// behind nginx, so the locked origin doesn't restrict legitimate browser
// traffic; git/curl/server-side MCP don't use CORS and are unaffected.
func deriveAllowedOrigins(publicBaseURL, override string) []string {
	if o := parseURIList(override); len(o) > 0 {
		return o
	}
	u, err := url.Parse(strings.TrimSpace(publicBaseURL))
	if err != nil || u.Host == "" {
		return []string{"*"}
	}
	switch u.Hostname() {
	case "localhost", "127.0.0.1", "::1":
		return []string{"*"}
	}
	return []string{u.Scheme + "://" + u.Host}
}

// parseDuration parses a Go duration string (e.g. "24h", "168h", "30m"),
// falling back to def on empty or invalid input.
func parseDuration(s string, def time.Duration) time.Duration {
	s = strings.TrimSpace(s)
	if s == "" {
		return def
	}
	d, err := time.ParseDuration(s)
	if err != nil || d <= 0 {
		log.Printf("WARN: invalid duration %q, using %s", s, def)
		return def
	}
	return d
}

// parseInt parses a base-10 integer, falling back to def on empty or invalid input.
func parseInt(s string, def int) int {
	s = strings.TrimSpace(s)
	if s == "" {
		return def
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		log.Printf("WARN: invalid integer %q, using %d", s, def)
		return def
	}
	return n
}

func getenv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// parseURIList splits a comma-separated list of URIs, trimming whitespace.
// Unlike parseDomainList it does NOT lowercase, because URI paths are case-sensitive.
func parseURIList(s string) []string {
	if s == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func parseDomainList(s string) []string {
	if s == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.ToLower(strings.TrimSpace(p))
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}
