package controlplane

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"

	plat5cfg "github.com/plat5dev/plat5/pkg/config"
	plat5plan "github.com/plat5dev/plat5/pkg/config/plan"
)

// The config API (plat5 docs/reference/api/control-plane.md): dry run, apply,
// revisions, reader status.
// All plan, revision, and expanded service DTOs are directly aliased from
// github.com/plat5dev/plat5/pkg/config and pkg/config/plan (C4-3).

type (
	Plan               = plat5plan.Plan
	Summary            = plat5plan.Summary
	Change             = plat5plan.Change
	RouteChange        = plat5plan.RouteChange
	Blocked            = plat5plan.Blocked
	InTheWay           = plat5plan.InTheWay
	Applied            = plat5plan.Applied
	RevisionActor      = plat5plan.RevisionActor
	ChangeMetadata     = plat5plan.ChangeMetadata
	Service            = plat5cfg.ExpandedService
	Timeouts           = plat5cfg.FilledTimeouts
	Route              = plat5cfg.ExpandedRoute
	Required           = plat5cfg.Required
	AuthorizerResource = plat5cfg.Resource
)

// Revision is one applied config returned by GET /config or GET /revisions/{n}.
type Revision struct {
	Revision  int64           `json:"revision"`
	CreatedAt string          `json:"created_at"`
	Actor     *RevisionActor  `json:"actor,omitempty"`
	Metadata  *ChangeMetadata `json:"metadata,omitempty"`
	Config    map[string]any  `json:"config"`
}

// ApplyOptions carries optional change metadata headers for POST /apply.
type ApplyOptions struct {
	Reason string
	Ref    string
}

// AuthInfo is the public discovery payload returned by GET /auth/info.
type AuthInfo struct {
	Methods []string         `json:"methods"`
	Issuers []AuthInfoIssuer `json:"issuers"`
}

type AuthInfoIssuer struct {
	Name      string       `json:"name"`
	Issuer    string       `json:"issuer"`
	Audiences []string     `json:"audiences"`
	CLI       *AuthInfoCLI `json:"cli,omitempty"`
}

type AuthInfoCLI struct {
	ClientID                    string   `json:"client_id"`
	Audience                    string   `json:"audience,omitempty"`
	Scopes                      []string `json:"scopes,omitempty"`
	TokenSource                 string   `json:"token_source,omitempty"`
	AuthorizationEndpoint       string   `json:"authorization_endpoint,omitempty"`
	TokenEndpoint               string   `json:"token_endpoint,omitempty"`
	DeviceAuthorizationEndpoint string   `json:"device_authorization_endpoint,omitempty"`
}

// WhoAmI is the authenticated caller summary returned by GET /auth/whoami.
type WhoAmI struct {
	Actor  RevisionActor `json:"actor"`
	Access string        `json:"access"`
}

// ConfigError is a refused config or apply, with the envelope's details:
// field errors for VALIDATION_ERROR, the precondition for PLAN_STALE.
type ConfigError struct {
	*APIError
	Fields  []plat5cfg.FieldError
	Details map[string]any
}

func (e *ConfigError) Unwrap() error { return e.APIError }

// DryRun is POST /apply?dry_run=true.
func (c *Client) DryRun(body any) (*Plan, error) {
	return c.DryRunContext(context.Background(), body)
}

func (c *Client) DryRunContext(ctx context.Context, body any) (*Plan, error) {
	var plan Plan
	if err := c.do(ctx, http.MethodPost, "/apply?dry_run=true", body, &plan); err != nil {
		return nil, err
	}
	return &plan, nil
}

// ApplyConfig is POST /apply: the config with expect.
func (c *Client) ApplyConfig(body any) (*Applied, error) {
	return c.ApplyConfigWithOptions(body, ApplyOptions{})
}

