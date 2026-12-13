package sitemaps_test

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/cache"
	"go.laravel.com/config"
	"go.laravel.com/crypt"
	"go.laravel.com/routing"
	"go.laravel.com/web"

	"github.com/kitze/laravel-go-sitemaps"
)

func newTestApp(t testing.TB, envVars map[string]string, opts laravel.Options) *laravel.App {
	t.Helper()
	vars := map[string]string{
		"APP_ENV":              "testing",
		"APP_DEBUG":            "true",
		"APP_KEY":              crypt.GenerateKey(crypt.AES256CBC),
		"APP_URL":              "https://acme.test",
		"CACHE_STORE":          "memory",
		"SESSION_DRIVER":       "memory",
		"QUEUE_CONNECTION":     "sync",
		"OTEL_SDK_DISABLED":    "true",
		"BROADCAST_CONNECTION": "discard",
		"FEATURE_STORE":        "memory",
		"MAIL_MAILER":          "log",
	}
	for k, v := range envVars {
		vars[k] = v
	}
	env := config.NewEnv(vars)
	opts.Env = env
	opts.Config = config.FromEnv(env)
	app, err := laravel.New(opts)
	if err != nil {
		t.Fatalf("laravel.New: %v", err)
	}
	t.Cleanup(func() { _ = app.Close() })
	return app
}

func TestXMLBuilderEscapingValidationAndByteBudget(t *testing.T) {
	t.Parallel()

	// Strict XML 1.0 escaping + control/noncharacter stripping.
	escaped := sitemaps.EscapeXML("A & B <tag> \"q\" 'a'\x00\x0b\uFFFE\n\t")
	if escaped != "A &amp; B &lt;tag&gt; &quot;q&quot; &apos;a&apos;\n\t" {
		t.Fatalf("unexpected EscapeXML: %q", escaped)
	}

	// W3C Datetime validation & normalization.
	if got, err := sitemaps.ValidateLastmod("2026-02-28t12:34:56.123z"); err != nil || got != "2026-02-28T12:34:56.123Z" {
		t.Fatalf("ValidateLastmod got (%q, %v)", got, err)
	}
	if _, err := sitemaps.ValidateLastmod("2025-02-29"); !errors.Is(err, sitemaps.ErrInvalidLastmod) {
		t.Fatalf("expected leap year rejection, got %v", err)
	}
	if _, err := sitemaps.ValidateLastmod("0000-01-01"); !errors.Is(err, sitemaps.ErrInvalidLastmod) {
		t.Fatalf("expected year 0000 rejection, got %v", err)
	}

	// Builder origin pinning, image host allowlist, and XML output.
	b, err := sitemaps.NewBuilder("https://acme.test")
	if err != nil {
		t.Fatalf("NewBuilder: %v", err)
	}
	b.AllowImageHost("cdn.acme.test")
	if err := b.Add(sitemaps.SitemapURL{
		Loc:        "/posts/go-xml?a=1&b=2",
		Lastmod:    "2026-12-05",
		ChangeFreq: sitemaps.ChangeFreqDaily,
		Priority:   sitemaps.PriorityPtr(0.85),
		Images: []sitemaps.SitemapImage{
			{Loc: "https://cdn.acme.test/hero.png", Title: "Hero <1> & Co"},
		},
	}); err != nil {
		t.Fatalf("Add valid entry: %v", err)
	}

	// Cross-origin URL, protocol-relative, fragment, and scheme injection must fail.
	for _, bad := range []string{
		"https://evil.test/p",
		"//evil.test/p",
		"/page#frag",
		"javascript:alert(1)",
		"https://user:pass@acme.test/p",
		`/bad\path`,
	} {
		if err := b.Add(sitemaps.SitemapURL{Loc: bad}); !errors.Is(err, sitemaps.ErrInvalidURL) {
			t.Errorf("Add(%q) = %v, want ErrInvalidURL", bad, err)
		}
	}

	// Unlisted image host rejected.
	if err := b.Add(sitemaps.SitemapURL{
		Loc:    "/ok",
		Images: []sitemaps.SitemapImage{{Loc: "https://unlisted.example/img.png"}},
	}); !errors.Is(err, sitemaps.ErrInvalidURL) {
		t.Fatalf("unlisted image host err=%v, want ErrInvalidURL", err)
	}

	xmlStr, err := b.Build()
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if !strings.Contains(xmlStr, `xmlns:image="http://www.google.com/schemas/sitemap-image/1.1"`) ||
		!strings.Contains(xmlStr, `<loc>https://acme.test/posts/go-xml?a=1&amp;b=2</loc>`) ||
		!strings.Contains(xmlStr, `<lastmod>2026-12-05</lastmod>`) ||
		!strings.Contains(xmlStr, `<changefreq>daily</changefreq>`) ||
		!strings.Contains(xmlStr, `<priority>0.85</priority>`) ||
		!strings.Contains(xmlStr, `<image:title>Hero &lt;1&gt; &amp; Co</image:title>`) {
		t.Fatalf("unexpected sitemap XML:\n%s", xmlStr)
	}

	// Exact byte budget including closing tag.
	if _, err := b.BuildWithMaxBytes(len(xmlStr)); err != nil {
		t.Fatalf("exact budget should succeed: %v", err)
	}
	if _, err := b.BuildWithMaxBytes(len(xmlStr) - 1); !errors.Is(err, sitemaps.ErrDocumentTooLarge) {
		t.Fatalf("budget-1 err=%v, want ErrDocumentTooLarge", err)
	}

	// Sitemap index builder & chunking.
	idx, err := sitemaps.NewIndexBuilder("https://acme.test")
	if err != nil {
		t.Fatalf("NewIndexBuilder: %v", err)
	}
	if err := idx.AddSitemap("/sitemap-1.xml", "2026-12-05"); err != nil {
		t.Fatalf("AddSitemap: %v", err)
	}
	idxXML, err := idx.Build()
	if err != nil || !strings.Contains(idxXML, "<sitemapindex") || !strings.Contains(idxXML, "https://acme.test/sitemap-1.xml") {
		t.Fatalf("unexpected index XML: %v\n%s", err, idxXML)
	}

	chunks, err := sitemaps.SplitIntoChunks([]int{1, 2, 3, 4, 5}, 2)
	if err != nil || len(chunks) != 3 || len(chunks[2]) != 1 {
		t.Fatalf("SplitIntoChunks got %v err=%v", chunks, err)
	}
	if _, err := sitemaps.SplitIntoChunks([]int{1}, 0); !errors.Is(err, sitemaps.ErrInvalidInput) {
		t.Fatalf("chunkSize=0 err=%v, want ErrInvalidInput", err)
	}
}

