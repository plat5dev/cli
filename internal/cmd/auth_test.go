package cmd

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/plat5dev/cli/internal/auth"
	"github.com/plat5dev/cli/internal/config"
)

func clearAuthEnv(t *testing.T) {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("PLAT5_CONTROL_PLANE_URL", "")
	t.Setenv("PLAT5_TOKEN", "")
	t.Setenv("PLAT5_TOKEN_FILE", "")
	t.Setenv("PLAT5_TOKEN_CMD", "")
	t.Setenv("PLAT5_OIDC_TOKEN", "")
	t.Setenv("PLAT5_OIDC_AUDIENCE", "")
	t.Setenv("ACTIONS_ID_TOKEN_REQUEST_URL", "")
	t.Setenv("ACTIONS_ID_TOKEN_REQUEST_TOKEN", "")
}

func TestConfigClientAuthPrecedenceAndCachedLogin(t *testing.T) {
	clearAuthEnv(t)
	t.Chdir(t.TempDir())

	// 1. Cached login session is picked up for its control-plane URL.
	store, err := auth.DefaultStore()
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Save("https://cp.prod.example.com", &auth.StoredCredential{
		Issuer:      "https://idp.example.com",
		ClientID:    "cli",
		AccessToken: "cached-oidc-jwt",
		ExpiresAt:   time.Now().UTC().Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	cpFlags := controlPlaneFlags{url: "https://cp.prod.example.com"}
	c, err := cpFlags.resolveClient(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if c.AdminToken != "cached-oidc-jwt" {
		t.Fatalf("expected cached token, got %q", c.AdminToken)
	}

	// 2. --token-file overrides cached login.
	tokFile := filepath.Join(t.TempDir(), "sa.jwt")
	_ = os.WriteFile(tokFile, []byte("file-jwt\n"), 0o600)
	cpFlags.tokenFile = tokFile
	c, err = cpFlags.resolveClient(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if c.AdminToken != "file-jwt" {
		t.Fatalf("expected token-file, got %q", c.AdminToken)
	}

	// 2b. Combining --token and --token-file is rejected.
	cpFlags.token = "explicit-token"
	if _, err := cpFlags.resolveClient(context.Background()); err == nil || !strings.Contains(err.Error(), "cannot combine") {
		t.Fatalf("expected mutual exclusion error, got %v", err)
	}
	cpFlags.tokenFile = ""

	// 3. --token overrides cached login.
	c, err = cpFlags.resolveClient(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if c.AdminToken != "explicit-token" {
		t.Fatalf("expected explicit token, got %q", c.AdminToken)
	}
	cpFlags.token = ""

	// 4. GitLab CI OIDC token is picked up when no cached login exists.
	cpFlags.url = "https://cp.ci.example.com"
	t.Setenv("PLAT5_OIDC_TOKEN", "gitlab-oidc-jwt")
	c, err = cpFlags.resolveClient(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if c.AdminToken != "gitlab-oidc-jwt" {
		t.Fatalf("expected gitlab oidc token, got %q", c.AdminToken)
	}
}

func TestControlPlaneFlagPrecedenceOverEnv(t *testing.T) {
	clearAuthEnv(t)
	t.Chdir(t.TempDir())

	t.Setenv("PLAT5_TOKEN", "env-tok")
	tokFile := filepath.Join(t.TempDir(), "flag.jwt")
	if err := os.WriteFile(tokFile, []byte("flag-file-tok\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Explicit --token-file MUST win over PLAT5_TOKEN env var.
	cpFlags := controlPlaneFlags{
		url:       "https://cp.prod.example.com",
		tokenFile: tokFile,
	}
	c, err := cpFlags.resolveClient(context.Background())
	if err != nil {
		t.Fatalf("--token-file with PLAT5_TOKEN set: %v", err)
	}
	if c.AdminToken != "flag-file-tok" {
		t.Fatalf("expected --token-file to beat PLAT5_TOKEN, got %q", c.AdminToken)
	}

	// Explicit --token-cmd MUST win over PLAT5_TOKEN and PLAT5_TOKEN_FILE env vars.
	t.Setenv("PLAT5_TOKEN_FILE", tokFile)
	cpFlags = controlPlaneFlags{
		url:      "https://cp.prod.example.com",
		tokenCmd: "printf flag-cmd-tok",
	}
	c, err = cpFlags.resolveClient(context.Background())
	if err != nil {
		t.Fatalf("--token-cmd with PLAT5_TOKEN/PLAT5_TOKEN_FILE set: %v", err)
	}
	if c.AdminToken != "flag-cmd-tok" {
		t.Fatalf("expected --token-cmd to beat env vars, got %q", c.AdminToken)
	}

	// Explicit --token MUST win over PLAT5_TOKEN env var.
	cpFlags = controlPlaneFlags{
		url:   "https://cp.prod.example.com",
		token: "flag-direct-tok",
	}
	c, err = cpFlags.resolveClient(context.Background())
	if err != nil {
		t.Fatalf("--token with PLAT5_TOKEN set: %v", err)
	}
	if c.AdminToken != "flag-direct-tok" {
		t.Fatalf("expected --token to beat PLAT5_TOKEN, got %q", c.AdminToken)
	}

	// Failing explicit --token-file MUST fail closed instead of falling back to PLAT5_TOKEN.
	cpFlags = controlPlaneFlags{
		url:       "https://cp.prod.example.com",
		tokenFile: filepath.Join(t.TempDir(), "does-not-exist.jwt"),
	}
	if _, err := cpFlags.resolveClient(context.Background()); err == nil {
		t.Fatal("expected missing --token-file to error instead of falling back to PLAT5_TOKEN")
	}

	// Without explicit CLI flags, env precedence PLAT5_TOKEN > PLAT5_TOKEN_FILE > PLAT5_TOKEN_CMD applies.
	cpFlags = controlPlaneFlags{url: "https://cp.prod.example.com"}
	c, err = cpFlags.resolveClient(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if c.AdminToken != "env-tok" {
		t.Fatalf("expected PLAT5_TOKEN when no CLI token flags given, got %q", c.AdminToken)
	}
	t.Setenv("PLAT5_TOKEN", "")
	c, err = cpFlags.resolveClient(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if c.AdminToken != "flag-file-tok" {
		t.Fatalf("expected PLAT5_TOKEN_FILE when PLAT5_TOKEN unset, got %q", c.AdminToken)
	}
}

// Remote control planes must fail closed when no explicit/OIDC credential exists,
// and must never leak local admin_token or dev-admin-token (C4-3).
func TestConfigClientRemoteFailClosed(t *testing.T) {
	clearAuthEnv(t)
	proj := t.TempDir()
	yml := "versions: {plat5: v0.23.0, auth: v0.7.0}\nmodules: {operator: false}\nadmin_token: local-secret-tok\n"
	if err := os.WriteFile(filepath.Join(proj, "plat5.local.yml"), []byte(yml), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(proj)

	// Remote URL with no credentials fails closed.
	cpFlags := controlPlaneFlags{url: "https://cp.staging.example.com"}
	if _, err := cpFlags.resolveClient(context.Background()); err == nil || !strings.Contains(err.Error(), "no credentials for remote control plane") {
		t.Fatalf("expected remote fail-closed error, got %v", err)
	}

	// Corrupt credentials.json fails closed instead of silently ignoring.
	store, err := auth.DefaultStore()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(store.Path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(store.Path, []byte("{corrupt json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := cpFlags.resolveClient(context.Background()); err == nil || !strings.Contains(err.Error(), "corrupt credentials") {
		t.Fatalf("expected corrupt credentials error, got %v", err)
	}
}

func TestValidateAuthAndIDPConfigOffline(t *testing.T) {
	dir := t.TempDir()
	validPath := filepath.Join(dir, "control-plane-auth.yml")
	validYAML := `issuers:
  - name: github-actions
    issuer: https://token.actions.githubusercontent.com
    audiences: [https://cp.prod.example.com]
    rules:
      - access: read
        claims:
          repository: ["acme/*"]
      - access: apply
        claims:
          repository: [acme/platform]
          ref: [refs/heads/main]
`
	_ = os.WriteFile(validPath, []byte(validYAML), 0o644)

	cmd := newValidateCmd()
	cmd.SetArgs([]string{"--auth-config", validPath})
	out := captureStdout(t, func() {
		if err := cmd.Execute(); err != nil {
			t.Fatal(err)
		}
	})
	if !strings.Contains(out, "is valid: 1 issuers.") {
		t.Fatalf("unexpected output: %q", out)
	}

	// Rejects wildcard audience and bare "*" claim pattern.
	badPath := filepath.Join(dir, "bad-auth.yml")
	badYAML := `issuers:
  - name: gh
    issuer: https://token.actions.githubusercontent.com
    audiences: ["*"]
    rules:
      - access: apply
        claims:
          repository: ["*"]
`
	_ = os.WriteFile(badPath, []byte(badYAML), 0o644)
	badCmd := newValidateCmd()
	badCmd.SetArgs([]string{"--auth-config", badPath})
	var err error
	_ = captureStderr(t, func() { err = badCmd.Execute() })
	if err == nil {
		t.Fatal("expected bad auth config to fail validation")
	}

	// IDP config validation.
	idpPath := filepath.Join(dir, "idp.yml")
	idpYAML := `issuers:
  - name: okta
    issuer: https://acme.okta.com/oauth2/default
    audiences: [api://plat5]
`
	_ = os.WriteFile(idpPath, []byte(idpYAML), 0o644)
	idpCmd := newValidateCmd()
	idpCmd.SetArgs([]string{"--idp-config", idpPath})
	out = captureStdout(t, func() {
		if err := idpCmd.Execute(); err != nil {
			t.Fatal(err)
		}
	})
	if !strings.Contains(out, "is valid: 1 issuers.") {
		t.Fatalf("unexpected idp output: %q", out)
	}
}

func TestWhoAmIAndApplyChangeHeaders(t *testing.T) {
	clearAuthEnv(t)
	t.Setenv("GITHUB_SHA", "deadbeef1234")
	var gotReason, gotRef string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/auth/whoami":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"actor": map[string]any{
					"type":        "jwt",
					"issuer":      "https://idp.example.com",
					"issuer_name": "okta",
					"subject":     "alice@example.com",
				},
				"access": "apply",
			})
		case "/apply":
			gotReason = r.Header.Get("X-Plat5-Change-Reason")
			gotRef = r.Header.Get("X-Plat5-Change-Ref")
			_ = json.NewEncoder(w).Encode(map[string]any{"revision": 9, "summary": map[string]any{}})
		case "/status":
			_ = json.NewEncoder(w).Encode(map[string]any{"revision": 9, "gateway": []any{}})
		}
	}))
	defer srv.Close()

	whoCmd := newWhoAmICmd()
	whoCmd.SetArgs([]string{"--control-plane-url", srv.URL, "--token", "tok"})
	out := captureStdout(t, func() {
		if err := whoCmd.Execute(); err != nil {
			t.Fatal(err)
		}
	})
	if !strings.Contains(out, "alice@example.com") || !strings.Contains(out, "Access:        apply") {
		t.Fatalf("unexpected whoami output: %q", out)
	}

	planPath := filepath.Join(t.TempDir(), "saved.plan")
	env := savedPlanEnvelope{
		Schema:   savedPlanSchema,
		Revision: 8,
		Expect:   map[string]any{"revision": 8},
		Config:   map[string]any{"kinds": map[string]any{}},
	}
	raw, _ := json.Marshal(env)
	_ = os.WriteFile(planPath, raw, 0o644)

	applyCmd := newApplyCmd()
	applyCmd.SetArgs([]string{"--control-plane-url", srv.URL, "--token", "tok", "--reason", "INC-42 rollback", planPath})
	_ = captureStdout(t, func() {
		if err := applyCmd.Execute(); err != nil {
			t.Fatal(err)
		}
	})
	if gotReason != "INC-42 rollback" || gotRef != "deadbeef1234" {
		t.Fatalf("expected headers reason/ref, got %q / %q", gotReason, gotRef)
	}
}

func TestDoctorIgnoresRemoteEnvURLAndNotReadyHint(t *testing.T) {
	clearAuthEnv(t)
	t.Chdir(t.TempDir())
	t.Setenv("PLAT5_CONTROL_PLANE_URL", "https://cp.prod.example.com")

	cfg := config.Resolved{
		ControlPlaneURL: "http://localhost:5402/",
		AdminToken:      "local-admin-tok",
	}

	// 1. Not running and no explicit --control-plane-url: do NOT probe remote env URL.
	cp, probe, err := resolveDoctorControlPlane(context.Background(), cfg, &controlPlaneFlags{}, false)
	if probe || err != nil || cp != nil {
		t.Fatalf("expected no probe when not running and no flag, got cp=%+v probe=%v err=%v", cp, probe, err)
	}

	// 2. Running with no explicit --control-plane-url (or whitespace-only): probe local cfg directly,
	// ignoring remote PLAT5_CONTROL_PLANE_URL in the shell.
	cp, probe, err = resolveDoctorControlPlane(context.Background(), cfg, &controlPlaneFlags{url: "   "}, true)
	if err != nil || !probe || cp == nil {
		t.Fatalf("expected local probe when running, got cp=%+v probe=%v err=%v", cp, probe, err)
	}
	if cp.BaseURL != "http://localhost:5402" || cp.AdminToken != "local-admin-tok" {
		t.Fatalf("doctor hijacked by remote env URL: base=%q tok=%q", cp.BaseURL, cp.AdminToken)
	}

	// 3. Explicit --control-plane-url uses resolveClient (fail-closed without remote creds).
	_, probe, err = resolveDoctorControlPlane(context.Background(), cfg, &controlPlaneFlags{url: "https://cp.prod.example.com"}, false)
	if !probe || err == nil || !strings.Contains(err.Error(), "no credentials for remote control plane") {
		t.Fatalf("expected explicit remote --control-plane-url to enforce remote auth, got probe=%v err=%v", probe, err)
	}
	cp, probe, err = resolveDoctorControlPlane(context.Background(), cfg, &controlPlaneFlags{
		url:   "  https://cp.prod.example.com/  ",
		token: "prod-tok",
	}, false)
	if err != nil || !probe || cp == nil || cp.BaseURL != "https://cp.prod.example.com" || cp.AdminToken != "prod-tok" {
		t.Fatalf("explicit remote doctor client = (%+v, %v, %v)", cp, probe, err)
	}

	// 4. Not-ready hint includes `plat5 logs control-plane` only for loopback URLs.
	if err := doctorControlPlaneNotReadyErr("http://localhost:5402"); !strings.Contains(err.Error(), "plat5 logs control-plane") {
		t.Fatalf("loopback error missing logs hint: %v", err)
	}
	if err := doctorControlPlaneNotReadyErr("https://cp.prod.example.com"); strings.Contains(err.Error(), "plat5 logs control-plane") {
		t.Fatalf("remote error should omit local logs hint: %v", err)
	}
}

func TestControlPlaneFlagsTrimURLWhitespace(t *testing.T) {
	clearAuthEnv(t)
	t.Chdir(t.TempDir())

	t.Setenv("PLAT5_CONTROL_PLANE_URL", "   ")
	cpFlags := controlPlaneFlags{}
	u, err := cpFlags.resolveURL()
	if err != nil || u != defaultControlPlaneURL {
		t.Fatalf("whitespace-only env URL should fall back to default, got %q %v", u, err)
	}

	t.Setenv("PLAT5_CONTROL_PLANE_URL", "  https://cp.trimmed.example.com/  ")
	u, err = cpFlags.resolveURL()
	if err != nil || u != "https://cp.trimmed.example.com" {
		t.Fatalf("expected trimmed env URL, got %q %v", u, err)
	}
	cpFlags.token = "tok"
	c, err := cpFlags.resolveClient(context.Background())
	if err != nil || c.BaseURL != "https://cp.trimmed.example.com" {
		t.Fatalf("resolveClient did not trim env URL: %+v %v", c, err)
	}

	cpFlags.url = "  https://cp.flag.example.com/  "
	c, err = cpFlags.resolveClient(context.Background())
	if err != nil || c.BaseURL != "https://cp.flag.example.com" {
		t.Fatalf("resolveClient did not trim flag URL: %+v %v", c, err)
	}
}