// ApplyConfigWithOptions is POST /apply with optional change attribution headers.
func (c *Client) ApplyConfigWithOptions(body any, opts ApplyOptions) (*Applied, error) {
	return c.ApplyConfigContext(context.Background(), body, opts)
}

func (c *Client) ApplyConfigContext(ctx context.Context, body any, opts ApplyOptions) (*Applied, error) {
	headers := map[string]string{}
	if opts.Reason != "" {
		headers["X-Plat5-Change-Reason"] = opts.Reason
	}
	if opts.Ref != "" {
		headers["X-Plat5-Change-Ref"] = opts.Ref
	}
	var out Applied
	if err := c.doWithHeaders(ctx, http.MethodPost, "/apply", body, headers, true, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// AuthInfo is GET /auth/info (public, unauthenticated).
func (c *Client) AuthInfo() (*AuthInfo, error) {
	var out AuthInfo
	if err := c.doWithHeaders(context.Background(), http.MethodGet, "/auth/info", nil, nil, false, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// WhoAmI is GET /auth/whoami.
func (c *Client) WhoAmI() (*WhoAmI, error) {
	var out WhoAmI
	if err := c.do(context.Background(), http.MethodGet, "/auth/whoami", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// GetRevision is GET /revisions/{n}, or GET /config when n is 0.
func (c *Client) GetRevision(n int64) (*Revision, error) {
	path := "/config"
	if n > 0 {
		path = "/revisions/" + strconv.FormatInt(n, 10)
	}
	var out Revision
	if err := c.do(context.Background(), http.MethodGet, path, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Status is where each reader replica stands.
type Status struct {
	Revision int64            `json:"revision"`
	Gateway  []GatewayReplica `json:"gateway"`
	Identity []GatewayReplica `json:"identity"`
}

// GatewayReplica is a gateway replica that long-polled in the last minute: the
// revision it serves, and the newest it refused, if any, with why.
type GatewayReplica struct {
	Replica string   `json:"replica"`
	Loaded  int64    `json:"loaded"`
	Refused *Refusal `json:"refused"`
	SeenAt  string   `json:"seen_at"`
}

type Refusal struct {
	Revision int64  `json:"revision"`
	Reason   string `json:"reason"`
}

// Status is GET /status.
func (c *Client) Status() (*Status, error) {
	var out Status
	if err := c.do(context.Background(), http.MethodGet, "/status", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) do(ctx context.Context, method, path string, body, out any) error {
	return c.doWithHeaders(ctx, method, path, body, nil, true, out)
}

func (c *Client) doWithHeaders(ctx context.Context, method, path string, body any, headers map[string]string, sendAuth bool, out any) error {
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, reader)
	if err != nil {
		return err
	}
	if sendAuth {
		c.auth(req)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return c.wrapTransportErr(err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return fmt.Errorf("read %s %s response: %w", method, path, err)
	}
	if len(data) > maxResponseBytes {
		return fmt.Errorf("%s %s response exceeded %d bytes", method, path, maxResponseBytes)
	}
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return fmt.Errorf("%s %s returned unexpected HTTP redirect (%d)", method, path, resp.StatusCode)
	}
	if resp.StatusCode >= 400 {
		return configErr(resp.StatusCode, data)
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("decode %s %s: %w", method, path, err)
	}
	return nil
}

func configErr(code int, body []byte) error {
	base := parseErr(code, body).(*APIError)
	var env struct {
		Error struct {
			Details map[string]any `json:"details"`
		} `json:"error"`
	}
	_ = json.Unmarshal(body, &env)
	out := &ConfigError{APIError: base, Details: env.Error.Details}
	if fields, ok := env.Error.Details["fields"].([]any); ok {
		for _, f := range fields {
			m, _ := f.(map[string]any)
			path, _ := m["path"].(string)
			msg, _ := m["message"].(string)
			out.Fields = append(out.Fields, plat5cfg.FieldError{Path: path, Message: msg})
		}
	}
	return out
}
