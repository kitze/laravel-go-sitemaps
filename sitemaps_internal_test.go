package sitemaps

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"
)

func TestParseRetryAfterDeterministic(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 13, 10, 0, 0, 200_000_000, time.UTC) // .200s

	cases := []struct {
		name    string
		raw     string
		wantNil bool
		wantVal uint64
	}{
		{name: "empty", raw: "", wantNil: true},
		{name: "whitespace", raw: "   ", wantNil: true},
		{name: "numeric delay", raw: "45", wantVal: 45},
		{name: "zero delay", raw: "0", wantVal: 0},
		{name: "negative delay", raw: "-5", wantNil: true},
		{name: "malformed", raw: "not-a-date", wantNil: true},
		// 10:00:10.000 - 10:00:00.200 = 9.8s -> rounds up to 10s
		{name: "future HTTP-date rounds up", raw: "Sun, 13 Dec 2026 10:00:10 GMT", wantVal: 10},
		// Exact whole seconds when now has zero nanos checked below; here 10:00:01 - 10:00:00.200 = 0.8s -> 1s
		{name: "future sub-second rounds up to 1", raw: "Sun, 13 Dec 2026 10:00:01 GMT", wantVal: 1},
		{name: "past HTTP-date clamps to zero", raw: "Sun, 13 Dec 2026 09:59:00 GMT", wantVal: 0},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := parseRetryAfter(tc.raw, now)
			if tc.wantNil {
				if got != nil {
					t.Fatalf("parseRetryAfter(%q) = %d, want nil", tc.raw, *got)
				}
				return
			}
			if got == nil || *got != tc.wantVal {
				t.Fatalf("parseRetryAfter(%q) = %v, want %d", tc.raw, got, tc.wantVal)
			}
		})
	}

	// Exact whole-second boundary does not over-round.
	exactNow := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	got := parseRetryAfter("Sun, 13 Dec 2026 10:00:10 GMT", exactNow)
	if got == nil || *got != 10 {
		t.Fatalf("exact whole second = %v, want 10", got)
	}
}

func TestHostWithOptionalPortTable(t *testing.T) {
	t.Parallel()

	cases := []struct {
		raw        string
		wantHost   string
		wantOrigin string
	}{
		{raw: "https://Example.COM", wantHost: "example.com", wantOrigin: "https://example.com"},
		{raw: "https://Example.COM:8443", wantHost: "example.com:8443", wantOrigin: "https://example.com:8443"},
		{raw: "http://127.0.0.1", wantHost: "127.0.0.1", wantOrigin: "http://127.0.0.1"},
		{raw: "http://127.0.0.1:8080", wantHost: "127.0.0.1:8080", wantOrigin: "http://127.0.0.1:8080"},
		{raw: "https://[2001:DB8::1]", wantHost: "[2001:db8::1]", wantOrigin: "https://[2001:db8::1]"},
		{raw: "https://[2001:DB8::1]:8443", wantHost: "[2001:db8::1]:8443", wantOrigin: "https://[2001:db8::1]:8443"},
	}

	for _, tc := range cases {
		u, err := url.Parse(tc.raw)
		if err != nil {
			t.Fatalf("url.Parse(%q): %v", tc.raw, err)
		}
		if got := hostWithOptionalPort(u); got != tc.wantHost {
			t.Errorf("hostWithOptionalPort(%q) = %q, want %q", tc.raw, got, tc.wantHost)
		}
		if got := formatOriginForError(u); got != tc.wantOrigin {
			t.Errorf("formatOriginForError(%q) = %q, want %q", tc.raw, got, tc.wantOrigin)
		}
	}
}

