package sitemaps

import (
	"errors"
	"fmt"
	"net/http"
)

// Sentinel errors returned by sitemap generation, validation, robots.txt, and IndexNow operations.
var (
	ErrInvalidBaseURL       = &Error{Status: http.StatusInternalServerError, Code: "invalid_base_url", Message: "invalid sitemap base URL"}
	ErrInvalidURL           = &Error{Status: http.StatusUnprocessableEntity, Code: "invalid_url", Message: "invalid sitemap URL"}
	ErrInvalidInput         = &Error{Status: http.StatusUnprocessableEntity, Code: "invalid_input", Message: "invalid sitemap input"}
	ErrEmptySitemap         = &Error{Status: http.StatusUnprocessableEntity, Code: "empty_sitemap", Message: "sitemap must contain at least one entry"}
	ErrInvalidLastmod       = &Error{Status: http.StatusUnprocessableEntity, Code: "invalid_lastmod", Message: "invalid lastmod timestamp; expected W3C Datetime (YYYY-MM-DD or YYYY-MM-DDTHH:MM[:SS[.frac]](Z|±HH:MM))"}
	ErrInvalidPriority      = &Error{Status: http.StatusUnprocessableEntity, Code: "invalid_priority", Message: "invalid priority value; expected a finite number in 0.0..=1.0"}
	ErrTooManyURLs          = &Error{Status: http.StatusUnprocessableEntity, Code: "too_many_urls", Message: "sitemap entry limit exceeded"}
	ErrTooManyImages        = &Error{Status: http.StatusUnprocessableEntity, Code: "too_many_images", Message: "sitemap image limit exceeded"}
	ErrDocumentTooLarge     = &Error{Status: http.StatusUnprocessableEntity, Code: "document_too_large", Message: "serialized XML sitemap exceeds sitemaps.org 50 MiB limit"}
	ErrMissingIndexNowKey   = &Error{Status: http.StatusServiceUnavailable, Code: "missing_indexnow_key", Message: "IndexNow key is not configured"}
	ErrInvalidIndexNowKey   = &Error{Status: http.StatusInternalServerError, Code: "invalid_indexnow_key", Message: "invalid IndexNow key; expected 8..=128 ASCII alphanumeric or '-' characters"}
	ErrInvalidIndexNowEndpt = &Error{Status: http.StatusInternalServerError, Code: "invalid_indexnow_endpoint", Message: "invalid IndexNow endpoint URL"}
	ErrHostMismatch         = &Error{Status: http.StatusUnprocessableEntity, Code: "host_mismatch", Message: "IndexNow URL origin does not match configured host"}
	ErrIndexNowTransport    = &Error{Status: http.StatusBadGateway, Code: "indexnow_transport", Message: "IndexNow HTTP transport error"}
	ErrIndexNowRateLimited  = &Error{Status: http.StatusTooManyRequests, Code: "indexnow_rate_limited", Message: "IndexNow API rate limited submission"}
	ErrIndexNowAPI          = &Error{Status: http.StatusBadGateway, Code: "indexnow_api_error", Message: "IndexNow API rejected batch"}
)

// Error is a structured sitemaps error implementing StatusCode() int for Laravel.
type Error struct {
	Status         int
	Code           string
	Message        string
	RetryAfterSecs *uint64
	SubmittedURLs  int
	FailedBatch    int
	UpstreamStatus int
	Err            error
}

func (e *Error) Error() string {
	if e.Message != "" {
		return e.Message
	}
	return http.StatusText(e.Status)
}

func (e *Error) StatusCode() int {
	if e.Status > 0 {
		return e.Status
	}
	return http.StatusInternalServerError
}

func (e *Error) Unwrap() error { return e.Err }

func (e *Error) Is(target error) bool {
	var other *Error
	if errors.As(target, &other) {
		return e.Code != "" && e.Code == other.Code
	}
	return false
}

func wrapError(base *Error, detail string, cause error) *Error {
	msg := base.Message
	if detail != "" {
		msg = fmt.Sprintf("%s: %s", base.Message, detail)
	}
	return &Error{
		Status:  base.Status,
		Code:    base.Code,
		Message: msg,
		Err:     cause,
	}
}
