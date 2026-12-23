// Package apiclient provides the shared authenticated JSON REST transport for
// AuthProxy command-line applications.
package apiclient

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// DefaultRequestTimeout bounds the complete request, including the body read.
const DefaultRequestTimeout = 30 * time.Second

// DefaultInvocationTimeout exceeds the server's default 60-second Tool
// execution limit, leaving time for admission and response transfer.
const DefaultInvocationTimeout = 90 * time.Second

const maxResponseBytes = 16 << 20

// ErrAuthorizationRequired indicates that the caller supplied no request authorizer.
var ErrAuthorizationRequired = errors.New("request authorization is required")

// ErrRequestFailed reports a transport failure without exposing endpoint URLs
// or sensitive transport details.
var ErrRequestFailed = errors.New("API request failed")

// ErrResourceNotFound identifies an HTTP 404 response.
var ErrResourceNotFound = errors.New("not found")

// APIError exposes an HTTP failure status without including the response body,
// which can contain sensitive data.
type APIError struct{ StatusCode int }

// Error formats the status and its standard HTTP description.
func (e *APIError) Error() string {
	return fmt.Sprintf("AuthProxy API returned HTTP %d (%s)", e.StatusCode, http.StatusText(e.StatusCode))
}

// Is identifies missing resources without discarding the HTTP status.
func (e *APIError) Is(target error) bool {
	return target == ErrResourceNotFound && e.StatusCode == http.StatusNotFound
}

// Client sends authenticated requests to the selected service's v1 API without
// following redirects or retrying failed operations.
type Client struct {
	baseURL   string
	authorize func(*http.Request)
	http      *http.Client
}

// ValidateServiceURL checks the base URL shared by JSON and streaming clients.
// Errors identify the service without exposing the supplied URL.
func ValidateServiceURL(serviceURL, serviceName string) error {
	u, err := url.Parse(serviceURL)
	if err != nil ||
		u.Host == "" ||
		(u.Scheme != "http" && u.Scheme != "https") ||
		u.User != nil ||
		u.RawQuery != "" ||
		u.ForceQuery ||
		strings.Contains(serviceURL, "#") {
		return fmt.Errorf("a valid %s service URL without credentials, query or fragment is required", serviceName)
	}
	return nil
}

// NewClient validates the base service URL and configures the request deadline.
// The service name is used in diagnostics. A zero timeout disables the client
// deadline, leaving any caller context deadline in effect.
func NewClient(
	serviceURL, serviceName string,
	timeout time.Duration,
	authorize func(*http.Request),
) (*Client, error) {
	if err := ValidateServiceURL(serviceURL, serviceName); err != nil {
		return nil, err
	}
	if authorize == nil {
		return nil, ErrAuthorizationRequired
	}
	if timeout < 0 {
		return nil, fmt.Errorf("request timeout cannot be negative")
	}

	return &Client{
		baseURL:   strings.TrimRight(serviceURL, "/") + "/api/v1",
		authorize: authorize,
		http: &http.Client{
			Timeout: timeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}, nil
}

// Request sends one JSON API request. Path is a URL-escaped route relative to
// /api/v1 without a leading slash, and query values are encoded separately. On
// success it returns the bounded response bytes and headers. Non-2xx responses
// produce an APIError without reading the response body.
func (c *Client) Request(
	ctx context.Context,
	method, path string,
	query url.Values,
	body []byte,
) ([]byte, http.Header, error) {
	endpoint := c.baseURL + "/" + path
	if len(query) > 0 {
		endpoint += "?" + query.Encode()
	}

	req, err := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, nil, fmt.Errorf("cannot construct API request")
	}

	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	c.authorize(req)

	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}

		if errors.Is(err, context.DeadlineExceeded) {
			return nil, nil, fmt.Errorf("API request timed out: %w", context.DeadlineExceeded)
		}

		return nil, nil, ErrRequestFailed
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, nil, &APIError{StatusCode: resp.StatusCode}
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}

		if errors.Is(err, context.DeadlineExceeded) {
			return nil, nil, fmt.Errorf("API response timed out: %w", context.DeadlineExceeded)
		}

		return nil, nil, fmt.Errorf("cannot read API response")
	}

	if len(data) > maxResponseBytes {
		return nil, nil, fmt.Errorf("API response exceeds 16 MiB limit")
	}

	return data, resp.Header, nil
}
