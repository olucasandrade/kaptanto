// Package adminclient is the typed HTTP client for Kaptanto's admin API.
package adminclient

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/olucasandrade/kaptanto/internal/admin"
	"github.com/olucasandrade/kaptanto/internal/doctor"
)

// Options configure an admin API client.
type Options struct {
	BaseURL    string
	Token      string
	CAFile     string
	CertFile   string
	KeyFile    string
	SkipVerify bool
	Timeout    time.Duration
}

// Client talks to the admin HTTP API.
type Client struct {
	base  string
	token string
	http  *http.Client
}

// New builds a client with optional TLS settings.
func New(opts Options) (*Client, error) {
	base := strings.TrimRight(opts.BaseURL, "/")
	if base == "" {
		base = "http://127.0.0.1:7656"
	}
	tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12, InsecureSkipVerify: opts.SkipVerify} //nolint:gosec // explicit user opt-in
	if opts.CAFile != "" {
		pem, err := os.ReadFile(opts.CAFile)
		if err != nil {
			return nil, fmt.Errorf("read CA: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("no valid certificates in CA file %s", opts.CAFile)
		}
		tlsCfg.RootCAs = pool
	}
	if opts.CertFile != "" || opts.KeyFile != "" {
		cert, err := tls.LoadX509KeyPair(opts.CertFile, opts.KeyFile)
		if err != nil {
			return nil, fmt.Errorf("load client cert/key: %w", err)
		}
		tlsCfg.Certificates = []tls.Certificate{cert}
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.TLSClientConfig = tlsCfg
	timeout := opts.Timeout
	if timeout == 0 {
		timeout = 30 * time.Second
	}
	return &Client{
		base:  base,
		token: opts.Token,
		http: &http.Client{
			Transport: tr,
			Timeout:   timeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}, nil
}

// BaseURL returns the trimmed base URL.
func (c *Client) BaseURL() string { return c.base }

// HTTPClient exposes the underlying client for streaming requests.
func (c *Client) HTTPClient() *http.Client { return c.http }

// NewRequest builds an authenticated request relative to the base URL.
func (c *Client) NewRequest(ctx context.Context, method, path string, body io.Reader) (*http.Request, error) {
	u := path
	if !strings.HasPrefix(path, "http://") && !strings.HasPrefix(path, "https://") {
		u = c.base + path
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return nil, err
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	return req, nil
}

type apiError struct {
	Error string `json:"error"`
}

func checkStatus(resp *http.Response) error {
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var ae apiError
	if json.Unmarshal(body, &ae) == nil && ae.Error != "" {
		return fmt.Errorf("admin API %d: %s", resp.StatusCode, ae.Error)
	}
	return fmt.Errorf("admin API %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
}

func (c *Client) doJSON(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := c.NewRequest(ctx, method, path, body)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	if err := checkStatus(resp); err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if out != nil {
		return json.NewDecoder(resp.Body).Decode(out)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	return nil
}

// Status fetches GET /admin/v1/status.
func (c *Client) Status(ctx context.Context) (map[string]any, error) {
	var out map[string]any
	err := c.doJSON(ctx, http.MethodGet, "/admin/v1/status", nil, &out)
	return out, err
}

// Tape fetches GET /admin/v1/tape.
func (c *Client) Tape(ctx context.Context) (*admin.TapeSummary, error) {
	var out admin.TapeSummary
	if err := c.doJSON(ctx, http.MethodGet, "/admin/v1/tape", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Rewind issues GET /admin/v1/rewind and returns the raw streaming response.
// The caller must close resp.Body.
func (c *Client) Rewind(ctx context.Context, params url.Values) (*http.Response, error) {
	path := "/admin/v1/rewind"
	if enc := params.Encode(); enc != "" {
		path += "?" + enc
	}
	req, err := c.NewRequest(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	if err := checkStatus(resp); err != nil {
		return nil, err
	}
	return resp, nil
}

// SubmitReplay starts a replay job.
func (c *Client) SubmitReplay(ctx context.Context, req admin.ReplayRequest) (*admin.ReplayJobStatus, error) {
	var out admin.ReplayJobStatus
	if err := c.doJSON(ctx, http.MethodPost, "/admin/v1/replay", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// GetReplay fetches one replay job.
func (c *Client) GetReplay(ctx context.Context, id string) (*admin.ReplayJobStatus, error) {
	var out admin.ReplayJobStatus
	if err := c.doJSON(ctx, http.MethodGet, "/admin/v1/replays/"+id, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListReplays lists replay jobs.
func (c *Client) ListReplays(ctx context.Context) ([]admin.ReplayJobStatus, error) {
	var out struct {
		Replays []admin.ReplayJobStatus `json:"replays"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/admin/v1/replays", nil, &out); err != nil {
		return nil, err
	}
	return out.Replays, nil
}

// CancelReplay requests cancellation of a replay job.
func (c *Client) CancelReplay(ctx context.Context, id string) (*admin.ReplayJobStatus, error) {
	var out admin.ReplayJobStatus
	if err := c.doJSON(ctx, http.MethodPost, "/admin/v1/replays/"+id+"/cancel", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Verify fetches GET /admin/v1/verify.
func (c *Client) Verify(ctx context.Context) (*admin.VerifyResponse, error) {
	var out admin.VerifyResponse
	if err := c.doJSON(ctx, http.MethodGet, "/admin/v1/verify", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Stream opens the universal SSE event tap. params may include consumer,
// tables, operations. The caller must close resp.Body.
func (c *Client) Stream(ctx context.Context, params url.Values) (*http.Response, error) {
	path := "/admin/v1/stream"
	if enc := params.Encode(); enc != "" {
		path += "?" + enc
	}
	req, err := c.NewRequest(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "text/event-stream")
	// Streaming requests must not inherit the short default timeout.
	streamClient := *c.http
	streamClient.Timeout = 0
	resp, err := streamClient.Do(req)
	if err != nil {
		return nil, err
	}
	if err := checkStatus(resp); err != nil {
		return nil, err
	}
	return resp, nil
}

// DLQList fetches dead-lettered entries via the admin API.
func (c *Client) DLQList(ctx context.Context, consumer, table string, limit int) ([]map[string]any, error) {
	q := url.Values{}
	if consumer != "" {
		q.Set("consumer", consumer)
	}
	if table != "" {
		q.Set("table", table)
	}
	if limit > 0 {
		q.Set("limit", fmt.Sprintf("%d", limit))
	}
	var out struct {
		Entries []map[string]any `json:"entries"`
	}
	path := "/admin/v1/dlq"
	if enc := q.Encode(); enc != "" {
		path += "?" + enc
	}
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &out); err != nil {
		return nil, err
	}
	return out.Entries, nil
}

// DLQGet fetches one DLQ entry.
func (c *Client) DLQGet(ctx context.Context, id string) (map[string]any, error) {
	var out map[string]any
	if err := c.doJSON(ctx, http.MethodGet, "/admin/v1/dlq/"+id, nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// DLQDelete deletes one DLQ entry.
func (c *Client) DLQDelete(ctx context.Context, id string) error {
	return c.doJSON(ctx, http.MethodDelete, "/admin/v1/dlq/"+id, nil, nil)
}

// DLQReplay delivers one DLQ entry to target (primary, actions, action:<name>).
func (c *Client) DLQReplay(ctx context.Context, id, target string) (map[string]any, error) {
	if target == "" {
		target = "primary"
	}
	var out map[string]any
	if err := c.doJSON(ctx, http.MethodPost, "/admin/v1/dlq/"+id+"/replay", map[string]string{"target": target}, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// MetricsText fetches GET /admin/v1/metrics (Prometheus text exposition).
func (c *Client) MetricsText(ctx context.Context) (string, error) {
	req, err := c.NewRequest(ctx, http.MethodGet, "/admin/v1/metrics", nil)
	if err != nil {
		return "", err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return "", err
	}
	if err := checkStatus(resp); err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	return string(b), err
}

// HealthOK reports whether GET /admin/v1/health succeeds.
func (c *Client) HealthOK(ctx context.Context) bool {
	req, err := c.NewRequest(ctx, http.MethodGet, "/admin/v1/health", nil)
	if err != nil {
		return false
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return false
	}
	_ = resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

// Actions fetches configured action rules with redacted metadata.
func (c *Client) Actions(ctx context.Context) ([]admin.ActionView, error) {
	var out struct {
		Actions []admin.ActionView `json:"actions"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/admin/v1/actions", nil, &out); err != nil {
		return nil, err
	}
	return out.Actions, nil
}

// Doctor runs the readiness checks on the server.
func (c *Client) Doctor(ctx context.Context) (*doctor.Result, error) {
	var out doctor.Result
	if err := c.doJSON(ctx, http.MethodGet, "/admin/v1/doctor", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// RewindApply reconstructs and applies table state to target_dsn server-side.
func (c *Client) RewindApply(ctx context.Context, req admin.RewindApplyRequest) (*admin.RewindApplyResponse, error) {
	var out admin.RewindApplyResponse
	if err := c.doJSON(ctx, http.MethodPost, "/admin/v1/rewind/apply", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}