func TestRFC9110ETagAndRobotsValidation(t *testing.T) {
	t.Parallel()

	if !sitemaps.ETagHeadersMatch([]string{`"a,b", "c,d"`}, `"c,d"`) {
		t.Fatal("quoted comma ETag match failed")
	}
	if sitemaps.ETagHeadersMatch([]string{`"a,b"`}, `"a"`) {
		t.Fatal("partial quoted comma match must fail")
	}
	if !sitemaps.ETagHeadersMatch([]string{`W/"abc"`}, `"abc"`) {
		t.Fatal("weak ETag comparison should match")
	}
	if sitemaps.ETagHeadersMatch([]string{`w/"abc"`}, `"abc"`) {
		t.Fatal("lowercase w/ must fail per RFC 9110")
	}
	if !sitemaps.ETagHeadersMatch([]string{`*`}, `"abc"`) {
		t.Fatal("sole wildcard * should match")
	}
	if sitemaps.ETagHeadersMatch([]string{`"x", *`}, `"abc"`) {
		t.Fatal("mixed wildcard must not match")
	}

	// robots.txt rejects CRLF / '#' injection.
	if _, err := sitemaps.TryRobotsTxtResponse([]string{"/\nDisallow: /admin"}, nil, "", 3600); !errors.Is(err, sitemaps.ErrInvalidInput) {
		t.Fatalf("expected CRLF rejection, got %v", err)
	}
	if _, err := sitemaps.TryRobotsTxtResponse([]string{"/ok #comment"}, nil, "", 3600); !errors.Is(err, sitemaps.ErrInvalidInput) {
		t.Fatalf("expected # rejection, got %v", err)
	}
	if _, err := sitemaps.TryRobotsTxtResponse([]string{"/"}, nil, "javascript:alert(1)", 3600); !errors.Is(err, sitemaps.ErrInvalidInput) {
		t.Fatalf("expected invalid sitemap URL rejection, got %v", err)
	}
}

