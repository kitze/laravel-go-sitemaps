package sitemaps

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.laravel.com/cache"
	"go.laravel.com/web"
)

const (
	privateCacheControl = "private, no-store"
	maxCacheTTLSecs     = uint64(math.MaxInt64 / int64(time.Second))
	maxCacheTTLDuration = time.Duration(maxCacheTTLSecs) * time.Second
	minCacheGenTTL      = 30 * 24 * time.Hour
)

type cachedSitemapEntry struct {
	XML  string `json:"xml"`
	ETag string `json:"etag"`
}

type sitemapFlightKey struct {
	cache *cache.Cache
	key   string
	gen   int64
}

type sitemapFlightCall struct {
	waiters  int
	done     chan struct{}
	cancel   context.CancelFunc
	entry    cachedSitemapEntry
	err      error
	panicked bool
	panicVal any
}

type sitemapFlightGroup struct {
	mu    sync.Mutex
	calls map[sitemapFlightKey]*sitemapFlightCall
}

var sitemapFlights sitemapFlightGroup

func (g *sitemapFlightGroup) do(ctx context.Context, key sitemapFlightKey, fn func(context.Context) (cachedSitemapEntry, error)) (cachedSitemapEntry, error) {
	if err := ctx.Err(); err != nil {
		return cachedSitemapEntry{}, err
	}

	g.mu.Lock()
	if g.calls == nil {
		g.calls = make(map[sitemapFlightKey]*sitemapFlightCall)
	}
	call, exists := g.calls[key]
	if exists {
		call.waiters++
		g.mu.Unlock()
	} else {
		buildCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		call = &sitemapFlightCall{
			waiters: 1,
			done:    make(chan struct{}),
			cancel:  cancel,
		}
		g.calls[key] = call
		g.mu.Unlock()

		go func() {
			defer func() {
				if rec := recover(); rec != nil {
					call.panicked = true
					call.panicVal = rec
				}
				g.mu.Lock()
				if g.calls[key] == call {
					delete(g.calls, key)
				}
				g.mu.Unlock()
				cancel()
				close(call.done)
			}()
			call.entry, call.err = fn(buildCtx)
		}()
	}

	select {
	case <-call.done:
		if call.panicked {
			panic(call.panicVal)
		}
		return call.entry, call.err
	case <-ctx.Done():
		var shouldCancel bool
		g.mu.Lock()
		call.waiters--
		if call.waiters == 0 && g.calls[key] == call {
			delete(g.calls, key)
			shouldCancel = true
		}
		g.mu.Unlock()
		if shouldCancel {
			call.cancel()
		}
		return cachedSitemapEntry{}, ctx.Err()
	}
}

func validateCacheTTLSecs(ttlSecs uint64) (time.Duration, error) {
	if ttlSecs > maxCacheTTLSecs {
		return 0, wrapError(ErrInvalidInput, "cache TTL exceeds time.Duration range", nil)
	}
	return time.Duration(ttlSecs) * time.Second, nil
}

func cacheGenTTLFor(ttl time.Duration) time.Duration {
	if ttl >= maxCacheTTLDuration/2 {
		return maxCacheTTLDuration
	}
	if doubled := ttl * 2; doubled > minCacheGenTTL {
		return doubled
	}
	return minCacheGenTTL
}

func cacheGenKey(cacheKey string) string {
	return "sitemaps:gen:" + cacheKey
}

func xmlCacheKey(cacheKey string, gen int64) string {
	if gen == 0 {
		return "sitemaps:xml:" + cacheKey
	}
	return "sitemaps:xml:" + cacheKey + ":g" + strconv.FormatInt(gen, 10)
}

