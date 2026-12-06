// Package sitemaps provides cached XML sitemap & sitemap-index builders (with Google Image
// Sitemap support and strict XML 1.0 escaping), validated robots.txt handlers, and an IndexNow
// submission client as a reusable Laravel for Go package.
package sitemaps

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"sync"

	laravel "go.laravel.com"
	"go.laravel.com/cache"
	"go.laravel.com/config"
	"go.laravel.com/routing"
	"go.laravel.com/web"
)

const defaultSitemapCacheKey = "default"

// Sitemaps is the Laravel package & service managing sitemap.xml, robots.txt, and IndexNow.
type Sitemaps struct {
	configure []func(*Config)

	mu       sync.RWMutex
	cfg      Config
	indexNow *IndexNowClient
}

// New creates a new sitemaps Laravel package.
func New(configure ...func(*Config)) *Sitemaps {
	return &Sitemaps{configure: configure}
}

// NewService constructs a standalone Sitemaps service without booting a Laravel application.
func NewService(cfg Config) (*Sitemaps, error) {
	s := &Sitemaps{}
	if err := s.init(cfg); err != nil {
		return nil, err
	}
	return s, nil
}

// Register installs Sitemaps into a Laravel application, mounting GET /sitemap.xml and
// GET /robots.txt (and optionally GET /{key}.txt for IndexNow) on bare routes so crawlers
// never receive session or CSRF cookies.
func (s *Sitemaps) Register(app *laravel.Registrar) error {
	env := app.Env()
	appCfg := app.Config()

	cfg := DefaultConfig()
	cfg.BaseURL = env.String("SITEMAPS_BASE_URL", "")
	if strings.TrimSpace(cfg.BaseURL) == "" && !hasControlOrIllegalUnicode(cfg.BaseURL) {
		cfg.BaseURL = appCfg.App.URL
	}
	if ttl := env.Int("SITEMAPS_CACHE_TTL_SECS", int(DefaultCacheTTLSecs)); ttl >= 0 {
		cfg.CacheTTLSecs = uint64(ttl)
	}
	cfg.IndexNowKey = env.String("SITEMAPS_INDEXNOW_KEY", "")
	cfg.IndexNowEndpoint = env.String("SITEMAPS_INDEXNOW_ENDPOINT", DefaultIndexNowEndpoint)
	cfg.AllowInsecureEndpoint = env.Bool("SITEMAPS_ALLOW_INSECURE_ENDPOINT", false)
	cfg.AllowedImageHosts = env.String("SITEMAPS_ALLOWED_IMAGE_HOSTS", "")
	cfg.SitemapPath = env.String("SITEMAPS_PATH", DefaultSitemapPath)
	cfg.RobotsPath = env.String("SITEMAPS_ROBOTS_PATH", DefaultRobotsPath)
	cfg.MountRoutes = env.Bool("SITEMAPS_MOUNT_ROUTES", true)

	for _, fn := range s.configure {
		if fn != nil {
			fn(&cfg)
		}
	}

	if err := s.init(cfg); err != nil {
		return err
	}

	app.Services(s)

	if cfg.MountRoutes {
		sitemapPath := normalizeRoutePath(cfg.SitemapPath, DefaultSitemapPath)
		robotsPath := normalizeRoutePath(cfg.RobotsPath, DefaultRobotsPath)
		var indexNowKey string
		if cfg.MountIndexNowKeyRoute {
			if k, err := cfg.ValidatedIndexNowKey(); err == nil {
				indexNowKey = k
			}
		}

		app.Bare(func(route *routing.Router, _ *config.Config) {
			route.Get(sitemapPath, s.SitemapHandler).Name("sitemaps.xml")
			route.Get(robotsPath, s.RobotsHandler).Name("sitemaps.robots")
			if indexNowKey != "" {
				route.Get("/"+indexNowKey+".txt", func(r *web.Request) *web.Response {
					res, err := s.IndexNow().KeyFileResponse(indexNowKey)
					if err != nil {
						return web.Fail(err)
					}
					return res
				}).Name("sitemaps.indexnow_key")
			}
		})
	}

	return nil
}

// From returns the Sitemaps service installed in ctx's Laravel application.
func From(ctx context.Context) *Sitemaps {
	return laravel.ServicesOf[*Sitemaps](ctx)
}

func (s *Sitemaps) init(cfg Config) error {
	if _, err := cfg.ResolvedBaseURL(); err != nil {
		return err
	}
	if strings.TrimSpace(cfg.IndexNowKey) != "" {
		if _, err := cfg.ValidatedIndexNowKey(); err != nil {
			return err
		}
	}
	if _, err := cfg.ValidatedIndexNowEndpoint(); err != nil {
		return err
	}

	cloned := cloneConfig(cfg)
	s.mu.Lock()
	s.cfg = cloned
	s.indexNow = NewIndexNowClient(cloned)
	s.mu.Unlock()
	return nil
}