func TestIndexNowSubmissionAndConstantTimeKeyRoute(t *testing.T) {
	t.Parallel()

	var receivedBatches atomic.Int32
	var fail429 atomic.Bool

	indexNowServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fail429.Load() {
			w.Header().Set("Retry-After", "45")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		var payload struct {
			Host        string   `json:"host"`
			Key         string   `json:"key"`
			KeyLocation string   `json:"keyLocation"`
			URLList     []string `json:"urlList"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		if payload.Host != "acme.test" || payload.Key != "indexnow-key-1234" || payload.KeyLocation != "https://acme.test/indexnow-key-1234.txt" {
			http.Error(w, "bad payload", http.StatusUnprocessableEntity)
			return
		}
		receivedBatches.Add(1)
		w.WriteHeader(http.StatusAccepted)
	}))
	defer indexNowServer.Close()

	cfg := sitemaps.DefaultConfig()
	cfg.BaseURL = "https://acme.test"
	cfg.IndexNowKey = "indexnow-key-1234"
	cfg.IndexNowEndpoint = indexNowServer.URL
	cfg.AllowInsecureEndpoint = true
	cfg.HTTPClient = indexNowServer.Client()

	client := sitemaps.NewIndexNowClient(cfg)
	if strings.Contains(client.String(), "indexnow-key-1234") {
		t.Fatal("IndexNowClient.String must redact IndexNowKey")
	}

	// Origin mismatch rejected upfront BEFORE hitting network.
	_, err := client.SubmitURLs(context.Background(), []string{"https://acme.test/a", "https://evil.test/b"})
	if !errors.Is(err, sitemaps.ErrHostMismatch) || receivedBatches.Load() != 0 {
		t.Fatalf("expected upfront ErrHostMismatch with 0 calls: err=%v calls=%d", err, receivedBatches.Load())
	}

	res, err := client.SubmitURLs(context.Background(), []string{"https://acme.test/a", "https://acme.test/b"})
	if err != nil || res.SubmittedURLs != 2 || res.Batches != 1 || res.Statuses[0] != http.StatusAccepted {
		t.Fatalf("SubmitURLs failed: res=%+v err=%v", res, err)
	}

	// 429 rate-limit parses Retry-After.
	fail429.Store(true)
	_, err = client.SubmitURLs(context.Background(), []string{"https://acme.test/c"})
	var smErr *sitemaps.Error
	if !errors.As(err, &smErr) || !errors.Is(err, sitemaps.ErrIndexNowRateLimited) || smErr.RetryAfterSecs == nil || *smErr.RetryAfterSecs != 45 {
		t.Fatalf("expected rate limit with Retry-After=45, got %v", err)
	}

	// KeyFileResponse constant-time match / mismatch.
	okRes, err := client.KeyFileResponse("indexnow-key-1234")
	if err != nil || okRes.Status != http.StatusOK || string(okRes.Body) != "indexnow-key-1234" {
		t.Fatalf("KeyFileResponse match failed: res=%+v err=%v", okRes, err)
	}
	missRes, err := client.KeyFileResponse("wrong-key-value")
	if err != nil || missRes.Status != http.StatusNotFound || missRes.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("KeyFileResponse mismatch failed: res=%+v err=%v", missRes, err)
	}
}

func TestLaravelMountedSitemapRobotsAndETagCaching(t *testing.T) {
	t.Parallel()

	var buildCalls atomic.Int32
	pkg := sitemaps.New(func(cfg *sitemaps.Config) {
		cfg.IndexNowKey = "verify-key-9999"
		cfg.RobotsAllow = []string{"/"}
		cfg.RobotsDisallow = []string{"/admin"}
		cfg.URLProvider = func(context.Context) ([]sitemaps.SitemapURL, error) {
			buildCalls.Add(1)
			return []sitemaps.SitemapURL{
				{Loc: "/", ChangeFreq: sitemaps.ChangeFreqDaily, Priority: sitemaps.PriorityPtr(1.0)},
				{Loc: "/pricing", Lastmod: "2026-12-05"},
			}, nil
		}
	})

	app := newTestApp(t, nil, laravel.Options{
		Packages: []laravel.Package{pkg},
	})

	// 1. First GET /sitemap.xml builds & caches XML with strong ETag and no Set-Cookie.
	req1 := httptest.NewRequest(http.MethodGet, "/sitemap.xml", nil)
	rec1 := httptest.NewRecorder()
	app.ServeHTTP(rec1, req1)

	if rec1.Code != http.StatusOK {
		t.Fatalf("GET /sitemap.xml status=%d body=%s", rec1.Code, rec1.Body.String())
	}
	etag := rec1.Header().Get("ETag")
	if etag == "" || !strings.HasPrefix(rec1.Header().Get("Content-Type"), "application/xml") {
		t.Fatalf("missing ETag or XML content-type: %v", rec1.Header())
	}
	if len(rec1.Result().Cookies()) != 0 {
		t.Fatalf("bare /sitemap.xml should not emit session cookies: %v", rec1.Result().Cookies())
	}
	if buildCalls.Load() != 1 {
		t.Fatalf("expected 1 build call, got %d", buildCalls.Load())
	}

	// 2. Second GET /sitemap.xml hits cache (still 1 build call).
	req2 := httptest.NewRequest(http.MethodGet, "/sitemap.xml", nil)
	rec2 := httptest.NewRecorder()
	app.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK || rec2.Header().Get("ETag") != etag || buildCalls.Load() != 1 {
		t.Fatalf("expected cached hit: code=%d etag=%q calls=%d", rec2.Code, rec2.Header().Get("ETag"), buildCalls.Load())
	}

	// 3. Conditional GET with matching If-None-Match returns 304 Not Modified without rebuilding.
	req3 := httptest.NewRequest(http.MethodGet, "/sitemap.xml", nil)
	req3.Header.Set("If-None-Match", etag)
	rec3 := httptest.NewRecorder()
	app.ServeHTTP(rec3, req3)
	if rec3.Code != http.StatusNotModified || rec3.Body.Len() != 0 || buildCalls.Load() != 1 {
		t.Fatalf("expected 304 empty body: code=%d len=%d calls=%d", rec3.Code, rec3.Body.Len(), buildCalls.Load())
	}

	// 4. GET /robots.txt serves Allow, Disallow, and Sitemap URL.
	reqR := httptest.NewRequest(http.MethodGet, "/robots.txt", nil)
	recR := httptest.NewRecorder()
	app.ServeHTTP(recR, reqR)
	if recR.Code != http.StatusOK ||
		!strings.Contains(recR.Body.String(), "Allow: /") ||
		!strings.Contains(recR.Body.String(), "Disallow: /admin") ||
		!strings.Contains(recR.Body.String(), "Sitemap: https://acme.test/sitemap.xml") {
		t.Fatalf("unexpected /robots.txt: code=%d body=\n%s", recR.Code, recR.Body.String())
	}

	// 5. GET /verify-key-9999.txt serves IndexNow ownership verification key.
	reqK := httptest.NewRequest(http.MethodGet, "/verify-key-9999.txt", nil)
	recK := httptest.NewRecorder()
	app.ServeHTTP(recK, reqK)
	if recK.Code != http.StatusOK || recK.Body.String() != "verify-key-9999" {
		t.Fatalf("unexpected key file response: code=%d body=%q", recK.Code, recK.Body.String())
	}
}

func TestSitemapBuilderRejects50MiBOverflowEarlyInAdd(t *testing.T) {
	t.Parallel()

	b, err := sitemaps.NewBuilder("https://acme.test")
	if err != nil {
		t.Fatalf("NewBuilder: %v", err)
	}
	bigPath := "/" + strings.Repeat("a", 1900)
	sharedImgs := make([]sitemaps.SitemapImage, sitemaps.MaxImagesPerURL)
	for i := range sharedImgs {
		sharedImgs[i] = sitemaps.SitemapImage{Loc: bigPath}
	}
	urls := make([]sitemaps.SitemapURL, 100)
	for i := range urls {
		urls[i] = sitemaps.SitemapURL{Loc: "/p", Images: sharedImgs}
	}

	if err := b.AddAll(urls); !errors.Is(err, sitemaps.ErrDocumentTooLarge) {
		t.Fatalf("AddAll oversized err=%v, want ErrDocumentTooLarge", err)
	}
	// ~1.95 MB per URL => should reject around 27 URLs, far below 100.
	if b.Len() >= 40 {
		t.Fatalf("expected early rejection well before 40 entries, got %d", b.Len())
	}
	// Existing accepted entries still serialize cleanly within the 50 MiB cap.
	xmlStr, err := b.Build()
	if err != nil {
		t.Fatalf("Build after early rejection failed: %v", err)
	}
	if len(xmlStr) > sitemaps.MaxSitemapBytes {
		t.Fatalf("serialized size %d exceeds MaxSitemapBytes", len(xmlStr))
	}
}

func TestSitemapsConfigDeepCopyPreventsRace(t *testing.T) {
	t.Parallel()

	prio := float32(0.8)
	cfg := sitemaps.DefaultConfig()
	cfg.BaseURL = "https://acme.test"
	cfg.URLs = []sitemaps.SitemapURL{{
		Loc:      "/original",
		Priority: &prio,
		Images:   []sitemaps.SitemapImage{{Loc: "/img.png", Title: "Orig"}},
	}}
	cfg.RobotsAllow = []string{"/"}
	cfg.RobotsDisallow = []string{"/admin"}

	svc, err := sitemaps.NewService(cfg)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	// Mutate caller's original Config after NewService.
	cfg.URLs[0].Loc = "/mutated-input"
	cfg.URLs[0].Images[0].Loc = "/mutated.png"
	*cfg.URLs[0].Priority = 0.1
	cfg.RobotsDisallow[0] = "/mutated"

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for range 50 {
			snap := svc.Config()
			snap.URLs[0].Loc = "/mutated-snap"
			snap.URLs[0].Images[0].Loc = "/mutated-snap.png"
			*snap.URLs[0].Priority = 0.2
			snap.RobotsAllow[0] = "/bad"
		}
	}()
	go func() {
		defer wg.Done()
		for range 50 {
			xmlStr, err := svc.BuildXML(context.Background())
			if err != nil {
				t.Errorf("BuildXML failed: %v", err)
				return
			}
			if !strings.Contains(xmlStr, "https://acme.test/original") ||
				!strings.Contains(xmlStr, "https://acme.test/img.png") ||
				!strings.Contains(xmlStr, "<priority>0.8</priority>") {
				t.Errorf("service state mutated unexpectedly:\n%s", xmlStr)
				return
			}
		}
	}()
	wg.Wait()
}

func TestMultiInstanceSitemapsIsolatedCacheKeys(t *testing.T) {
	t.Parallel()

	cfgA := sitemaps.DefaultConfig()
	cfgA.BaseURL = "https://a.test"
	cfgA.SitemapPath = "/sitemap-a.xml"
	cfgA.URLs = []sitemaps.SitemapURL{{Loc: "/only-a"}}
	svcA, err := sitemaps.NewService(cfgA)
	if err != nil {
		t.Fatalf("NewService A: %v", err)
	}

	cfgB := sitemaps.DefaultConfig()
	cfgB.BaseURL = "https://b.test"
	cfgB.SitemapPath = "/sitemap-b.xml"
	cfgB.URLs = []sitemaps.SitemapURL{{Loc: "/only-b"}}
	svcB, err := sitemaps.NewService(cfgB)
	if err != nil {
		t.Fatalf("NewService B: %v", err)
	}

	app := newTestApp(t, nil, laravel.Options{
		Routes: laravel.Routes{
			Bare: func(r *routing.Router, _ *config.Config) {
				r.Get("/sitemap-a.xml", svcA.SitemapHandler)
				r.Get("/sitemap-b.xml", svcB.SitemapHandler)
			},
		},
	})

	recA := httptest.NewRecorder()
	app.ServeHTTP(recA, httptest.NewRequest(http.MethodGet, "/sitemap-a.xml", nil))
	if recA.Code != http.StatusOK || !strings.Contains(recA.Body.String(), "https://a.test/only-a") {
		t.Fatalf("sitemap A unexpected: code=%d body=%s", recA.Code, recA.Body.String())
	}

	recB := httptest.NewRecorder()
	app.ServeHTTP(recB, httptest.NewRequest(http.MethodGet, "/sitemap-b.xml", nil))
	if recB.Code != http.StatusOK || !strings.Contains(recB.Body.String(), "https://b.test/only-b") || strings.Contains(recB.Body.String(), "a.test") {
		t.Fatalf("sitemap B contaminated by A: code=%d body=%s", recB.Code, recB.Body.String())
	}
}

func TestSitemapAndRobotsGenerationFailuresReturn500Fault(t *testing.T) {
	t.Parallel()

	pkg := sitemaps.New(func(cfg *sitemaps.Config) {
		cfg.CacheTTLSecs = 0
		cfg.URLProvider = func(context.Context) ([]sitemaps.SitemapURL, error) {
			return []sitemaps.SitemapURL{{Loc: "https://evil.other/bad"}}, nil
		}
		cfg.RobotsDisallow = []string{"/bad\nInjected: yes"}
	})

	app := newTestApp(t, map[string]string{"APP_DEBUG": "false"}, laravel.Options{
		Packages: []laravel.Package{pkg},
	})

	recS := httptest.NewRecorder()
	app.ServeHTTP(recS, httptest.NewRequest(http.MethodGet, "/sitemap.xml", nil))
	if recS.Code != http.StatusInternalServerError {
		t.Fatalf("GET /sitemap.xml generation error status = %d, want 500 (body=%s)", recS.Code, recS.Body.String())
	}

	recR := httptest.NewRecorder()
	app.ServeHTTP(recR, httptest.NewRequest(http.MethodGet, "/robots.txt", nil))
	if recR.Code != http.StatusInternalServerError {
		t.Fatalf("GET /robots.txt generation error status = %d, want 500 (body=%s)", recR.Code, recR.Body.String())
	}
}

func TestRobotsDefaultAndSiteWideDisallow(t *testing.T) {
	t.Parallel()

	t.Run("unrestricted default emits Allow slash", func(t *testing.T) {
		t.Parallel()
		pkg := sitemaps.New()
		app := newTestApp(t, nil, laravel.Options{
			Packages: []laravel.Package{pkg},
		})
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/robots.txt", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		body := rec.Body.String()
		if !strings.Contains(body, "Allow: /\n") || strings.Contains(body, "Disallow:") || !strings.Contains(body, "Sitemap: https://acme.test/sitemap.xml\n") {
			t.Fatalf("unexpected default robots.txt:\n%s", body)
		}
	})

	t.Run("site-wide Disallow slash does not emit conflicting Allow slash", func(t *testing.T) {
		t.Parallel()
		pkg := sitemaps.New(func(cfg *sitemaps.Config) {
			cfg.RobotsDisallow = []string{"/"}
		})
		app := newTestApp(t, nil, laravel.Options{
			Packages: []laravel.Package{pkg},
		})
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/robots.txt", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		body := rec.Body.String()
		if !strings.Contains(body, "Disallow: /\n") {
			t.Fatalf("expected Disallow: / in robots.txt:\n%s", body)
		}
		if strings.Contains(body, "Allow:") {
			t.Fatalf("unexpected conflicting Allow rule in robots.txt:\n%s", body)
		}
	})
}

func TestConcurrentCacheMissesCoalesceSingleBuild(t *testing.T) {
	t.Parallel()

	// Precompute expected XML and ETag so conditional requests can test 304 independently.
	expectedBuilder, err := sitemaps.NewBuilder("https://acme.test")
	if err != nil {
		t.Fatalf("NewBuilder: %v", err)
	}
	if err := expectedBuilder.Add(sitemaps.SitemapURL{Loc: "/shared"}); err != nil {
		t.Fatalf("Add: %v", err)
	}
	expectedXML, err := expectedBuilder.Build()
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	expectedETag := sitemaps.ComputeETag([]byte(expectedXML))

	var buildCalls atomic.Int32
	entered := make(chan struct{})
	release := make(chan struct{})

	pkg := sitemaps.New(func(cfg *sitemaps.Config) {
		cfg.URLProvider = func(context.Context) ([]sitemaps.SitemapURL, error) {
			if buildCalls.Add(1) == 1 {
				close(entered)
			}
			<-release
			return []sitemaps.SitemapURL{{Loc: "/shared"}}, nil
		}
	})
	app := newTestApp(t, nil, laravel.Options{
		Packages: []laravel.Package{pkg},
	})

	const workers = 32
	var started sync.WaitGroup
	var done sync.WaitGroup
	started.Add(workers)
	done.Add(workers)

	results := make([]*httptest.ResponseRecorder, workers)
	for i := range workers {
		go func(idx int) {
			defer done.Done()
			req := httptest.NewRequest(http.MethodGet, "/sitemap.xml", nil)
			if idx%4 == 0 {
				req.Header.Set("If-None-Match", expectedETag)
			} else if idx%4 == 1 {
				req.Header.Set("If-None-Match", `"stale-etag"`)
			}
			rec := httptest.NewRecorder()
			started.Done()
			app.ServeHTTP(rec, req)
			results[idx] = rec
		}(i)
	}

	started.Wait()
	<-entered
	// Give remaining goroutines time to enter the singleflight wait before releasing.
	time.Sleep(30 * time.Millisecond)
	close(release)
	done.Wait()

	if got := buildCalls.Load(); got != 1 {
		t.Fatalf("expected 1 coalesced provider execution across %d concurrent requests, got %d", workers, got)
	}

	for i, rec := range results {
		if i%4 == 0 {
			if rec.Code != http.StatusNotModified || rec.Body.Len() != 0 || rec.Header().Get("ETag") != expectedETag {
				t.Fatalf("worker %d expected 304 with ETag %s, got code=%d len=%d etag=%q", i, expectedETag, rec.Code, rec.Body.Len(), rec.Header().Get("ETag"))
			}
		} else {
			if rec.Code != http.StatusOK || rec.Body.String() != expectedXML || rec.Header().Get("ETag") != expectedETag {
				t.Fatalf("worker %d expected 200 with expected XML, got code=%d etag=%q", i, rec.Code, rec.Header().Get("ETag"))
			}
		}
	}
}

func TestInvalidateCacheNotUndoneByInFlightBuild(t *testing.T) {
	t.Parallel()

	var version atomic.Int32
	version.Store(1)

	enteredV1 := make(chan struct{})
	releaseV1 := make(chan struct{})
	var buildCalls atomic.Int32

	pkg := sitemaps.New(func(cfg *sitemaps.Config) {
		cfg.URLProvider = func(context.Context) ([]sitemaps.SitemapURL, error) {
			buildCalls.Add(1)
			v := version.Load()
			if v == 1 {
				close(enteredV1)
				<-releaseV1
				return []sitemaps.SitemapURL{{Loc: "/v1"}}, nil
			}
			return []sitemaps.SitemapURL{{Loc: "/v2"}}, nil
		}
	})
	app := newTestApp(t, nil, laravel.Options{
		Packages: []laravel.Package{pkg},
	})

	req1Done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/sitemap.xml", nil))
		req1Done <- rec
	}()

	<-enteredV1

	// Update underlying data and invalidate cache while Request A is still in flight.
	version.Store(2)
	appCtx := app.Context(context.Background())
	if err := pkg.InvalidateCacheWithError(appCtx); err != nil {
		t.Fatalf("InvalidateCacheWithError: %v", err)
	}

	// Release Request A so it finishes after invalidation.
	close(releaseV1)
	rec1 := <-req1Done
	if rec1.Code != http.StatusOK || !strings.Contains(rec1.Body.String(), "https://acme.test/v1") {
		t.Fatalf("first request unexpected: code=%d body=%s", rec1.Code, rec1.Body.String())
	}

	// Next request must observe v2, not stale v1 repopulated into cache.
	rec2 := httptest.NewRecorder()
	app.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/sitemap.xml", nil))
	if rec2.Code != http.StatusOK || !strings.Contains(rec2.Body.String(), "https://acme.test/v2") {
		t.Fatalf("post-invalidation request served stale sitemap: code=%d body=%s", rec2.Code, rec2.Body.String())
	}

	// Third request hits cached v2 without rebuilding again.
	rec3 := httptest.NewRecorder()
	app.ServeHTTP(rec3, httptest.NewRequest(http.MethodGet, "/sitemap.xml", nil))
	if rec3.Code != http.StatusOK || !strings.Contains(rec3.Body.String(), "https://acme.test/v2") {
		t.Fatalf("cached v2 request unexpected: code=%d body=%s", rec3.Code, rec3.Body.String())
	}
	if buildCalls.Load() != 2 {
		t.Fatalf("expected exactly 2 builds (v1 and v2), got %d", buildCalls.Load())
	}
}

func TestEmptySitemapAndIndexRejected(t *testing.T) {
	t.Parallel()

	b, err := sitemaps.NewBuilder("https://acme.test")
	if err != nil {
		t.Fatalf("NewBuilder: %v", err)
	}
	if _, err := b.Build(); !errors.Is(err, sitemaps.ErrEmptySitemap) {
		t.Fatalf("empty SitemapBuilder.Build() = %v, want ErrEmptySitemap", err)
	}

	idx, err := sitemaps.NewIndexBuilder("https://acme.test")
	if err != nil {
		t.Fatalf("NewIndexBuilder: %v", err)
	}
	if _, err := idx.Build(); !errors.Is(err, sitemaps.ErrEmptySitemap) {
		t.Fatalf("empty SitemapIndexBuilder.Build() = %v, want ErrEmptySitemap", err)
	}

	// Mounted handler returns non-cacheable 404 when dynamic provider is empty, and serves 200 once populated.
	var populated atomic.Bool
	pkg := sitemaps.New(func(cfg *sitemaps.Config) {
		cfg.URLProvider = func(context.Context) ([]sitemaps.SitemapURL, error) {
			if !populated.Load() {
				return nil, nil
			}
			return []sitemaps.SitemapURL{{Loc: "/ready"}}, nil
		}
	})
	app := newTestApp(t, nil, laravel.Options{
		Packages: []laravel.Package{pkg},
	})

	recEmpty := httptest.NewRecorder()
	app.ServeHTTP(recEmpty, httptest.NewRequest(http.MethodGet, "/sitemap.xml", nil))
	if recEmpty.Code != http.StatusNotFound || recEmpty.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("empty sitemap response = code=%d cache-control=%q, want 404 no-store", recEmpty.Code, recEmpty.Header().Get("Cache-Control"))
	}

	populated.Store(true)
	recReady := httptest.NewRecorder()
	app.ServeHTTP(recReady, httptest.NewRequest(http.MethodGet, "/sitemap.xml", nil))
	if recReady.Code != http.StatusOK || !strings.Contains(recReady.Body.String(), "https://acme.test/ready") {
		t.Fatalf("populated sitemap response = code=%d body=%s", recReady.Code, recReady.Body.String())
	}
}

func TestValidateLastmodSchemaCompliance(t *testing.T) {
	t.Parallel()

	cases := []struct {
		input   string
		want    string
		wantErr bool
	}{
		{input: "2026-03-15", want: "2026-03-15"},
		{input: "2026-03-15T12:30Z", want: "2026-03-15T12:30:00Z"},
		{input: "2026-03-15t12:30z", want: "2026-03-15T12:30:00Z"},
		{input: "2026-03-15T12:30+05:30", want: "2026-03-15T12:30:00+05:30"},
		{input: "2026-03-15T12:30:00+14:00", want: "2026-03-15T12:30:00+14:00"},
		{input: "2026-03-15T12:30:00-14:00", want: "2026-03-15T12:30:00-14:00"},
		{input: "2026-03-15T12:30:00+14:01", wantErr: true},
		{input: "2026-03-15T12:30:00-14:01", wantErr: true},
		{input: "2026-03-15T12:30:00+23:59", wantErr: true},
	}

	for _, tc := range cases {
		got, err := sitemaps.ValidateLastmod(tc.input)
		if tc.wantErr {
			if !errors.Is(err, sitemaps.ErrInvalidLastmod) {
				t.Errorf("ValidateLastmod(%q) err=%v, want ErrInvalidLastmod", tc.input, err)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("ValidateLastmod(%q) = (%q, %v), want (%q, nil)", tc.input, got, err, tc.want)
		}
	}
}

func TestQueryStringNormalizationAndValidation(t *testing.T) {
	t.Parallel()

	base, err := sitemaps.ValidateBaseURL("https://acme.test")
	if err != nil {
		t.Fatalf("ValidateBaseURL: %v", err)
	}

	validCases := []struct {
		raw  string
		want string
	}{
		{raw: "/search?q=hello world", want: "https://acme.test/search?q=hello%20world"},
		{raw: "/search?q=hello%20world", want: "https://acme.test/search?q=hello%20world"},
		{raw: "/search?tag=go&tag=xml&q=a+b", want: "https://acme.test/search?tag=go&tag=xml&q=a+b"},
		{raw: "/search?q=café", want: "https://acme.test/search?q=caf%C3%A9"},
	}
	for _, tc := range validCases {
		got, err := sitemaps.ResolveAndValidateURL(base, tc.raw)
		if err != nil || got != tc.want {
			t.Errorf("ResolveAndValidateURL(%q) = (%q, %v), want (%q, nil)", tc.raw, got, err, tc.want)
		}
	}

	// Malformed percent-escapes must be rejected across XML, IndexNow, and robots.txt.
	for _, bad := range []string{"/search?q=%ZZ", "/search?q=100%", "/search?q=%2"} {
		if _, err := sitemaps.ResolveAndValidateURL(base, bad); !errors.Is(err, sitemaps.ErrInvalidURL) {
			t.Errorf("ResolveAndValidateURL(%q) err=%v, want ErrInvalidURL", bad, err)
		}
		if _, err := sitemaps.TryRobotsTxtResponse([]string{"/"}, nil, "https://acme.test"+bad, 3600); !errors.Is(err, sitemaps.ErrInvalidInput) {
			t.Errorf("TryRobotsTxtResponse(%q) err=%v, want ErrInvalidInput", bad, err)
		}
	}

	// URL length check must apply AFTER query percent-encoding expands bytes.
	// 24 + 700*3 = 2124 >= 2048 once spaces are encoded as %20, though raw length is 724 < 2048.
	longSpaced := "/s?q=" + strings.Repeat(" ", 700) + "x"
	if _, err := sitemaps.ResolveAndValidateURL(base, longSpaced); !errors.Is(err, sitemaps.ErrInvalidURL) {
		t.Fatalf("expected post-encoding length rejection, got %v", err)
	}

	// XML escaping is applied separately on top of URI-encoded query strings.
	b, err := sitemaps.NewBuilder("https://acme.test")
	if err != nil {
		t.Fatalf("NewBuilder: %v", err)
	}
	if err := b.Add(sitemaps.SitemapURL{Loc: "/search?q=hello world&tag=a+b&tag=café"}); err != nil {
		t.Fatalf("Add: %v", err)
	}
	xmlStr, err := b.Build()
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	wantLoc := `<loc>https://acme.test/search?q=hello%20world&amp;tag=a+b&amp;tag=caf%C3%A9</loc>`
	if !strings.Contains(xmlStr, wantLoc) {
		t.Fatalf("expected %s in XML:\n%s", wantLoc, xmlStr)
	}

	// robots.txt sitemap URL encodes spaces in query.
	robotsRes, err := sitemaps.TryRobotsTxtResponse([]string{"/"}, nil, "https://acme.test/sitemap.xml?q=hello world&x=1+2", 3600)
	if err != nil {
		t.Fatalf("TryRobotsTxtResponse: %v", err)
	}
	if !strings.Contains(string(robotsRes.Body), "Sitemap: https://acme.test/sitemap.xml?q=hello%20world&x=1+2\n") {
		t.Fatalf("unexpected robots.txt body:\n%s", string(robotsRes.Body))
	}

	// IndexNow encodes spaces and rejects malformed percent escapes in query strings.
	var submittedURLs []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var p struct {
			URLList []string `json:"urlList"`
		}
		_ = json.NewDecoder(r.Body).Decode(&p)
		submittedURLs = p.URLList
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	cfg := sitemaps.DefaultConfig()
	cfg.BaseURL = "https://acme.test"
	cfg.IndexNowKey = "indexnow-key-1234"
	cfg.IndexNowEndpoint = srv.URL
	cfg.AllowInsecureEndpoint = true
	cfg.HTTPClient = srv.Client()
	client := sitemaps.NewIndexNowClient(cfg)

	if _, err := client.SubmitURLs(context.Background(), []string{"https://acme.test/search?q=%ZZ"}); !errors.Is(err, sitemaps.ErrInvalidURL) {
		t.Fatalf("IndexNow malformed query err=%v, want ErrInvalidURL", err)
	}
	if _, err := client.SubmitURLs(context.Background(), []string{"https://acme.test/search?q=hello world&a=1+2"}); err != nil {
		t.Fatalf("IndexNow valid query failed: %v", err)
	}
	if len(submittedURLs) != 1 || submittedURLs[0] != "https://acme.test/search?q=hello%20world&a=1+2" {
		t.Fatalf("unexpected IndexNow submitted URLs: %v", submittedURLs)
	}
}

func TestSplitIntoChunksAppendDoesNotCorruptNextChunk(t *testing.T) {
	t.Parallel()

	chunks, err := sitemaps.SplitIntoChunks([]int{1, 2, 3, 4}, 2)
	if err != nil {
		t.Fatal(err)
	}
	chunks[0] = append(chunks[0], 99)
	if chunks[1][0] != 3 {
		t.Fatalf("append corrupted the next chunk: got %d, want 3", chunks[1][0])
	}
}

func TestIPv6HostFormattingInIndexNow(t *testing.T) {
	t.Parallel()

	var gotPayload struct {
		Host        string   `json:"host"`
		KeyLocation string   `json:"keyLocation"`
		URLList     []string `json:"urlList"`
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&gotPayload); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	cfg := sitemaps.DefaultConfig()
	cfg.BaseURL = "https://[2001:DB8::1]:8443"
	cfg.IndexNowKey = "indexnow-key-1234"
	cfg.IndexNowEndpoint = srv.URL
	cfg.AllowInsecureEndpoint = true
	cfg.HTTPClient = srv.Client()
	client := sitemaps.NewIndexNowClient(cfg)

	if _, err := client.SubmitURLs(context.Background(), []string{"https://[2001:db8::1]:8443/page"}); err != nil {
		t.Fatalf("SubmitURLs IPv6 failed: %v", err)
	}
	if gotPayload.Host != "[2001:db8::1]:8443" {
		t.Fatalf("payload.Host = %q, want %q", gotPayload.Host, "[2001:db8::1]:8443")
	}
	if gotPayload.KeyLocation != "https://[2001:db8::1]:8443/indexnow-key-1234.txt" {
		t.Fatalf("payload.KeyLocation = %q", gotPayload.KeyLocation)
	}

	// Mismatch diagnostic must also preserve IPv6 brackets.
	_, err := client.SubmitURLs(context.Background(), []string{"https://[2001:db8::2]:8443/page"})
	if !errors.Is(err, sitemaps.ErrHostMismatch) {
		t.Fatalf("expected ErrHostMismatch, got %v", err)
	}
	if !strings.Contains(err.Error(), "https://[2001:db8::2]:8443") || !strings.Contains(err.Error(), "[2001:db8::1]:8443") {
		t.Fatalf("diagnostic error lost IPv6 brackets: %v", err)
	}
}

func TestIndexNowRetryAfterHTTPDate(t *testing.T) {
	t.Parallel()

	futureDate := time.Now().UTC().Add(30 * time.Second).Format(http.TimeFormat)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", futureDate)
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()

	cfg := sitemaps.DefaultConfig()
	cfg.BaseURL = "https://acme.test"
	cfg.IndexNowKey = "indexnow-key-1234"
	cfg.IndexNowEndpoint = srv.URL
	cfg.AllowInsecureEndpoint = true
	cfg.HTTPClient = srv.Client()
	client := sitemaps.NewIndexNowClient(cfg)

	_, err := client.SubmitURLs(context.Background(), []string{"https://acme.test/p"})
	var smErr *sitemaps.Error
	if !errors.As(err, &smErr) || !errors.Is(err, sitemaps.ErrIndexNowRateLimited) {
		t.Fatalf("expected ErrIndexNowRateLimited, got %v", err)
	}
	if smErr.RetryAfterSecs == nil || *smErr.RetryAfterSecs == 0 || *smErr.RetryAfterSecs > 35 {
		t.Fatalf("expected RetryAfterSecs in (0, 35], got %v", smErr.RetryAfterSecs)
	}
}

func TestCacheTTLOverflowRejected(t *testing.T) {
	t.Parallel()

	const maxTTL = uint64(math.MaxInt64 / int64(time.Second))

	for _, validTTL := range []uint64{0, sitemaps.DefaultCacheTTLSecs, maxTTL} {
		cfg := sitemaps.DefaultConfig()
		cfg.BaseURL = "https://acme.test"
		cfg.CacheTTLSecs = validTTL
		if _, err := sitemaps.NewService(cfg); err != nil {
			t.Errorf("NewService(ttl=%d) failed: %v", validTTL, err)
		}
		res, err := sitemaps.CachedXMLResponse(context.Background(), "ttl-ok", web.NewRequest(httptest.NewRequest(http.MethodGet, "/sitemap.xml", nil)), validTTL, func(context.Context) (string, error) {
			return "<urlset/>", nil
		})
		if err != nil || res == nil || res.Status != http.StatusOK {
			t.Errorf("CachedXMLResponse(ttl=%d) = (%v, %v), want 200 nil", validTTL, res, err)
		}
	}

	for _, badTTL := range []uint64{maxTTL + 1, math.MaxUint64} {
		cfg := sitemaps.DefaultConfig()
		cfg.BaseURL = "https://acme.test"
		cfg.CacheTTLSecs = badTTL
		if _, err := sitemaps.NewService(cfg); !errors.Is(err, sitemaps.ErrInvalidInput) {
			t.Errorf("NewService(ttl=%d) err=%v, want ErrInvalidInput", badTTL, err)
		}

		called := false
		if _, err := sitemaps.CachedXMLResponse(context.Background(), "ttl-bad", web.NewRequest(httptest.NewRequest(http.MethodGet, "/sitemap.xml", nil)), badTTL, func(context.Context) (string, error) {
			called = true
			return "<urlset/>", nil
		}); !errors.Is(err, sitemaps.ErrInvalidInput) {
			t.Errorf("CachedXMLResponse(ttl=%d) err=%v, want ErrInvalidInput", badTTL, err)
		}
		if called {
			t.Errorf("CachedXMLResponse(ttl=%d) invoked build despite invalid TTL", badTTL)
		}
	}
}

type failingCacheStore struct {
	err error
}

func (f failingCacheStore) Get(context.Context, string) ([]byte, error) { return nil, f.err }
func (f failingCacheStore) Put(context.Context, string, []byte, time.Duration) error {
	return f.err
}
func (f failingCacheStore) CompareAndSwap(context.Context, string, []byte, []byte, time.Duration) (bool, error) {
	return false, f.err
}
func (f failingCacheStore) Increment(context.Context, string, int64) (int64, bool, error) {
	return 0, false, f.err
}
func (f failingCacheStore) Forget(context.Context, string) error { return f.err }
func (f failingCacheStore) Flush(context.Context) error          { return f.err }
func (f failingCacheStore) AcquireLock(context.Context, string, string, time.Duration) (bool, error) {
	return false, f.err
}
func (f failingCacheStore) ReleaseLock(context.Context, string, string) (bool, error) {
	return false, f.err
}
func (f failingCacheStore) LockOwner(context.Context, string) (string, error) { return "", f.err }

var _ cache.Store = failingCacheStore{}

func TestFailingCacheStoreObservableAndInvalidateReturnsError(t *testing.T) {
	t.Parallel()

	backendErr := errors.New("redis connection refused")
	var mu sync.Mutex
	var ops []string

	pkg := sitemaps.New(func(cfg *sitemaps.Config) {
		cfg.URLs = []sitemaps.SitemapURL{{Loc: "/fallback-ok"}}
		cfg.OnCacheError = func(_ context.Context, op, _ string, err error) {
			if !errors.Is(err, backendErr) {
				t.Errorf("OnCacheError op=%s got err=%v, want %v", op, err, backendErr)
			}
			mu.Lock()
			ops = append(ops, op)
			mu.Unlock()
		}
	})

	app := newTestApp(t, nil, laravel.Options{
		Packages: []laravel.Package{pkg},
		Register: func(r *laravel.Registrar) error {
			r.CacheStore("memory", failingCacheStore{err: backendErr})
			return nil
		},
	})

	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/sitemap.xml", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "https://acme.test/fallback-ok") {
		t.Fatalf("expected best-effort 200 XML despite failing cache: code=%d body=%s", rec.Code, rec.Body.String())
	}

	mu.Lock()
	recorded := append([]string(nil), ops...)
	mu.Unlock()
	if len(recorded) == 0 {
		t.Fatal("expected failing cache operations to be reported via OnCacheError")
	}

	appCtx := app.Context(context.Background())
	if err := pkg.InvalidateCacheWithError(appCtx); !errors.Is(err, backendErr) {
		t.Fatalf("InvalidateCacheWithError = %v, want %v", err, backendErr)
	}

	// Compatibility wrapper InvalidateCache also reports backend failure via OnCacheError.
	pkg.InvalidateCache(appCtx)
	mu.Lock()
	sawInvalidate := false
	for _, op := range ops {
		if op == "invalidate" {
			sawInvalidate = true
			break
		}
	}
	mu.Unlock()
	if !sawInvalidate {
		t.Fatalf("expected InvalidateCache failure to be reported via OnCacheError, ops=%v", ops)
	}
}

func makeStatic50kService(b *testing.B) (*laravel.App, string) {
	b.Helper()
	urls := make([]sitemaps.SitemapURL, sitemaps.MaxURLsPerSitemap)
	for i := range urls {
		urls[i] = sitemaps.SitemapURL{
			Loc:      "/item/" + strings.Repeat("x", 10),
			Priority: sitemaps.PriorityPtr(0.5),
			Images:   []sitemaps.SitemapImage{{Loc: "/img.png"}},
		}
	}
	pkg := sitemaps.New(func(cfg *sitemaps.Config) {
		cfg.URLs = urls
	})
	app := newTestApp(b, nil, laravel.Options{
		Packages: []laravel.Package{pkg},
	})
	// Warm the cache once.
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/sitemap.xml", nil))
	if rec.Code != http.StatusOK {
		b.Fatalf("warm GET /sitemap.xml status=%d", rec.Code)
	}
	return app, rec.Header().Get("ETag")
}

func BenchmarkSitemapCachedGET50k(b *testing.B) {
	app, _ := makeStatic50kService(b)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/sitemap.xml", nil))
		if rec.Code != http.StatusOK {
			b.Fatalf("status=%d", rec.Code)
		}
	}
}

func BenchmarkSitemapConditional304_50k(b *testing.B) {
	app, etag := makeStatic50kService(b)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		req := httptest.NewRequest(http.MethodGet, "/sitemap.xml", nil)
		req.Header.Set("If-None-Match", etag)
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotModified {
			b.Fatalf("status=%d", rec.Code)
		}
	}
}

func BenchmarkRobots50k(b *testing.B) {
	app, _ := makeStatic50kService(b)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/robots.txt", nil))
		if rec.Code != http.StatusOK {
			b.Fatalf("status=%d", rec.Code)
		}
	}
}
