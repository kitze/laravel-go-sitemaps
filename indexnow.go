package sitemaps

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"go.laravel.com/web"
)

const (
	// MaxURLsPerIndexNowBatch is the IndexNow protocol limit per HTTP POST payload.
	MaxURLsPerIndexNowBatch = 10_000
	indexNowRequestTimeout  = 15 * time.Second
)

// IndexNowResult summarizes a completed IndexNow batch submission.
type IndexNowResult struct {
	SubmittedURLs int   `json:"submittedUrls"`
	Batches       int   `json:"batches"`
	Statuses      []int `json:"statuses"`
}

// IndexNowClient submits updated URLs to IndexNow and serves the /{key}.txt ownership file.
type IndexNowClient struct {
	cfg             Config
	httpClient      *http.Client
	fallbackTimeout time.Duration
}

// NewIndexNowClient constructs a new IndexNowClient from Config.
func NewIndexNowClient(cfg Config) *IndexNowClient {
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{
			Timeout: indexNowRequestTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}
	return &IndexNowClient{
		cfg:             cfg,
		httpClient:      client,
		fallbackTimeout: indexNowRequestTimeout,
	}
}

// String redacts the IndexNow key.
func (c *IndexNowClient) String() string {
	return fmt.Sprintf("IndexNowClient{Config:%s}", c.cfg.String())
}

// KeyLocation returns the public key verification URL (`{base_url}/{key}.txt`).
func (c *IndexNowClient) KeyLocation() (string, error) {
	base, err := c.cfg.ResolvedBaseURL()
	if err != nil {
		return "", err
	}
	key, err := c.cfg.ValidatedIndexNowKey()
	if err != nil {
		return "", err
	}
	return buildKeyLocation(base, key), nil
}

// KeyFileResponse serves the plain-text IndexNow verification key for GET /{key}.txt using
// constant-time comparison, returning 404 with no-store on any mismatch.
func (c *IndexNowClient) KeyFileResponse(requestedKey string) (*web.Response, error) {
	configuredKey, err := c.cfg.ValidatedIndexNowKey()
	if err != nil {
		return nil, err
	}
	if subtle.ConstantTimeCompare([]byte(requestedKey), []byte(configuredKey)) != 1 {
		return (&web.Response{Status: http.StatusNotFound, Header: make(http.Header)}).
			WithHeader("Cache-Control", "no-store").
			WithHeader("X-Content-Type-Options", "nosniff"), nil
	}
	return web.Text(configuredKey).
		WithStatus(http.StatusOK).
		WithHeader("Content-Type", "text/plain; charset=utf-8").
		WithHeader("Cache-Control", "public, max-age=86400").
		WithHeader("X-Content-Type-Options", "nosniff"), nil
}

type indexNowPayload struct {
	Host        string   `json:"host"`
	Key         string   `json:"key"`
	KeyLocation string   `json:"keyLocation"`
	URLList     []string `json:"urlList"`
}

// SubmitURLs validates every URL upfront against the configured origin and submits them to IndexNow
// in batches of at most 10,000 URLs.
func (c *IndexNowClient) SubmitURLs(ctx context.Context, urls []string) (IndexNowResult, error) {
	if len(urls) == 0 {
		return IndexNowResult{}, nil
	}
	base, err := c.cfg.ResolvedBaseURL()
	if err != nil {
		return IndexNowResult{}, err
	}
	key, err := c.cfg.ValidatedIndexNowKey()
	if err != nil {
		return IndexNowResult{}, err
	}
	endpoint, err := c.cfg.ValidatedIndexNowEndpoint()
	if err != nil {
		return IndexNowResult{}, err
	}
	expectedHost := hostWithOptionalPort(base)
	keyLocation := buildKeyLocation(base, key)

	validated := make([]string, 0, len(urls))
	for _, raw := range urls {
		v, err := validateSameOriginIndexNowURL(base, expectedHost, raw)
		if err != nil {
			return IndexNowResult{}, err
		}
		validated = append(validated, v)
	}

	var statuses []int
	submitted := 0

	for batchIdx, start := 0, 0; start < len(validated); batchIdx, start = batchIdx+1, start+MaxURLsPerIndexNowBatch {
		end := min(start+MaxURLsPerIndexNowBatch, len(validated))
		batch := validated[start:end]

		bodyBytes, err := json.Marshal(indexNowPayload{
			Host:        expectedHost,
			Key:         key,
			KeyLocation: keyLocation,
			URLList:     batch,
		})
		if err != nil {
			return IndexNowResult{}, wrapError(ErrInvalidInput, "failed to encode IndexNow payload", err)
		}

		statusCode, err := c.submitBatch(ctx, endpoint.String(), bodyBytes, batchIdx, submitted)
		if err != nil {
			return IndexNowResult{}, err
		}
		statuses = append(statuses, statusCode)
		submitted += len(batch)
	}

	return IndexNowResult{
		SubmittedURLs: submitted,
		Batches:       len(statuses),
		Statuses:      statuses,
	}, nil
}

