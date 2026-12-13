package sitemaps

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"unicode"
)

const (
	DefaultCacheTTLSecs     uint64 = 3600
	DefaultIndexNowEndpoint        = "https://api.indexnow.org/indexnow"
	DefaultSitemapPath             = "/sitemap.xml"
	DefaultRobotsPath              = "/robots.txt"
	MinIndexNowKeyLen              = 8
	MaxIndexNowKeyLen              = 128
)

// Config configures XML sitemap generation, robots.txt serving, and IndexNow submissions.
type Config struct {
	// BaseURL is the canonical origin-only site URL (http:// or https://, no path/query/fragment).
	// Falls back to APP_URL when registered in a Laravel app.
	BaseURL string

	// CacheTTLSecs controls Cache-Control max-age and server-side XML caching (default 3600).
	CacheTTLSecs uint64

	// IndexNowKey is the 8..=128 ASCII alphanumeric/'-' verification key (redacted in String()).
	IndexNowKey string

	// IndexNowEndpoint is the IndexNow submission URL (default https://api.indexnow.org/indexnow).
	IndexNowEndpoint string

	// AllowInsecureEndpoint allows plain http:// for IndexNowEndpoint (disabled by default).
	AllowInsecureEndpoint bool

	// AllowedImageHosts is a comma-separated list of external CDN hostnames allowed in <image:loc>.
	AllowedImageHosts string

	// SitemapPath is the mounted GET route for sitemap.xml (default "/sitemap.xml").
	SitemapPath string

	// RobotsPath is the mounted GET route for robots.txt (default "/robots.txt").
	RobotsPath string

	// MountRoutes controls whether Register mounts /sitemap.xml and /robots.txt (default true).
	MountRoutes bool

	// MountIndexNowKeyRoute mounts GET /{key}.txt when IndexNowKey is configured (default true).
	MountIndexNowKeyRoute bool

	// URLs is an optional static list of URLs served by GET /sitemap.xml.
	URLs []SitemapURL

	// URLProvider optionally generates sitemap URLs dynamically when cache misses.
	URLProvider func(ctx context.Context) ([]SitemapURL, error)

	// RobotsAllow and RobotsDisallow configure the default GET /robots.txt response.
	RobotsAllow      []string
	RobotsDisallow   []string
	RobotsSitemapURL string

	// RobotsBuilder optionally builds a custom robots.txt document per request.
	RobotsBuilder func(ctx context.Context) (string, error)

	// HTTPClient overrides the outbound HTTP client for IndexNow submissions.
	HTTPClient *http.Client

	// OnCacheError optionally receives non-fatal cache read, write, or invalidation errors.
	// When nil, cache errors are logged via slog.WarnContext.
	OnCacheError func(ctx context.Context, op, key string, err error)
}

// DefaultConfig returns safe defaults matching laravel-rust-sitemaps.
func DefaultConfig() Config {
	return Config{
		CacheTTLSecs:          DefaultCacheTTLSecs,
		IndexNowEndpoint:      DefaultIndexNowEndpoint,
		SitemapPath:           DefaultSitemapPath,
		RobotsPath:            DefaultRobotsPath,
		MountRoutes:           true,
		MountIndexNowKeyRoute: true,
	}
}

// String redacts IndexNowKey and any credentials in URLs.
func (c Config) String() string {
	key := ""
	if strings.TrimSpace(c.IndexNowKey) != "" {
		key = "[REDACTED]"
	}
	return fmt.Sprintf(
		"Config{BaseURL:%q, CacheTTLSecs:%d, IndexNowKey:%q, IndexNowEndpoint:%q, AllowInsecureEndpoint:%v, AllowedImageHosts:%q}",
		redactURLForDebug(c.BaseURL), c.CacheTTLSecs, key, redactURLForDebug(c.IndexNowEndpoint), c.AllowInsecureEndpoint, c.AllowedImageHosts,
	)
}

func redactURLForDebug(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "[INVALID_URL]"
	}
	return fmt.Sprintf("%s://%s%s", u.Scheme, u.Host, u.Path)
}

func hasControlOrIllegalUnicode(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) || r == '\uFFFE' || r == '\uFFFF' {
			return true
		}
	}
	return false
}

