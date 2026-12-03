package controlplane

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"syscall"
	"time"

	"github.com/plat5dev/cli/internal/config"
)

const maxResponseBytes = 16 << 20 // 16 MiB

// Client talks to the control plane's admin API (config.go has the calls).
type Client struct {
	BaseURL    string
	AdminToken string
	HTTP       *http.Client
}

func noRedirects(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

func New(baseURL, adminToken string) *Client {
	return &Client{
		BaseURL:    strings.TrimRight(baseURL, "/"),
		AdminToken: adminToken,
		HTTP: &http.Client{
			Timeout:       30 * time.Second,
			CheckRedirect: noRedirects,
		},
	}
}

func (c *Client) httpClient() *http.Client {
	if c.HTTP == nil {
		return &http.Client{Timeout: 30 * time.Second, CheckRedirect: noRedirects}
	}
	cp := *c.HTTP
	if cp.CheckRedirect == nil {
		cp.CheckRedirect = noRedirects
	}
	return &cp
}

// APIError is a Plat5 error envelope.
type APIError struct {
	StatusCode int
	Code       string
	Message    string
	RequestID  string
	Raw        string
}

func (e *APIError) Error() string {
	if e.Code != "" {
		if e.RequestID != "" {
			return fmt.Sprintf("%s: %s (HTTP %d, request_id %s)", e.Code, e.Message, e.StatusCode, e.RequestID)
		}
		return fmt.Sprintf("%s: %s (HTTP %d)", e.Code, e.Message, e.StatusCode)
	}
	return fmt.Sprintf("HTTP %d: %s", e.StatusCode, e.Raw)
}

type errorEnvelope struct {
	Error struct {
		Code      string `json:"code"`
		Message   string `json:"message"`
		RequestID string `json:"request_id"`
	} `json:"error"`
}

// Ready reports whether the admin API answers with this token: GET /revisions,
// which answers before the first apply too.
func (c *Client) Ready() bool {
	return c.ReadyContext(context.Background())
}

// ReadyContext checks GET /revisions respecting ctx cancellation.
func (c *Client) ReadyContext(ctx context.Context) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+"/revisions", nil)
	if err != nil {
		return false
	}
	c.auth(req)
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return false
	}
	_ = resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

func (c *Client) auth(req *http.Request) {
	if c.AdminToken != "" {
		req.Header.Set("Authorization", "Bearer "+c.AdminToken)
	}
}

func parseErr(code int, body []byte) error {
	var env errorEnvelope
	if json.Unmarshal(body, &env) == nil && env.Error.Code != "" {
		return &APIError{
			StatusCode: code,
			Code:       env.Error.Code,
			Message:    env.Error.Message,
			RequestID:  env.Error.RequestID,
			Raw:        string(body),
		}
	}
	return &APIError{StatusCode: code, Raw: strings.TrimSpace(string(body))}
}

func (c *Client) wrapTransportErr(err error) error {
	if errors.Is(err, syscall.ECONNREFUSED) || strings.Contains(strings.ToLower(err.Error()), "connection refused") {
		if config.IsLoopbackURL(c.BaseURL) {
			return fmt.Errorf("control plane at %s is not reachable (%w)\n  Is the local stack running? Run `plat5 start`", c.BaseURL, err)
		}
	}
	return fmt.Errorf("control plane at %s: %w", c.BaseURL, err)
}

// WaitReady polls until Ready or timeout.
func (c *Client) WaitReady(timeout time.Duration) error {
	return c.WaitReadyContext(context.Background(), timeout)
}

// WaitReadyContext polls until ReadyContext succeeds, ctx is cancelled, or timeout elapses.
func (c *Client) WaitReadyContext(ctx context.Context, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if c.ReadyContext(ctx) {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	return fmt.Errorf("timeout waiting for the control plane at %s", c.BaseURL)
}