func TestIndexNowCustomClientFallbackTimeoutAndBodyDrainBounded(t *testing.T) {
	t.Parallel()

	t.Run("stalled headers hit fallback timeout", func(t *testing.T) {
		t.Parallel()
		unblock := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-unblock:
			case <-r.Context().Done():
			}
		}))
		defer func() {
			close(unblock)
			srv.Close()
		}()

		cfg := DefaultConfig()
		cfg.BaseURL = "https://acme.test"
		cfg.IndexNowKey = "indexnow-key-1234"
		cfg.IndexNowEndpoint = srv.URL
		cfg.AllowInsecureEndpoint = true
		cfg.HTTPClient = &http.Client{Transport: srv.Client().Transport, Timeout: 0}

		client := NewIndexNowClient(cfg)
		client.fallbackTimeout = 100 * time.Millisecond

		start := time.Now()
		_, err := client.SubmitURLs(context.Background(), []string{"https://acme.test/a"})
		elapsed := time.Since(start)
		if !errors.Is(err, ErrIndexNowTransport) || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected ErrIndexNowTransport wrapping DeadlineExceeded, got %v", err)
		}
		if elapsed > 2*time.Second {
			t.Fatalf("fallback timeout took too long: %v", elapsed)
		}
	})

	t.Run("shorter caller deadline is respected", func(t *testing.T) {
		t.Parallel()
		unblock := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-unblock:
			case <-r.Context().Done():
			}
		}))
		defer func() {
			close(unblock)
			srv.Close()
		}()

		cfg := DefaultConfig()
		cfg.BaseURL = "https://acme.test"
		cfg.IndexNowKey = "indexnow-key-1234"
		cfg.IndexNowEndpoint = srv.URL
		cfg.AllowInsecureEndpoint = true
		cfg.HTTPClient = &http.Client{Transport: srv.Client().Transport, Timeout: 0}

		client := NewIndexNowClient(cfg)
		client.fallbackTimeout = 2 * time.Second

		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
		defer cancel()

		start := time.Now()
		_, err := client.SubmitURLs(ctx, []string{"https://acme.test/a"})
		elapsed := time.Since(start)
		if !errors.Is(err, ErrIndexNowTransport) || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected ErrIndexNowTransport wrapping DeadlineExceeded, got %v", err)
		}
		if elapsed > 500*time.Millisecond {
			t.Fatalf("caller deadline was not respected: elapsed=%v", elapsed)
		}
	})

	t.Run("stalled response body drain is bounded by fallback timeout", func(t *testing.T) {
		t.Parallel()
		unblock := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", "1024")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("partial"))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			select {
			case <-unblock:
			case <-r.Context().Done():
			}
		}))
		defer func() {
			close(unblock)
			srv.Close()
		}()

		cfg := DefaultConfig()
		cfg.BaseURL = "https://acme.test"
		cfg.IndexNowKey = "indexnow-key-1234"
		cfg.IndexNowEndpoint = srv.URL
		cfg.AllowInsecureEndpoint = true
		cfg.HTTPClient = &http.Client{Transport: srv.Client().Transport, Timeout: 0}

		client := NewIndexNowClient(cfg)
		client.fallbackTimeout = 100 * time.Millisecond

		start := time.Now()
		_, err := client.SubmitURLs(context.Background(), []string{"https://acme.test/a"})
		elapsed := time.Since(start)
		if !errors.Is(err, ErrIndexNowTransport) || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected stalled body drain to fail with ErrIndexNowTransport/DeadlineExceeded, got %v", err)
		}
		if elapsed > 2*time.Second {
			t.Fatalf("body drain took too long: %v", elapsed)
		}
	})
}

func TestSingleflightCallerCancellation(t *testing.T) {
	t.Parallel()

	var fg sitemapFlightGroup
	key := sitemapFlightKey{key: "cancel-test", gen: 0}

	t.Run("one caller cancels while second caller still succeeds", func(t *testing.T) {
		entered := make(chan struct{})
		release := make(chan struct{})
		var buildCanceled bool

		ctx1, cancel1 := context.WithCancel(context.Background())
		errCh1 := make(chan error, 1)
		go func() {
			_, err := fg.do(ctx1, key, func(buildCtx context.Context) (cachedSitemapEntry, error) {
				close(entered)
				select {
				case <-release:
					return cachedSitemapEntry{XML: "<ok/>", ETag: `"ok"`}, nil
				case <-buildCtx.Done():
					buildCanceled = true
					return cachedSitemapEntry{}, buildCtx.Err()
				}
			})
			errCh1 <- err
		}()

		<-entered
		resCh2 := make(chan cachedSitemapEntry, 1)
		errCh2 := make(chan error, 1)
		go func() {
			entry, err := fg.do(context.Background(), key, func(context.Context) (cachedSitemapEntry, error) {
				t.Error("second caller should have joined existing flight")
				return cachedSitemapEntry{}, nil
			})
			resCh2 <- entry
			errCh2 <- err
		}()

		// Give caller 2 time to join flight.
		time.Sleep(20 * time.Millisecond)
		cancel1()
		if err := <-errCh1; !errors.Is(err, context.Canceled) {
			t.Fatalf("caller 1 err=%v, want context.Canceled", err)
		}

		close(release)
		if err := <-errCh2; err != nil {
			t.Fatalf("caller 2 failed: %v", err)
		}
		if entry := <-resCh2; entry.XML != "<ok/>" || buildCanceled {
			t.Fatalf("unexpected caller 2 result=%+v buildCanceled=%v", entry, buildCanceled)
		}
	})

	t.Run("sole caller cancellation cancels underlying build", func(t *testing.T) {
		entered := make(chan struct{})
		buildDone := make(chan error, 1)

		ctx, cancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() {
			_, err := fg.do(ctx, key, func(buildCtx context.Context) (cachedSitemapEntry, error) {
				close(entered)
				<-buildCtx.Done()
				buildDone <- buildCtx.Err()
				return cachedSitemapEntry{}, buildCtx.Err()
			})
			errCh <- err
		}()

		<-entered
		cancel()
		if err := <-errCh; !errors.Is(err, context.Canceled) {
			t.Fatalf("caller err=%v, want context.Canceled", err)
		}
		select {
		case err := <-buildDone:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("build err=%v, want context.Canceled", err)
			}
		case <-time.After(time.Second):
			t.Fatal("underlying build was not cancelled when sole caller cancelled")
		}
	})
}
