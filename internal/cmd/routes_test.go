package cmd

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/plat5dev/cli/internal/controlplane"
)

func TestPrintRoutes(t *testing.T) {
	var buf bytes.Buffer
	printRoutes(&buf, map[string]controlplane.Service{
		"identity": {URL: "http://identity:3000", Routes: []controlplane.Route{
			{Method: "POST", Path: "/orgs", Scope: "user", Upstream: "/roots/organization"},
			{Method: "GET", Path: "/orgs/{organization}/roles", Scope: "organization", Upstream: "/nodes/{organization.id}/roles",
				Permissions: &controlplane.Required{AnyMember: true}},
		}},
		"e10s": {URL: "http://e10s:3000", Routes: []controlplane.Route{
			{Method: "DELETE", Path: "/orgs/{organization}/plans", Scope: "organization", Upstream: "/plans",
				Permissions: &controlplane.Required{Permissions: []string{"catalog:write", "organization:write"}}},
		}},
	})
	want := "e10s  http://e10s:3000\n" +
		"  DELETE  /orgs/{organization}/plans  organization  /plans                          catalog:write, organization:write\n" +
		"\n" +
		"identity  http://identity:3000\n" +
		"  POST    /orgs                       user          /roots/organization\n" +
		"  GET     /orgs/{organization}/roles  organization  /nodes/{organization.id}/roles  any_member\n"
	if buf.String() != want {
		t.Fatalf("got:\n%s\nwant:\n%s", buf.String(), want)
	}
}

func routesConfig(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	plat5 := `tenancy:
  kinds: { organization: { path: "/orgs/{organization}", list_permission: organization:read } }
  roles: { admin: { permissions: ["*"], bindable_at: [organization] } }
  creator_role: admin
rate_limits: { standard: { requests: 60, window: 60s } }
defaults: { rate_limit: [standard] }
identity: true
services: [services/e10s.yml]
`
	e10s := "e10s:\n  url: http://e10s:3000\n  scopes:\n    public:\n      routes:\n        - { path: /health, methods: [GET] }\n"
	_ = os.MkdirAll(filepath.Join(dir, "services"), 0o755)
	_ = os.WriteFile(filepath.Join(dir, "plat5.yml"), []byte(plat5), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "services/e10s.yml"), []byte(e10s), 0o644)
	return filepath.Join(dir, "plat5.yml")
}

// By default, `plat5 routes list` expands routes completely offline with no control plane running (D-4).
func TestRoutesListOfflineByDefault(t *testing.T) {
	path := routesConfig(t)
	cmd := newRoutesListCmd()
	cmd.SetArgs([]string{path})
	out := captureStdout(t, func() {
		if err := cmd.Execute(); err != nil {
			t.Fatal(err)
		}
	})
	for _, want := range []string{
		"e10s  http://e10s:3000",
		"GET     /health",
		"identity  http://identity:3000",
		"/orgs/{organization}/members",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("offline routes missing %q:\n%s", want, out)
		}
	}

	// Passing --control-plane-url without --live is rejected cleanly.
	bad := newRoutesListCmd()
	bad.SetArgs([]string{"--control-plane-url", "http://127.0.0.1:5402", path})
	if err := bad.Execute(); err == nil || !strings.Contains(err.Error(), "require --live") {
		t.Fatalf("expected --live requirement error, got %v", err)
	}
}

func dryRunServer(t *testing.T, status int, body string) (string, *map[string]any) {
	t.Helper()
	sent := map[string]any{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/apply" || r.URL.Query().Get("dry_run") != "true" {
			w.WriteHeader(404)
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&sent)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv.URL, &sent
}

func TestRoutesListLivePrintsTheDryRunsRoutes(t *testing.T) {
	clearAuthEnv(t)
	url, sent := dryRunServer(t, http.StatusOK, `{"revision": 3, "summary": {"add": 0, "change": 0, "remove": 0, "blocked": 0}, "changes": [],
		"services": {
			"e10s": {"url": "http://e10s:3000", "timeouts": {"connect": "10s", "read": "30s"}, "max_body_bytes": 10485760, "routes": [
				{"path": "/health", "method": "GET", "scope": "public", "upstream": "/health", "permissions": null, "rate_limit": ["standard"], "audit": false, "allow_deleted": false}
			]},
			"identity": {"url": "http://identity:3000", "timeouts": {"connect": "10s", "read": "30s"}, "max_body_bytes": 10485760, "routes": [
				{"path": "/orgs/{organization}/members", "method": "GET", "scope": "organization", "upstream": "/nodes/{organization.id}/members", "permissions": "any_member", "rate_limit": ["standard"], "audit": false, "allow_deleted": false}
			]}
		}}`)
	path := routesConfig(t)
	cmd := newRoutesListCmd()
	cmd.SetArgs([]string{"--live", "--control-plane-url", url, path})
	out := captureStdout(t, func() {
		if err := cmd.Execute(); err != nil {
			t.Fatal(err)
		}
	})
	want := "e10s  http://e10s:3000\n" +
		"  GET  /health                       public        /health\n" +
		"\n" +
		"identity  http://identity:3000\n" +
		"  GET  /orgs/{organization}/members  organization  /nodes/{organization.id}/members  any_member\n"
	if out != want {
		t.Fatalf("got:\n%s\nwant:\n%s", out, want)
	}
	if _, ok := (*sent)["services"].(map[string]any)["e10s"]; !ok {
		t.Fatalf("sent %v", *sent)
	}
}

func TestRoutesListLivePrintsARefusal(t *testing.T) {
	clearAuthEnv(t)
	url, _ := dryRunServer(t, http.StatusUnprocessableEntity, `{"error":{"code":"VALIDATION_ERROR","message":"x","details":{"fields":[
		{"path":"services.e10s.scopes.public.routes[0].path","message":"two routes of one shape"}]}}}`)
	path := routesConfig(t)
	cmd := newRoutesListCmd()
	cmd.SetArgs([]string{"--live", "--control-plane-url", url, path})
	var err error
	stderr := captureStderr(t, func() { err = cmd.Execute() })
	if err == nil || !strings.Contains(err.Error(), "VALIDATION_ERROR") {
		t.Fatalf("got %v", err)
	}
	if !strings.Contains(stderr, "services/e10s.yml: services.e10s.scopes.public.routes[0].path:") {
		t.Errorf("stderr:\n%s", stderr)
	}
}

func TestFixtureFeedServicesDecode(t *testing.T) {
	feeds, _ := filepath.Glob(filepath.Join(planFixtures, "*", "gateway-feed.json"))
	if len(feeds) == 0 {
		t.Skip("no plat5 checkout beside the CLI")
	}
	for _, f := range feeds {
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var feed struct {
			Services json.RawMessage `json:"services"`
		}
		if err := json.Unmarshal(data, &feed); err != nil {
			t.Fatal(err)
		}
		dec := json.NewDecoder(bytes.NewReader(feed.Services))
		dec.DisallowUnknownFields()
		var services map[string]controlplane.Service
		if err := dec.Decode(&services); err != nil {
			t.Errorf("%s: %v", f, err)
		}
		if len(services) == 0 {
			t.Errorf("%s: no services", f)
		}
	}
}