func (c *IndexNowClient) submitBatch(ctx context.Context, endpoint string, bodyBytes []byte, batchIdx, submitted int) (int, error) {
	batchCtx := ctx
	if c.httpClient.Timeout <= 0 {
		if _, hasDeadline := ctx.Deadline(); !hasDeadline {
			timeout := c.fallbackTimeout
			if timeout <= 0 {
				timeout = indexNowRequestTimeout
			}
			var cancel context.CancelFunc
			batchCtx, cancel = context.WithTimeout(ctx, timeout)
			defer cancel()
		}
	}

	req, err := http.NewRequestWithContext(batchCtx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return 0, &Error{
			Status:        http.StatusBadGateway,
			Code:          ErrIndexNowTransport.Code,
			Message:       fmt.Sprintf("IndexNow HTTP transport error on batch %d (after submitting %d URLs)", batchIdx, submitted),
			SubmittedURLs: submitted,
			FailedBatch:   batchIdx,
			Err:           err,
		}
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, &Error{
			Status:        http.StatusBadGateway,
			Code:          ErrIndexNowTransport.Code,
			Message:       fmt.Sprintf("IndexNow HTTP transport error on batch %d (after submitting %d URLs)", batchIdx, submitted),
			SubmittedURLs: submitted,
			FailedBatch:   batchIdx,
			Err:           err,
		}
	}
	defer resp.Body.Close()

	// Drain and close without logging or reflecting untrusted upstream response body.
	if _, err := io.Copy(io.Discard, io.LimitReader(resp.Body, 4096)); err != nil {
		return 0, &Error{
			Status:        http.StatusBadGateway,
			Code:          ErrIndexNowTransport.Code,
			Message:       fmt.Sprintf("IndexNow HTTP transport error on batch %d (after submitting %d URLs)", batchIdx, submitted),
			SubmittedURLs: submitted,
			FailedBatch:   batchIdx,
			Err:           err,
		}
	}

	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusAccepted {
		return resp.StatusCode, nil
	}

	if resp.StatusCode == http.StatusTooManyRequests {
		retryPtr := parseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
		return 0, &Error{
			Status:         http.StatusTooManyRequests,
			Code:           ErrIndexNowRateLimited.Code,
			Message:        fmt.Sprintf("IndexNow API rate limited submission on batch %d (after submitting %d URLs)", batchIdx, submitted),
			RetryAfterSecs: retryPtr,
			SubmittedURLs:  submitted,
			FailedBatch:    batchIdx,
			UpstreamStatus: resp.StatusCode,
		}
	}

	return 0, &Error{
		Status:         http.StatusBadGateway,
		Code:           ErrIndexNowAPI.Code,
		Message:        fmt.Sprintf("IndexNow API rejected batch %d with HTTP status %d (after submitting %d URLs)", batchIdx, resp.StatusCode, submitted),
		SubmittedURLs:  submitted,
		FailedBatch:    batchIdx,
		UpstreamStatus: resp.StatusCode,
	}
}

func parseRetryAfter(raw string, now time.Time) *uint64 {
	ra := strings.TrimSpace(raw)
	if ra == "" {
		return nil
	}
	if secs, err := strconv.ParseUint(ra, 10, 64); err == nil {
		return &secs
	}
	if until, err := http.ParseTime(ra); err == nil {
		d := until.Sub(now)
		var secs uint64
		if d > 0 {
			secs = uint64(d / time.Second)
			if d%time.Second != 0 {
				secs++
			}
		}
		return &secs
	}
	return nil
}

func buildKeyLocation(base *url.URL, key string) string {
	ref := &url.URL{Path: "/" + key + ".txt"}
	return base.ResolveReference(ref).String()
}

func hostWithOptionalPort(u *url.URL) string {
	host := strings.ToLower(u.Hostname())
	if port := u.Port(); port != "" {
		return net.JoinHostPort(host, port)
	}
	if strings.Contains(host, ":") {
		return "[" + host + "]"
	}
	return host
}

func formatOriginForError(u *url.URL) string {
	return fmt.Sprintf("%s://%s", strings.ToLower(u.Scheme), hostWithOptionalPort(u))
}

func validateSameOriginIndexNowURL(base *url.URL, expectedHost, raw string) (string, error) {
	if hasControlOrIllegalUnicode(raw) {
		return "", wrapError(ErrInvalidURL, "IndexNow URL must not contain control or illegal Unicode characters", nil)
	}
	if strings.Contains(raw, `\`) {
		return "", wrapError(ErrInvalidURL, "IndexNow URL must not contain backslashes", nil)
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", wrapError(ErrInvalidURL, "IndexNow URL must not be empty", nil)
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return "", wrapError(ErrInvalidURL, "invalid IndexNow URL syntax", err)
	}
	scheme := strings.ToLower(parsed.Scheme)
	if (scheme != "http" && scheme != "https") || parsed.Hostname() == "" {
		return "", wrapError(ErrInvalidURL, fmt.Sprintf("disallowed URL scheme %q for IndexNow submission", parsed.Scheme), nil)
	}
	if parsed.User != nil {
		return "", wrapError(ErrInvalidURL, "IndexNow URL must not contain userinfo credentials", nil)
	}
	if parsed.Fragment != "" || strings.Contains(trimmed, "#") {
		return "", wrapError(ErrInvalidURL, "IndexNow URL must not contain a fragment", nil)
	}
	if !sameOrigin(parsed, base) {
		return "", wrapError(ErrHostMismatch, fmt.Sprintf("origin %q does not match host %q", formatOriginForError(parsed), expectedHost), nil)
	}
	parsed.Scheme = scheme
	parsed.Host = strings.ToLower(parsed.Host)
	normQuery, err := normalizeRawQuery(parsed.RawQuery)
	if err != nil {
		return "", wrapError(ErrInvalidURL, err.Error(), nil)
	}
	parsed.RawQuery = normQuery
	finalStr := parsed.String()
	if len(finalStr) >= MaxURLLength {
		return "", wrapError(ErrInvalidURL, fmt.Sprintf("IndexNow URL length %d must be less than %d bytes", len(finalStr), MaxURLLength), nil)
	}
	return finalStr, nil
}
