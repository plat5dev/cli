package controlplane

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	plat5cfg "github.com/plat5dev/plat5/pkg/config"
)

// The config API (plat5 docs/reference/api/control-plane.md): dry run, apply,
// revisions, reader status.

// Plan is a dry run's answer: the plan (plat5 docs/concepts/config.md#the-plan),
// and every service of the planned config as the gateway feed serves it (plat5
// docs/reference/api/control-plane.md#dry-run).
type Plan struct {
	Revision int64              `json:"revision"`
	Summary  Summary            `json:"summary"`
	Changes  []Change           `json:"changes"`
	Services map[string]Service `json:"services"`
}

type Summary struct {
	Add     int64 `json:"add"`
	Change  int64 `json:"change"`
	Remove  int64 `json:"remove"`
	Blocked int64 `json:"blocked"`
}

// Change is one plan line. Before and After hold only the fields that differ,
// as the server sent them: Before is absent on an add, After on a remove.
type Change struct {
	Op      string          `json:"op"`
	What    string          `json:"what"`
	Name    string          `json:"name"`
	Before  json.RawMessage `json:"before,omitempty"`
	After   json.RawMessage `json:"after,omitempty"`
	Routes  []RouteChange   `json:"routes,omitempty"`
	Blocked *Blocked        `json:"blocked,omitempty"`
}

// RouteChange is one expanded route on a service line.
type RouteChange struct {
	Op     string          `json:"op"`
	Method string          `json:"method"`
	Path   string          `json:"path"`
	Before json.RawMessage `json:"before,omitempty"`
	After  json.RawMessage `json:"after,omitempty"`
}

type Blocked struct {
	Reason   string   `json:"reason"`
	InTheWay InTheWay `json:"in_the_way"`
}

type InTheWay struct {
	Nodes  int64    `json:"nodes"`
	Sample []string `json:"sample"`
}

// Service is a service as the gateway feed serves it, defaults filled in and
// its routes expanded, sorted by path, then method (plat5
// docs/reference/api/internal.md#control-plane-feeds).
type Service struct {
	URL          string   `json:"url"`
	Timeouts     Timeouts `json:"timeouts"`
	MaxBodyBytes uint64   `json:"max_body_bytes"`
	Routes       []Route  `json:"routes"`
}

type Timeouts struct {
	Connect string `json:"connect"`
	Read    string `json:"read"`
}

// Route is one route as the gateway matches it.
type Route struct {
	Path     string `json:"path"`
	Method   string `json:"method"`
	Scope    string `json:"scope"`
	Upstream string `json:"upstream"`
	// Permissions is nil outside a kind scope.
	Permissions  *Required           `json:"permissions"`
	RateLimit    []string            `json:"rate_limit"`
	Audit        bool                `json:"audit"`
	AllowDeleted bool                `json:"allow_deleted"`
	RequireJWT   bool                `json:"require_jwt,omitempty"`
	Resource     *AuthorizerResource `json:"resource,omitempty"`
}

type AuthorizerResource struct {
	Type string `json:"type"`
	ID   string `json:"id"`
}

func (r AuthorizerResource) String() string {
	return fmt.Sprintf("resource[%s:%s]", r.Type, r.ID)
}

// Required is permissions: a list, any one of which admits, or any_member.
type Required struct {
	AnyMember   bool
	Permissions []string
}

func (r *Required) UnmarshalJSON(data []byte) error {
	var s string
	if json.Unmarshal(data, &s) == nil {
		if s != "any_member" {
			return fmt.Errorf("permissions: %q", s)
		}
		r.AnyMember = true
		return nil
	}
	return json.Unmarshal(data, &r.Permissions)
}

func (r Required) String() string {
	if r.AnyMember {
		return "any_member"
	}
	return strings.Join(r.Permissions, ", ")
}

// Empty reports a plan with nothing to change.
func (p *Plan) Empty() bool { return len(p.Changes) == 0 }

// Applied is an apply's answer.
type Applied struct {
	Revision int64   `json:"revision"`
	Summary  Summary `json:"summary"`
}

// RevisionActor is the verified caller identity recorded by the control plane.
type RevisionActor struct {
	Type       string `json:"type"`
	Issuer     string `json:"issuer,omitempty"`
	IssuerName string `json:"issuer_name,omitempty"`
	Subject    string `json:"subject,omitempty"`
}

// ChangeMetadata is optional caller-supplied metadata recorded alongside a revision.
type ChangeMetadata struct {
	Reason string `json:"reason,omitempty"`
	Ref    string `json:"ref,omitempty"`
}

// Revision is one applied config, as sent.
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
	var plan Plan
	if err := c.do(http.MethodPost, "/apply?dry_run=true", body, &plan); err != nil {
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
	headers := map[string]string{}
	if opts.Reason != "" {
		headers["X-Plat5-Change-Reason"] = opts.Reason
	}
	if opts.Ref != "" {
		headers["X-Plat5-Change-Ref"] = opts.Ref
	}
	var out Applied
	if err := c.doWithHeaders(http.MethodPost, "/apply", body, headers, true, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// AuthInfo is GET /auth/info (public, unauthenticated).
func (c *Client) AuthInfo() (*AuthInfo, error) {
	var out AuthInfo
	if err := c.doWithHeaders(http.MethodGet, "/auth/info", nil, nil, false, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// WhoAmI is GET /auth/whoami.
func (c *Client) WhoAmI() (*WhoAmI, error) {
	var out WhoAmI
	if err := c.do(http.MethodGet, "/auth/whoami", nil, &out); err != nil {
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
	if err := c.do(http.MethodGet, path, nil, &out); err != nil {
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
	if err := c.do(http.MethodGet, "/status", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) do(method, path string, body, out any) error {
	return c.doWithHeaders(method, path, body, nil, true, out)
}

func (c *Client) doWithHeaders(method, path string, body any, headers map[string]string, sendAuth bool, out any) error {
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequest(method, c.BaseURL+path, reader)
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
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("control plane at %s: %w", c.BaseURL, err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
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
