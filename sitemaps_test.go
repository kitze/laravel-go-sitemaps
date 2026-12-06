package sitemaps_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/crypt"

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
