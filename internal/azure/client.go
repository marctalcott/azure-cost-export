// Package azure calls the three Azure APIs the tool reads from: Cost Management (cost
// details reports), Resource Graph (inventory and Advisor) and Azure Monitor (metrics).
// It also asks Microsoft Graph for the name of an app that is signed in. It only ever reads.
package azure

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
)

const (
	ARMScope     = "https://management.azure.com/.default"
	MetricsScope = "https://metrics.monitor.azure.com/.default"
	MSGraphScope = "https://graph.microsoft.com/.default"
)

// Client sends authenticated requests and retries throttled ones.
type Client struct {
	cred azcore.TokenCredential
	http *http.Client
	log  *slog.Logger

	// ARMEndpoint, MSGraphEndpoint and MetricsEndpoint are replaced in tests.
	ARMEndpoint     string
	MSGraphEndpoint string
	MetricsEndpoint func(region string) string
	// MaxAttempts is how many times a throttled or failed request is sent.
	MaxAttempts int
	// TenantID, when set, asks the credential for tokens from that directory rather
	// than its default one.
	TenantID string
	// Sleep waits; tests replace it to run without delays.
	Sleep func(ctx context.Context, d time.Duration) error

	mu     sync.Mutex
	tokens map[string]azcore.AccessToken
}

// NewClient makes a client that signs its requests with cred. Functions named New... are
// how Go code usually creates an object; there are no constructors.
func NewClient(cred azcore.TokenCredential, log *slog.Logger) *Client {
	return &Client{
		cred:            cred,
		http:            &http.Client{},
		log:             log,
		ARMEndpoint:     "https://management.azure.com",
		MSGraphEndpoint: "https://graph.microsoft.com",
		MetricsEndpoint: func(region string) string {
			return "https://" + region + ".metrics.monitor.azure.com"
		},
		MaxAttempts: 8,
		Sleep:       sleepCtx,
		tokens:      map[string]azcore.AccessToken{},
	}
}

// HTTPError is a response Azure refused or failed.
type HTTPError struct {
	Method, URL string
	Status      int
	Body        string
}

// Error is the message shown for the failure, with a long response cut short. Having this
// method is what lets HTTPError be used as a Go error.
func (e *HTTPError) Error() string {
	body := e.Body
	if len(body) > 500 {
		body = body[:500] + "…"
	}
	return fmt.Sprintf("%s %s: %d %s", e.Method, e.URL, e.Status, body)
}

// IsStatus reports whether err is an HTTPError with the given status.
func IsStatus(err error, status int) bool {
	var he *HTTPError
	return errors.As(err, &he) && he.Status == status
}

// token returns an access token for an Azure service, reusing the last one until it is
// within five minutes of expiring. The lock (c.mu) lets only one goroutine do this at a
// time.
func (c *Client) token(ctx context.Context, scope string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	key := c.TenantID + "|" + scope
	if t, ok := c.tokens[key]; ok && time.Until(t.ExpiresOn) > 5*time.Minute {
		return t.Token, nil
	}
	t, err := c.cred.GetToken(ctx, policy.TokenRequestOptions{Scopes: []string{scope}, TenantID: c.TenantID})
	if err != nil {
		return "", fmt.Errorf("get token for %s: %w", scope, err)
	}
	c.tokens[key] = t
	return t.Token, nil
}

// do sends a request, retrying 429 and 5xx responses and network errors. A scope of ""
// sends no token (used for pre-signed blob links). body, when not nil, is sent as JSON.
// A response of 400 or more is returned as *HTTPError along with the response.
func (c *Client) do(ctx context.Context, method, url, scope string, body any) (*http.Response, []byte, error) {
	var payload []byte
	if body != nil {
		var err error
		if payload, err = json.Marshal(body); err != nil {
			return nil, nil, err
		}
	}
	for attempt := 1; ; attempt++ {
		resp, data, err := c.once(ctx, method, url, scope, payload)
		retry := err != nil && ctx.Err() == nil
		if err == nil && (resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500) {
			retry = true
			err = &HTTPError{Method: method, URL: url, Status: resp.StatusCode, Body: string(data)}
		}
		if !retry || attempt >= c.MaxAttempts {
			if err == nil && resp.StatusCode >= 400 {
				err = &HTTPError{Method: method, URL: url, Status: resp.StatusCode, Body: string(data)}
			}
			return resp, data, err
		}
		var h http.Header
		if resp != nil {
			h = resp.Header
		}
		wait := retryAfter(h, attempt)
		c.log.Info("retrying", "method", method, "url", trimQuery(url), "attempt", attempt, "wait", wait, "err", err)
		if err := c.Sleep(ctx, wait); err != nil {
			return nil, nil, err
		}
	}
}

// once sends a single request, with no retries, and reads the whole response.
func (c *Client) once(ctx context.Context, method, url, scope string, payload []byte) (*http.Response, []byte, error) {
	var rd io.Reader = http.NoBody
	if payload != nil {
		rd = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, rd)
	if err != nil {
		return nil, nil, err
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if scope != "" {
		tok, err := c.token(ctx, scope)
		if err != nil {
			return nil, nil, err
		}
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, nil, err
	}
	return resp, data, nil
}

// retryAfterHeaders are the headers Azure uses to say how long to wait. Cost Management
// has its own; Resource Graph says when the caller's quota resets.
var retryAfterHeaders = []string{
	"Retry-After",
	"x-ms-ratelimit-microsoft.costmanagement-qpu-retry-after",
	"x-ms-ratelimit-microsoft.costmanagement-entity-retry-after",
	"x-ms-ratelimit-microsoft.costmanagement-tenant-retry-after",
	"x-ms-ratelimit-microsoft.costmanagement-client-retry-after",
	"x-ms-user-quota-resets-after",
}

// retryAfter is the longest wait any header asks for, or an exponential backoff with
// jitter when none does. It is capped at five minutes.
func retryAfter(h http.Header, attempt int) time.Duration {
	var wait time.Duration
	for _, name := range retryAfterHeaders {
		if d, ok := parseWait(h.Get(name)); ok && d > wait {
			wait = d
		}
	}
	if wait == 0 {
		wait = time.Duration(1<<min(attempt, 6)) * time.Second
		wait += time.Duration(rand.Int64N(int64(time.Second)))
	}
	return min(wait, 5*time.Minute)
}

// parseWait reads seconds ("30"), a clock span ("00:00:05") or an HTTP date.
func parseWait(v string) (time.Duration, bool) {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0, false
	}
	if n, err := strconv.ParseFloat(v, 64); err == nil {
		return time.Duration(n * float64(time.Second)), true
	}
	if parts := strings.Split(v, ":"); len(parts) == 3 {
		h, e1 := strconv.Atoi(parts[0])
		m, e2 := strconv.Atoi(parts[1])
		s, e3 := strconv.ParseFloat(parts[2], 64)
		if e1 == nil && e2 == nil && e3 == nil {
			return time.Duration(h)*time.Hour + time.Duration(m)*time.Minute + time.Duration(s*float64(time.Second)), true
		}
	}
	if t, err := http.ParseTime(v); err == nil {
		return max(time.Until(t), 0), true
	}
	return 0, false
}

// sleepCtx waits for d, or returns early with an error if ctx is cancelled first.
func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// trimQuery drops the query string, which for blob links holds a signature.
func trimQuery(u string) string {
	if i := strings.IndexByte(u, '?'); i >= 0 {
		return u[:i]
	}
	return u
}