func cloneConfig(cfg Config) Config {
	out := cfg
	if cfg.URLs != nil {
		out.URLs = make([]SitemapURL, len(cfg.URLs))
		for i, u := range cfg.URLs {
			copied := u
			if u.Priority != nil {
				p := *u.Priority
				copied.Priority = &p
			}
			copied.Images = slices.Clone(u.Images)
			out.URLs[i] = copied
		}
	}
	out.RobotsAllow = slices.Clone(cfg.RobotsAllow)
	out.RobotsDisallow = slices.Clone(cfg.RobotsDisallow)
	return out
}

func (s *Sitemaps) cacheKey(cfg Config) string {
	base, err := cfg.ResolvedBaseURL()
	if err != nil {
		return defaultSitemapCacheKey
	}
	sitemapPath := normalizeRoutePath(cfg.SitemapPath, DefaultSitemapPath)
	return strings.TrimRight(base.String(), "/") + sitemapPath
}

// Config returns a deep copy of the active Sitemaps configuration slices and pointers.
func (s *Sitemaps) Config() Config {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return cloneConfig(s.cfg)
}

// IndexNow returns the configured IndexNow submission client.
func (s *Sitemaps) IndexNow() *IndexNowClient {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.indexNow
}

// Builder constructs a fresh SitemapBuilder preconfigured with BaseURL and AllowedImageHosts.
func (s *Sitemaps) Builder() (*SitemapBuilder, error) {
	cfg := s.Config()
	return BuilderFromConfig(&cfg)
}

// IndexBuilder constructs a fresh SitemapIndexBuilder preconfigured with BaseURL.
func (s *Sitemaps) IndexBuilder() (*SitemapIndexBuilder, error) {
	cfg := s.Config()
	return IndexBuilderFromConfig(&cfg)
}

// BuildXML generates the XML sitemap document from URLProvider (if set) or static URLs.
func (s *Sitemaps) BuildXML(ctx context.Context) (string, error) {
	cfg := s.Config()
	b, err := BuilderFromConfig(&cfg)
	if err != nil {
		return "", err
	}
	var urls []SitemapURL
	if cfg.URLProvider != nil {
		urls, err = cfg.URLProvider(ctx)
		if err != nil {
			return "", err
		}
	} else {
		urls = cfg.URLs
	}
	if err := b.AddAll(urls); err != nil {
		return "", err
	}
	return b.Build()
}

// InvalidateCache removes the cached sitemap XML from Laravel's cache store.
func (s *Sitemaps) InvalidateCache(ctx context.Context) {
	if !hasLaravelCache(ctx) {
		return
	}
	key := s.cacheKey(s.Config())
	_ = cache.Forget(ctx, "sitemaps:xml:"+key)
	_ = cache.Forget(ctx, "sitemaps:etag:"+key)
}

func failGeneration(err error) *web.Response {
	if web.StatusOf(err) < http.StatusInternalServerError {
		return web.Fail(&web.Error{Status: http.StatusInternalServerError, Err: err})
	}
	return web.Fail(err)
}

// SitemapHandler handles GET /sitemap.xml with caching, strong ETag, and 304 Not Modified.
func (s *Sitemaps) SitemapHandler(r *web.Request) *web.Response {
	cfg := s.Config()
	res, err := CachedXMLResponse(r, s.cacheKey(cfg), r, cfg.CacheTTLSecs, s.BuildXML)
	if err != nil {
		return failGeneration(err)
	}
	return res
}

// RobotsHandler handles GET /robots.txt.
func (s *Sitemaps) RobotsHandler(r *web.Request) *web.Response {
	cfg := s.Config()
	if cfg.RobotsBuilder != nil {
		body, err := cfg.RobotsBuilder(r)
		if err != nil {
			return failGeneration(err)
		}
		return web.Text(body).
			WithStatus(http.StatusOK).
			WithHeader("Content-Type", "text/plain; charset=utf-8").
			WithHeader("Cache-Control", formatPublicCacheControl(cfg.CacheTTLSecs)).
			WithHeader("X-Content-Type-Options", "nosniff")
	}

	sitemapURL := strings.TrimSpace(cfg.RobotsSitemapURL)
	if sitemapURL == "" {
		if base, err := cfg.ResolvedBaseURL(); err == nil {
			sitemapPath := normalizeRoutePath(cfg.SitemapPath, DefaultSitemapPath)
			sitemapURL = strings.TrimRight(base.String(), "/") + sitemapPath
		}
	}
	res, err := TryRobotsTxtResponse(cfg.RobotsAllow, cfg.RobotsDisallow, sitemapURL, cfg.CacheTTLSecs)
	if err != nil {
		return failGeneration(err)
	}
	return res
}