// ValidateBaseURL strictly validates an origin-only http(s) URL (no path, query, fragment, userinfo,
// control characters, or backslashes).
func ValidateBaseURL(raw string) (*url.URL, error) {
	if hasControlOrIllegalUnicode(raw) {
		return nil, wrapError(ErrInvalidBaseURL, "base URL must not contain control or illegal Unicode characters", nil)
	}
	if strings.Contains(raw, `\`) {
		return nil, wrapError(ErrInvalidBaseURL, "base URL must not contain backslashes", nil)
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, wrapError(ErrInvalidBaseURL, "base URL must not be empty", nil)
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return nil, wrapError(ErrInvalidBaseURL, "base URL is not valid URL syntax", err)
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, wrapError(ErrInvalidBaseURL, fmt.Sprintf("scheme %q is not allowed; expected http or https", parsed.Scheme), nil)
	}
	if parsed.Hostname() == "" {
		return nil, wrapError(ErrInvalidBaseURL, "base URL must include a host", nil)
	}
	if parsed.User != nil {
		return nil, wrapError(ErrInvalidBaseURL, "base URL must not contain embedded credentials", nil)
	}
	if parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" {
		return nil, wrapError(ErrInvalidBaseURL, "base URL must not contain query parameters or fragments", nil)
	}
	if parsed.Path != "" && parsed.Path != "/" {
		return nil, wrapError(ErrInvalidBaseURL, "base URL must be an origin without a path component", nil)
	}
	parsed.Scheme = scheme
	parsed.Host = strings.ToLower(parsed.Host)
	parsed.Path = "/"
	return parsed, nil
}

// ValidateIndexNowKey validates an IndexNow key per protocol rules (8..=128 ASCII alnum or '-').
func ValidateIndexNowKey(raw string) (string, error) {
	if hasControlOrIllegalUnicode(raw) {
		return "", ErrInvalidIndexNowKey
	}
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) < MinIndexNowKeyLen || len(trimmed) > MaxIndexNowKeyLen {
		return "", ErrInvalidIndexNowKey
	}
	for i := 0; i < len(trimmed); i++ {
		b := trimmed[i]
		if !((b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '-') {
			return "", ErrInvalidIndexNowKey
		}
	}
	return trimmed, nil
}

// ResolvedBaseURL validates and returns Config.BaseURL.
func (c *Config) ResolvedBaseURL() (*url.URL, error) {
	if hasControlOrIllegalUnicode(c.BaseURL) {
		return nil, wrapError(ErrInvalidBaseURL, "base URL must not contain control or illegal Unicode characters", nil)
	}
	trimmed := strings.TrimSpace(c.BaseURL)
	if trimmed == "" {
		return nil, wrapError(ErrInvalidBaseURL, "SITEMAPS_BASE_URL is not configured", nil)
	}
	return ValidateBaseURL(trimmed)
}

// ValidatedIndexNowKey returns the validated IndexNow key or an error if missing/invalid.
func (c *Config) ValidatedIndexNowKey() (string, error) {
	if hasControlOrIllegalUnicode(c.IndexNowKey) {
		return "", ErrInvalidIndexNowKey
	}
	trimmed := strings.TrimSpace(c.IndexNowKey)
	if trimmed == "" {
		return "", ErrMissingIndexNowKey
	}
	return ValidateIndexNowKey(trimmed)
}

// ValidatedIndexNowEndpoint validates the IndexNow submission URL.
func (c *Config) ValidatedIndexNowEndpoint() (*url.URL, error) {
	ep := c.IndexNowEndpoint
	if strings.TrimSpace(ep) == "" {
		ep = DefaultIndexNowEndpoint
	}
	if hasControlOrIllegalUnicode(ep) {
		return nil, wrapError(ErrInvalidIndexNowEndpt, "endpoint URL must not contain control or illegal Unicode characters", nil)
	}
	if strings.Contains(ep, `\`) {
		return nil, wrapError(ErrInvalidIndexNowEndpt, "endpoint URL must not contain backslashes", nil)
	}
	parsed, err := url.Parse(strings.TrimSpace(ep))
	if err != nil {
		return nil, wrapError(ErrInvalidIndexNowEndpt, "endpoint URL is not valid URL syntax", err)
	}
	scheme := strings.ToLower(parsed.Scheme)
	allowedScheme := scheme == "https" || (c.AllowInsecureEndpoint && scheme == "http")
	if !allowedScheme || parsed.Hostname() == "" {
		if c.AllowInsecureEndpoint {
			return nil, wrapError(ErrInvalidIndexNowEndpt, "endpoint URL must use http or https with a valid host", nil)
		}
		return nil, wrapError(ErrInvalidIndexNowEndpt, "endpoint URL must use https with a valid host", nil)
	}
	if parsed.User != nil {
		return nil, wrapError(ErrInvalidIndexNowEndpt, "endpoint URL must not contain embedded credentials", nil)
	}
	if parsed.Fragment != "" {
		return nil, wrapError(ErrInvalidIndexNowEndpt, "endpoint URL must not contain fragments", nil)
	}
	return parsed, nil
}

// ParsedAllowedImageHosts parses comma-separated allowed external image hostnames.
func (c *Config) ParsedAllowedImageHosts() []string {
	if strings.TrimSpace(c.AllowedImageHosts) == "" {
		return nil
	}
	parts := strings.Split(c.AllowedImageHosts, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		h := strings.ToLower(strings.TrimSpace(p))
		if h != "" {
			out = append(out, h)
		}
	}
	return out
}

func normalizeRoutePath(raw, fallback string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || !strings.HasPrefix(trimmed, "/") || hasControlOrIllegalUnicode(trimmed) {
		return fallback
	}
	return trimmed
}