func reportCacheError(ctx context.Context, onErr func(context.Context, string, string, error), op, key string, err error) {
	if err == nil {
		return
	}
	if onErr != nil {
		onErr(ctx, op, key, err)
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	slog.WarnContext(ctx, "sitemaps cache operation failed", "op", op, "key", key, "error", err)
}

func readCacheGen(ctx context.Context, c *cache.Cache, cacheKey string, onErr func(context.Context, string, string, error)) int64 {
	genKey := cacheGenKey(cacheKey)
	gen, ok, err := c.Get[int64](ctx, genKey)
	if err != nil {
		reportCacheError(ctx, onErr, "get_gen", genKey, err)
		return 0
	}
	if !ok {
		return 0
	}
	return gen
}

func invalidateSitemapCache(ctx context.Context, cacheKey string, ttlSecs uint64) error {
	c := laravelCacheFrom(ctx)
	if c == nil {
		return nil
	}
	var genTTL time.Duration
	if ttl, err := validateCacheTTLSecs(ttlSecs); err == nil {
		genTTL = cacheGenTTLFor(ttl)
	} else {
		genTTL = minCacheGenTTL
	}

	genKey := cacheGenKey(cacheKey)
	newGen, err := c.IncrementOrAdd(ctx, genKey, 1, genTTL)
	if err != nil {
		return err
	}
	if newGen > 1 {
		if _, err := c.Touch(ctx, genKey, genTTL); err != nil {
			return err
		}
	}
	prevXMLKey := xmlCacheKey(cacheKey, newGen-1)
	if err := c.Forget(ctx, prevXMLKey); err != nil {
		return err
	}
	return nil
}

// ComputeETag computes a deterministic strong quoted SHA-256 ETag (`"<32-hex>"`).
func ComputeETag(data []byte) string {
	sum := sha256.Sum256(data)
	return `"` + hex.EncodeToString(sum[:16]) + `"`
}

// IfNoneMatchMatches checks a GET/HEAD request's If-None-Match header(s) against etag per RFC 9110 §13.1.2.
func IfNoneMatchMatches(r *web.Request, etag string) bool {
	if r == nil || (r.Method != http.MethodGet && r.Method != http.MethodHead) {
		return false
	}
	return ETagHeadersMatch(r.Header.Values("If-None-Match"), etag)
}

// ETagHeadersMatch implements RFC 9110 §13.1.2 weak entity-tag comparison across multiple headers,
// quoted commas, case-sensitive W/ prefix, and sole wildcard *.
func ETagHeadersMatch(headerValues []string, etag string) bool {
	if len(headerValues) == 0 {
		return false
	}
	targetOpaque, ok := parseOpaqueEntityTag(strings.TrimSpace(etag))
	if !ok {
		return false
	}
	if len(headerValues) == 1 && strings.TrimSpace(headerValues[0]) == "*" {
		return true
	}
	for _, val := range headerValues {
		for _, candidate := range splitEntityTagList(val) {
			if opaque, valid := parseOpaqueEntityTag(candidate); valid && opaque == targetOpaque {
				return true
			}
		}
	}
	return false
}

func parseOpaqueEntityTag(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	// Case-sensitive weak prefix per RFC 9110 §8.8.3 ("W/").
	opaque := strings.TrimPrefix(trimmed, "W/")
	if len(opaque) < 2 || opaque[0] != '"' || opaque[len(opaque)-1] != '"' {
		return "", false
	}
	inner := opaque[1 : len(opaque)-1]
	for i := 0; i < len(inner); i++ {
		b := inner[i]
		if b == '"' || b < 0x21 || b == 0x7f {
			return "", false
		}
	}
	return opaque, true
}

func splitEntityTagList(input string) []string {
	var parts []string
	inQuotes := false
	start := 0
	for i := 0; i < len(input); i++ {
		switch input[i] {
		case '"':
			inQuotes = !inQuotes
		case ',':
			if !inQuotes {
				if part := strings.TrimSpace(input[start:i]); part != "" {
					parts = append(parts, part)
				}
				start = i + 1
			}
		}
	}
	if tail := strings.TrimSpace(input[start:]); tail != "" {
		parts = append(parts, tail)
	}
	return parts
}

func formatPublicCacheControl(maxAgeSecs uint64) string {
	if maxAgeSecs == 0 {
		return "public, max-age=0, must-revalidate"
	}
	return fmt.Sprintf("public, max-age=%d", maxAgeSecs)
}

func xmlResponseWithETag(xmlBody, etag string, r *web.Request, cacheControl string) *web.Response {
	if IfNoneMatchMatches(r, etag) {
		return (&web.Response{Status: http.StatusNotModified, Header: make(http.Header)}).
			WithHeader("ETag", etag).
			WithHeader("Cache-Control", cacheControl).
			WithHeader("X-Content-Type-Options", "nosniff")
	}
	return web.Text(xmlBody).
		WithStatus(http.StatusOK).
		WithHeader("Content-Type", "application/xml; charset=utf-8").
		WithHeader("ETag", etag).
		WithHeader("Cache-Control", cacheControl).
		WithHeader("X-Content-Type-Options", "nosniff")
}

// PublicXMLResponse serves a publicly cacheable XML sitemap with ETag and conditional 304 support.
func PublicXMLResponse(xmlBody string, r *web.Request, maxAgeSecs uint64) *web.Response {
	return XMLResponseWithCacheControl(xmlBody, r, formatPublicCacheControl(maxAgeSecs))
}

// PrivateXMLResponse serves a private, non-shared XML sitemap (Cache-Control: private, no-store).
func PrivateXMLResponse(xmlBody string, r *web.Request) *web.Response {
	return XMLResponseWithCacheControl(xmlBody, r, privateCacheControl)
}

// XMLResponse is an alias for PublicXMLResponse.
func XMLResponse(xmlBody string, r *web.Request, maxAgeSecs uint64) *web.Response {
	return PublicXMLResponse(xmlBody, r, maxAgeSecs)
}

// XMLResponseWithCacheControl serves an XML sitemap with a custom Cache-Control header.
func XMLResponseWithCacheControl(xmlBody string, r *web.Request, cacheControl string) *web.Response {
	etag := ComputeETag([]byte(xmlBody))
	return xmlResponseWithETag(xmlBody, etag, r, cacheControl)
}

// CachedXMLResponse serves a public XML sitemap backed by Laravel's cache store (when ttlSecs > 0).
// Concurrent cache misses for the same cache key coalesce into a single build, and conditional
// GET/HEAD requests matching the cached ETag return 304 without calling build.
func CachedXMLResponse(ctx context.Context, cacheKey string, r *web.Request, ttlSecs uint64, build func(ctx context.Context) (string, error)) (*web.Response, error) {
	return cachedXMLResponse(ctx, cacheKey, r, ttlSecs, build, nil)
}

func cachedXMLResponse(ctx context.Context, cacheKey string, r *web.Request, ttlSecs uint64, build func(ctx context.Context) (string, error), onCacheError func(context.Context, string, string, error)) (*web.Response, error) {
	ttl, err := validateCacheTTLSecs(ttlSecs)
	if err != nil {
		return nil, err
	}
	cc := formatPublicCacheControl(ttlSecs)
	c := laravelCacheFrom(ctx)

	if ttlSecs > 0 && c != nil {
		gen := readCacheGen(ctx, c, cacheKey, onCacheError)
		xmlKey := xmlCacheKey(cacheKey, gen)

		if entry, ok, getErr := c.Get[cachedSitemapEntry](ctx, xmlKey); getErr == nil && ok {
			return xmlResponseWithETag(entry.XML, entry.ETag, r, cc), nil
		} else if getErr != nil {
			reportCacheError(ctx, onCacheError, "get", xmlKey, getErr)
		}

		entry, buildErr := sitemapFlights.do(ctx, sitemapFlightKey{
			cache: c,
			key:   cacheKey,
			gen:   gen,
		}, func(buildCtx context.Context) (cachedSitemapEntry, error) {
			// Recheck cache in case another flight just populated this generation.
			if cached, ok, getErr := c.Get[cachedSitemapEntry](buildCtx, xmlKey); getErr == nil && ok {
				return cached, nil
			} else if getErr != nil {
				reportCacheError(buildCtx, onCacheError, "get", xmlKey, getErr)
			}

			xmlBody, err := build(buildCtx)
			if err != nil {
				return cachedSitemapEntry{}, err
			}
			built := cachedSitemapEntry{
				XML:  xmlBody,
				ETag: ComputeETag([]byte(xmlBody)),
			}

			// Only write to cache if this generation has not been invalidated while building.
			curGen, ok, genErr := c.Get[int64](buildCtx, cacheGenKey(cacheKey))
			if genErr != nil {
				reportCacheError(buildCtx, onCacheError, "get_gen", cacheGenKey(cacheKey), genErr)
			} else {
				if !ok {
					curGen = 0
				}
				if curGen == gen {
					if putErr := c.Put(buildCtx, xmlKey, built, ttl); putErr != nil {
						reportCacheError(buildCtx, onCacheError, "put", xmlKey, putErr)
					}
				}
			}
			return built, nil
		})
		if buildErr != nil {
			return nil, buildErr
		}
		return xmlResponseWithETag(entry.XML, entry.ETag, r, cc), nil
	}

	xmlBody, err := build(ctx)
	if err != nil {
		return nil, err
	}
	etag := ComputeETag([]byte(xmlBody))
	return xmlResponseWithETag(xmlBody, etag, r, cc), nil
}

func laravelCacheFrom(ctx context.Context) (c *cache.Cache) {
	if ctx == nil {
		return nil
	}
	defer func() {
		if recover() != nil {
			c = nil
		}
	}()
	return cache.From(ctx)
}

func hasLaravelCache(ctx context.Context) bool {
	return laravelCacheFrom(ctx) != nil
}

// --- robots.txt builder & response helpers ---

// RobotsRuleGroup represents a User-agent block in robots.txt.
type RobotsRuleGroup struct {
	UserAgent  string
	Allow      []string
	Disallow   []string
	CrawlDelay int
}

// RobotsBuilder builds a strictly validated robots.txt document.
type RobotsBuilder struct {
	groups   []RobotsRuleGroup
	sitemaps []string
}

// NewRobots creates an empty RobotsBuilder.
func NewRobots() *RobotsBuilder { return &RobotsBuilder{} }

// Group appends a User-agent rule block.
func (rb *RobotsBuilder) Group(userAgent string, allow, disallow []string) *RobotsBuilder {
	rb.groups = append(rb.groups, RobotsRuleGroup{
		UserAgent: userAgent,
		Allow:     append([]string(nil), allow...),
		Disallow:  append([]string(nil), disallow...),
	})
	return rb
}

// Sitemap appends a Sitemap directive URL.
func (rb *RobotsBuilder) Sitemap(sitemapURL string) *RobotsBuilder {
	rb.sitemaps = append(rb.sitemaps, sitemapURL)
	return rb
}

// Build validates every directive and renders robots.txt.
func (rb *RobotsBuilder) Build() (string, error) {
	var body strings.Builder
	groups := rb.groups
	if len(groups) == 0 {
		groups = []RobotsRuleGroup{{UserAgent: "*"}}
	}
	for i, g := range groups {
		if i > 0 {
			body.WriteByte('\n')
		}
		ua := g.UserAgent
		if strings.TrimSpace(ua) == "" {
			ua = "*"
		}
		validUA, err := validateRobotsDirectiveValue("User-agent", ua)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(&body, "User-agent: %s\n", validUA)
		for _, a := range g.Allow {
			valid, err := validateRobotsDirectiveValue("Allow", a)
			if err != nil {
				return "", err
			}
			fmt.Fprintf(&body, "Allow: %s\n", valid)
		}
		for _, d := range g.Disallow {
			valid, err := validateRobotsDirectiveValue("Disallow", d)
			if err != nil {
				return "", err
			}
			fmt.Fprintf(&body, "Disallow: %s\n", valid)
		}
		if g.CrawlDelay > 0 {
			fmt.Fprintf(&body, "Crawl-delay: %d\n", g.CrawlDelay)
		}
	}
	if len(rb.sitemaps) > 0 {
		body.WriteByte('\n')
		for _, sm := range rb.sitemaps {
			validURL, err := validateRobotsSitemapURL(sm)
			if err != nil {
				return "", err
			}
			fmt.Fprintf(&body, "Sitemap: %s\n", validURL)
		}
	}
	return body.String(), nil
}

func validateRobotsDirectiveValue(kind, raw string) (string, error) {
	if hasControlOrIllegalUnicode(raw) {
		return "", wrapError(ErrInvalidInput, fmt.Sprintf("robots.txt %s rule must not contain control characters or CR/LF", kind), nil)
	}
	if strings.Contains(raw, "#") {
		return "", wrapError(ErrInvalidInput, fmt.Sprintf("robots.txt %s rule must not contain '#' comment characters", kind), nil)
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", wrapError(ErrInvalidInput, fmt.Sprintf("robots.txt %s rule must not be empty", kind), nil)
	}
	return trimmed, nil
}

func validateRobotsSitemapURL(raw string) (string, error) {
	if hasControlOrIllegalUnicode(raw) {
		return "", wrapError(ErrInvalidInput, "robots.txt sitemap_url must not contain control characters or CR/LF", nil)
	}
	if strings.ContainsAny(raw, `#\`) {
		return "", wrapError(ErrInvalidInput, "robots.txt sitemap_url must not contain '#' or backslashes", nil)
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", wrapError(ErrInvalidInput, "robots.txt sitemap_url must not be empty", nil)
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return "", wrapError(ErrInvalidInput, "robots.txt sitemap_url must be a valid absolute URL", err)
	}
	scheme := strings.ToLower(parsed.Scheme)
	if (scheme != "http" && scheme != "https") || parsed.Hostname() == "" {
		return "", wrapError(ErrInvalidInput, "robots.txt sitemap_url must use http or https with a valid host", nil)
	}
	if parsed.User != nil {
		return "", wrapError(ErrInvalidInput, "robots.txt sitemap_url must not contain userinfo credentials", nil)
	}
	if parsed.Fragment != "" || strings.Contains(trimmed, "#") {
		return "", wrapError(ErrInvalidInput, "robots.txt sitemap_url must not contain fragments", nil)
	}
	normQuery, err := normalizeRawQuery(parsed.RawQuery)
	if err != nil {
		return "", wrapError(ErrInvalidInput, "robots.txt sitemap_url has "+err.Error(), nil)
	}
	parsed.RawQuery = normQuery
	return parsed.String(), nil
}

// TryRobotsTxtResponse strictly validates all rules and optional sitemapURL, returning a robots.txt response.
func TryRobotsTxtResponse(allow, disallow []string, sitemapURL string, maxAgeSecs uint64) (*web.Response, error) {
	rb := NewRobots().Group("*", allow, disallow)
	if sitemapURL != "" {
		rb.Sitemap(sitemapURL)
	}
	body, err := rb.Build()
	if err != nil {
		return nil, err
	}
	return web.Text(body).
		WithStatus(http.StatusOK).
		WithHeader("Content-Type", "text/plain; charset=utf-8").
		WithHeader("Cache-Control", formatPublicCacheControl(maxAgeSecs)).
		WithHeader("X-Content-Type-Options", "nosniff"), nil
}

// RobotsTxtResponse is an infallible convenience wrapper for static robots.txt rules (max-age=3600).
// Any malformed rule or invalid sitemapURL is silently omitted instead of producing corrupted directives.
func RobotsTxtResponse(allow, disallow []string, sitemapURL string) *web.Response {
	var body strings.Builder
	body.WriteString("User-agent: *\n")
	for _, r := range allow {
		if valid, err := validateRobotsDirectiveValue("Allow", r); err == nil {
			fmt.Fprintf(&body, "Allow: %s\n", valid)
		}
	}
	for _, r := range disallow {
		if valid, err := validateRobotsDirectiveValue("Disallow", r); err == nil {
			fmt.Fprintf(&body, "Disallow: %s\n", valid)
		}
	}
	if strings.TrimSpace(sitemapURL) != "" {
		if validURL, err := validateRobotsSitemapURL(sitemapURL); err == nil {
			fmt.Fprintf(&body, "\nSitemap: %s\n", validURL)
		}
	}
	return web.Text(body.String()).
		WithStatus(http.StatusOK).
		WithHeader("Content-Type", "text/plain; charset=utf-8").
		WithHeader("Cache-Control", "public, max-age=3600").
		WithHeader("X-Content-Type-Options", "nosniff")
}
