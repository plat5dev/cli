package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/huh"
	"github.com/plat5dev/cli/internal/controlplane"
	"github.com/spf13/cobra"
)

// The control plane's plan fixtures: real dry-run answers.
func fixturePlan(t *testing.T, name string) *controlplane.Plan {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(planFixtures, name, "plan.json"))
	if os.IsNotExist(err) {
		t.Skip("no plat5 checkout beside the CLI")
	}
	if err != nil {
		t.Fatal(err)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var p controlplane.Plan
	if err := dec.Decode(&p); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return &p
}

var planFixtures = filepath.Join("..", "..", "..", "plat5", "services", "control-plane", "fixtures", "plans")

// Every fixture plan decodes with no unknown field, and its summary counts its
// lines: a blocked line only as blocked.
func TestFixturePlansDecode(t *testing.T) {
	entries, err := os.ReadDir(planFixtures)
	if os.IsNotExist(err) {
		t.Skip("no plat5 checkout beside the CLI")
	}
	n := 0
	for _, e := range entries {
		if _, err := os.Stat(filepath.Join(planFixtures, e.Name(), "plan.json")); err != nil {
			continue
		}
		n++
		p := fixturePlan(t, e.Name())
		var got controlplane.Summary
		for _, c := range p.Changes {
			switch {
			case c.Blocked != nil:
				got.Blocked++
			case c.Op == "add":
				got.Add++
			case c.Op == "change":
				got.Change++
			case c.Op == "remove":
				got.Remove++
			}
		}
		if got != p.Summary {
			t.Errorf("%s: summary %+v, lines count %+v", e.Name(), p.Summary, got)
		}
	}
	if n == 0 {
		t.Fatal("no plan fixtures")
	}
}

func TestPrintPlan(t *testing.T) {
	for name, wants := range map[string][]string{
		"remove-kind-blocked": {
			"Plan against revision 7:\n\n  - kind folder\n",
			"BLOCKED (kind_not_empty): 5 nodes in the way",
			"~ role admin",
			"~ service e10s",
			"Plan: 0 to add, 2 to change, 0 to remove. 1 blocked:",
		},
		"parent-change-blocked": {
			"~ kind environment",
			"BLOCKED (kind_not_empty): 1 node in the way",
		},
		"settings-and-cors": {
			"~ setting deletion_grace: \"30d\" → \"7d\"",
			"+ rate_limit evals-org",
			"Plan: 1 to add, 4 to change, 0 to remove.",
		},
		"services": {
			"- service billing",
			"~ service e10s",
			"Plan: 1 to add, 1 to change, 1 to remove.",
		},
		"no-change": {"No changes. The deployment at revision"},
	} {
		t.Run(name, func(t *testing.T) {
			var b bytes.Buffer
			printPlan(&b, fixturePlan(t, name))
			out := b.String()
			for _, want := range wants {
				if !strings.Contains(out, want) {
					t.Errorf("want %q in:\n%s", want, out)
				}
			}
			for _, line := range strings.Split(out, "\n") {
				for _, unset := range []string{": null", `: ""`, ": []", ": {}"} {
					if strings.HasSuffix(line, unset) {
						t.Errorf("unset field printed: %q", line)
					}
				}
			}
			if name != "remove-kind-blocked" && name != "parent-change-blocked" && strings.Contains(out, "blocked") {
				t.Errorf("no blocked line, yet:\n%s", out)
			}
		})
	}
}

func TestConfirmedTakesOnlyYes(t *testing.T) {
	for in, want := range map[string]bool{"yes\n": true, " yes \n": true, "y\n": false, "Yes\n": false, "": false} {
		if got := confirmed(strings.NewReader(in), &bytes.Buffer{}); got != want {
			t.Errorf("%q: got %v", in, got)
		}
	}
}

func TestExitCode(t *testing.T) {
	if got := ExitCode(nil); got != 0 {
		t.Fatalf("nil: %d", got)
	}
	if got := ExitCode(exitError{code: 2, silent: true}); got != 2 {
		t.Fatalf("exit 2: %d", got)
	}
	if got := ExitCode(context.Canceled); got != 130 {
		t.Fatalf("canceled: %d", got)
	}
	if got := ExitCode(huh.ErrUserAborted); got != 130 {
		t.Fatalf("aborted: %d", got)
	}
	if got := ExitCode(errors.New("boom")); got != 1 {
		t.Fatalf("generic: %d", got)
	}
}

func statusServer(t *testing.T, reports ...controlplane.Status) *controlplane.Client {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/status" {
			w.WriteHeader(404)
			return
		}
		i := min(calls, len(reports)-1)
		calls++
		st := reports[i]
		st.Revision = 42
		_ = json.NewEncoder(w).Encode(st)
	}))
	t.Cleanup(srv.Close)
	return controlplane.New(srv.URL, "t")
}

func TestReportGateway(t *testing.T) {
	wait, poll := gatewayWait, gatewayPoll
	gatewayWait, gatewayPoll = 200*time.Millisecond, 10*time.Millisecond
	t.Cleanup(func() { gatewayWait, gatewayPoll = wait, poll })

	on := func(id string, rev int64) controlplane.GatewayReplica {
		return controlplane.GatewayReplica{Replica: id, Loaded: rev}
	}
	refusedGW := controlplane.GatewayReplica{Replica: "gw-2", Loaded: 41,
		Refused: &controlplane.Refusal{Revision: 42, Reason: "route /orgs/{organization}/files: bad"}}
	refusedID := controlplane.GatewayReplica{Replica: "id-1", Loaded: 41,
		Refused: &controlplane.Refusal{Revision: 42, Reason: "authorizer enabled but AUTHORIZER_URL is unset"}}
	for name, tc := range map[string]struct {
		reports []controlplane.Status
		out     []string
		err     string
	}{
		"waits for both gateway and identity replicas": {
			reports: []controlplane.Status{
				{Gateway: []controlplane.GatewayReplica{on("gw-1", 41), on("gw-2", 41)}, Identity: []controlplane.GatewayReplica{on("id-1", 41)}},
				{Gateway: []controlplane.GatewayReplica{on("gw-1", 42), on("gw-2", 42)}, Identity: []controlplane.GatewayReplica{on("id-1", 41)}},
				{Gateway: []controlplane.GatewayReplica{on("gw-1", 42), on("gw-2", 42)}, Identity: []controlplane.GatewayReplica{on("id-1", 42)}},
			},
			out: []string{
				"gateway: 2/2 replicas on revision 42\n",
				"identity: 1/1 replicas on revision 42\n",
			},
		},
		"a gateway refusal": {
			reports: []controlplane.Status{{Gateway: []controlplane.GatewayReplica{on("gw-1", 42), refusedGW}, Identity: []controlplane.GatewayReplica{on("id-1", 42)}}},
			out:     []string{"gateway: 1/2 replicas on revision 42\n", "  gw-2 refused revision 42: route /orgs/{organization}/files: bad\n"},
			err:     "1 of 2 gateway replicas refused it",
		},
		"an identity refusal": {
			reports: []controlplane.Status{{Gateway: []controlplane.GatewayReplica{on("gw-1", 42)}, Identity: []controlplane.GatewayReplica{refusedID}}},
			out:     []string{"identity: 0/1 replicas on revision 42\n", "  id-1 refused revision 42: authorizer enabled but AUTHORIZER_URL is unset\n"},
			err:     "1 of 1 identity replicas refused it",
		},
		"a replica still behind": {
			reports: []controlplane.Status{{Gateway: []controlplane.GatewayReplica{on("gw-1", 42), on("gw-2", 41)}, Identity: []controlplane.GatewayReplica{on("id-1", 42)}}},
			out:     []string{"gateway: 1/2 replicas on revision 42\n", "  gw-2 is still on revision 41\n"},
		},
		"no replicas": {
			reports: []controlplane.Status{{}},
			out:     []string{"gateway: no replica has reported in the last minute\n", "identity: no replica has reported in the last minute\n"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			var b bytes.Buffer
			err := reportGateway(context.Background(), statusServer(t, tc.reports...), 42, &b, "")
			if tc.err == "" && err != nil || tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)) {
				t.Fatalf("want error %q, got %v", tc.err, err)
			}
			for _, want := range tc.out {
				if !strings.Contains(b.String(), want) {
					t.Errorf("want %q in:\n%s", want, b.String())
				}
			}
		})
	}
}

func TestNormalizeArgsScopedToPlanBeforeDoubleDash(t *testing.T) {
	got := normalizeArgs([]string{"plan", "-out", "p.json", "-out=q.json", "--detailed-exitcode"})
	want := []string{"plan", "--out", "p.json", "--out=q.json", "--detailed-exitcode"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("plan: got %v want %v", got, want)
	}

	// Non-plan commands are untouched.
	logsArgs := []string{"logs", "-out", "svc"}
	if got := normalizeArgs(logsArgs); !reflect.DeepEqual(got, logsArgs) {
		t.Fatalf("logs should not rewrite -out: got %v", got)
	}

	// Arguments after -- on plan are untouched.
	afterDash := []string{"plan", "--", "-out", "file"}
	if got := normalizeArgs(afterDash); !reflect.DeepEqual(got, afterDash) {
		t.Fatalf("after -- should not rewrite -out: got %v", got)
	}
}

// Saved plans use typed plat5-plan/v1 envelopes, refuse blocked plans, and are
// detected by content regardless of file extension (C4-5).
func TestSavedPlanEnvelopeAndBlockedRefusal(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "plan.out")
	flat := map[string]any{"kinds": map[string]any{}}

	// Blocked plan is refused by writeSavedPlan.
	blocked := &controlplane.Plan{Revision: 41, Summary: controlplane.Summary{Blocked: 1}}
	if err := writeSavedPlan(path, flat, blocked); err == nil || !strings.Contains(err.Error(), "blocked") {
		t.Fatalf("expected blocked refusal, got %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("blocked plan should not have created %s", path)
	}

	// Valid plan writes typed envelope and is detected by content even without .json ext.
	if err := writeSavedPlan(path, flat, &controlplane.Plan{Revision: 41}); err != nil {
		t.Fatal(err)
	}
	env, isPlan, err := readSavedPlan(path)
	if err != nil || !isPlan {
		t.Fatalf("readSavedPlan: isPlan=%v err=%v", isPlan, err)
	}
	if env.Schema != savedPlanSchema || env.Revision != 41 {
		t.Fatalf("unexpected envelope: %+v", env)
	}

	// Raw untyped .json file is rejected with regeneration guidance.
	legacy := filepath.Join(dir, "legacy.json")
	_ = os.WriteFile(legacy, []byte(`{"kinds":{},"expect":{"revision":1}}`), 0o644)
	if _, _, err := readSavedPlan(legacy); err == nil || !strings.Contains(err.Error(), savedPlanSchema) {
		t.Fatalf("expected untyped json rejection, got %v", err)
	}
}

func TestExplainNamesTheFile(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = w.Write([]byte(`{"error":{"code":"VALIDATION_ERROR","message":"x","details":{"fields":[
			{"path":"services.e10s.scopes.team","message":"\"team\" is not a kind, user or public"},
			{"path":"creator_role","message":"\"x\" is not a role"}]}}}`))
	}))
	defer srv.Close()
	dir := t.TempDir()
	plat5 := `tenancy:
  kinds: { organization: { path: "/orgs/{organization}", list_permission: organization:read } }
  roles: { admin: { permissions: ["*"], bindable_at: [organization] } }
  creator_role: admin
rate_limits: { standard: { requests: 60, window: 60s } }
defaults: { rate_limit: [standard] }
services: [services/e10s.yml]
`
	e10s := "e10s:\n  url: http://e10s:3000\n  scopes:\n    public:\n      routes:\n        - { path: /h, methods: [GET] }\n"
	_ = os.MkdirAll(filepath.Join(dir, "services"), 0o755)
	_ = os.WriteFile(filepath.Join(dir, "plat5.yml"), []byte(plat5), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "services/e10s.yml"), []byte(e10s), 0o644)

	cfg, err := loadValid(filepath.Join(dir, "plat5.yml"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = controlplane.New(srv.URL, "t").DryRun(cfg.Flat)
	stderr := captureStderr(t, func() { err = explain(cfg, err) })
	if err == nil || !strings.Contains(err.Error(), "VALIDATION_ERROR") {
		t.Fatalf("got %v", err)
	}
	for _, want := range []string{
		"services/e10s.yml: services.e10s.scopes.team:",
		"plat5.yml: creator_role:",
	} {
		if !strings.Contains(stderr, want) {
			t.Errorf("want %q in:\n%s", want, stderr)
		}
	}
}

func TestConfigPullWritesServiceFilesAndFetchesBeforeMkdir(t *testing.T) {
	clearAuthEnv(t)
	flat := map[string]any{
		"tenancy": map[string]any{
			"kinds":        map[string]any{"organization": map[string]any{"path": "/orgs/{organization}", "list_permission": "organization:read"}},
			"roles":        map[string]any{"admin": map[string]any{"permissions": []any{"*"}, "bindable_at": []any{"organization"}}},
			"creator_role": "admin",
		},
		"rate_limits": map[string]any{"standard": map[string]any{"requests": 60, "window": "60s"}},
		"defaults":    map[string]any{"rate_limit": []any{"standard"}},
		"services": map[string]any{
			"identity": map[string]any{"url": "http://identity:3000", "scopes": map[string]any{"user": map[string]any{"routes": []any{
				map[string]any{"path": "/user", "upstream": "/users/{user.id}", "methods": []any{"GET"}},
			}}}},
			"audit": map[string]any{"url": "http://audit:3002", "scopes": map[string]any{"user": map[string]any{"routes": []any{
				map[string]any{"path": "/user/audit-events", "upstream": "/users/{user.id}/audit-events", "methods": []any{"GET"}},
			}}}},
		},
	}
	failReq := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failReq {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"code":"UNAUTHORIZED","message":"nope"}}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"revision": 3, "created_at": "now", "config": flat})
	}))
	defer srv.Close()

	// --revision 0 is rejected.
	revCmd := newConfigPullCmd()
	revCmd.SetArgs([]string{"--control-plane-url", srv.URL, "--revision", "0"})
	if err := revCmd.Execute(); err == nil || !strings.Contains(err.Error(), "--revision must be >= 1") {
		t.Fatalf("expected --revision >= 1 error, got %v", err)
	}

	// Failed GetRevision must NOT create the target directory.
	failReq = true
	notCreated := filepath.Join(t.TempDir(), "should-not-exist")
	failCmd := newConfigPullCmd()
	failCmd.SetArgs([]string{"--control-plane-url", srv.URL, notCreated})
	if err := failCmd.Execute(); err == nil {
		t.Fatal("expected error on 401")
	}
	if _, err := os.Stat(notCreated); !os.IsNotExist(err) {
		t.Fatalf("config pull created %s despite GetRevision failure", notCreated)
	}
	failReq = false

	// Normal pull writes plat5.yml and service files.
	dir := filepath.Join(t.TempDir(), "pulled")
	pullCmd := newConfigPullCmd()
	pullCmd.SetArgs([]string{"--control-plane-url", srv.URL, dir})
	captureStdout(t, func() {
		if err := pullCmd.Execute(); err != nil {
			t.Fatal(err)
		}
	})
	cfg, err := loadValid(filepath.Join(dir, "plat5.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Files["identity"] != "services/identity.yml" || cfg.Files["audit"] != "services/audit.yml" {
		t.Fatalf("files: %v", cfg.Files)
	}
	if !reflect.DeepEqual(cfg.Flat, flat) {
		t.Fatalf("pulled %v", cfg.Flat)
	}

	// Refuses when plat5.yml already exists.
	dupCmd := newConfigPullCmd()
	dupCmd.SetArgs([]string{"--control-plane-url", srv.URL, dir})
	if err := dupCmd.Execute(); err == nil || !strings.Contains(err.Error(), "plat5.yml") {
		t.Fatalf("want refusal naming plat5.yml, got %v", err)
	}
}

func TestExplainWithoutConfigPrintsFieldErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = w.Write([]byte(`{"error":{"code":"VALIDATION_ERROR","message":"x","details":{"fields":[
			{"path":"services.e10s.scopes.team","message":"\"team\" is not a kind, user or public"},
			{"path":"creator_role","message":"\"x\" is not a role"}]}}}`))
	}))
	defer srv.Close()

	_, err := controlplane.New(srv.URL, "t").ApplyConfig(map[string]any{})
	stderr := captureStderr(t, func() { err = explain(nil, err) })
	if err == nil || !strings.Contains(err.Error(), "VALIDATION_ERROR") {
		t.Fatalf("got %v", err)
	}
	for _, want := range []string{
		`  services.e10s.scopes.team: "team" is not a kind, user or public`,
		`  creator_role: "x" is not a role`,
	} {
		if !strings.Contains(stderr, want) {
			t.Errorf("want %q in:\n%s", want, stderr)
		}
	}
}

func TestConfigClientResolutionLoopbackAndExplicit(t *testing.T) {
	clearAuthEnv(t)

	// No plat5.local.yml: loopback defaults.
	t.Chdir(t.TempDir())
	c, err := (&controlPlaneFlags{}).resolveClient(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if c.BaseURL != defaultControlPlaneURL || c.AdminToken != "dev-admin-token" {
		t.Fatalf("defaults: %s %s", c.BaseURL, c.AdminToken)
	}

	// Project with custom control_plane port and admin_token.
	proj := t.TempDir()
	yml := "versions: {plat5: v0.23.0, auth: v0.7.0}\nmodules: {operator: false}\nports: {control_plane: 6402}\nadmin_token: custom-tok\n"
	if err := os.WriteFile(filepath.Join(proj, "plat5.local.yml"), []byte(yml), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(proj)
	c, err = (&controlPlaneFlags{}).resolveClient(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if c.BaseURL != "http://localhost:6402" || c.AdminToken != "custom-tok" {
		t.Fatalf("from plat5.local.yml: %s %s", c.BaseURL, c.AdminToken)
	}

	// Explicit loopback override still uses local admin_token.
	c, err = (&controlPlaneFlags{url: "http://127.0.0.1:6402/"}).resolveClient(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if c.BaseURL != "http://127.0.0.1:6402" || c.AdminToken != "custom-tok" {
		t.Fatalf("loopback override: %s %s", c.BaseURL, c.AdminToken)
	}

	// Invalid plat5.local.yml does not break remote runs with explicit URL + token.
	broken := t.TempDir()
	if err := os.WriteFile(filepath.Join(broken, "plat5.local.yml"), []byte("unknown_bogus_key: true\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(broken)
	c, err = (&controlPlaneFlags{url: "https://cp.prod.example.com", token: "prod-tok"}).resolveClient(context.Background())
	if err != nil {
		t.Fatalf("explicit flags should ignore invalid plat5.local.yml: %v", err)
	}
	if c.BaseURL != "https://cp.prod.example.com" || c.AdminToken != "prod-tok" {
		t.Fatalf("explicit: %s %s", c.BaseURL, c.AdminToken)
	}

	// Invalid plat5.local.yml surfaces an error when local config is consulted.
	if _, err := (&controlPlaneFlags{}).resolveClient(context.Background()); err == nil {
		t.Fatal("expected error from invalid plat5.local.yml")
	}
}

func TestFileFlagWalkUpAndMutualExclusion(t *testing.T) {
	// Mutual exclusion.
	ff := fileFlags{files: []string{"plat5.yml"}}
	if _, err := ff.resolvePaths([]string{"other.yml"}, true); err == nil || !strings.Contains(err.Error(), "cannot combine -f") {
		t.Fatalf("want mutual exclusion error, got %v", err)
	}

	applyCmd := newApplyCmd()
	applyCmd.SetArgs([]string{"-f", "plat5.yml", "plan.json"})
	if err := applyCmd.Execute(); err == nil || !strings.Contains(err.Error(), "cannot combine -f") {
		t.Fatalf("apply -f + plan.json: got %v", err)
	}

	// End-to-end validate with repeatable -f flags and walk-up from subdir.
	dir := t.TempDir()
	plat5 := `tenancy:
  kinds: { organization: { path: "/orgs/{organization}", list_permission: organization:read } }
  roles: { admin: { permissions: ["*"], bindable_at: [organization] } }
  creator_role: admin
rate_limits: { standard: { requests: 60, window: 60s } }
defaults: { rate_limit: [standard] }
services: [services/e10s.yml]
`
	e10s := "e10s:\n  url: http://e10s:3000\n  scopes:\n    public:\n      routes:\n        - { path: /health, methods: [GET] }\n"
	prod := "rate_limits:\n  standard: { requests: 120, window: 60s }\nservices:\n  e10s:\n    url: http://e10s.prod.internal:3000\n"
	subDir := filepath.Join(dir, "services", "nested")
	_ = os.MkdirAll(subDir, 0o755)
	_ = os.WriteFile(filepath.Join(dir, "plat5.yml"), []byte(plat5), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "plat5.prod.yml"), []byte(prod), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "services/e10s.yml"), []byte(e10s), 0o644)

	valCmd := newValidateCmd()
	valCmd.SetArgs([]string{"-f", filepath.Join(dir, "plat5.yml"), "-f", filepath.Join(dir, "plat5.prod.yml")})
	out := captureStdout(t, func() {
		if err := valCmd.Execute(); err != nil {
			t.Fatal(err)
		}
	})
	if !strings.Contains(out, "plat5.yml + ") || !strings.Contains(out, "is valid: 1 services.") {
		t.Errorf("validate output: %q", out)
	}

	// Read-only validate walks up from subdir to find ../plat5.yml; mutating apply does NOT (D-4).
	t.Chdir(subDir)
	walkCmd := newValidateCmd()
	walkCmd.SetArgs(nil)
	out = captureStdout(t, func() {
		if err := walkCmd.Execute(); err != nil {
			t.Fatalf("validate walk-up failed: %v", err)
		}
	})
	if !strings.Contains(out, "is valid: 1 services.") {
		t.Errorf("walk-up validate output: %q", out)
	}
	cwdOnly, err := (&fileFlags{}).resolvePaths(nil, false)
	if err != nil || len(cwdOnly) != 1 || cwdOnly[0] != defaultConfigFile {
		t.Fatalf("apply resolvePaths should stay CWD-explicit, got %v err=%v", cwdOnly, err)
	}

	// All 4 config commands expose -f / --file.
	for _, c := range []*cobra.Command{newValidateCmd(), newPlanCmd(), newApplyCmd(), newRoutesListCmd()} {
		f := c.Flags().Lookup("file")
		if f == nil || f.Shorthand != "f" {
			t.Errorf("%s missing -f/--file flag", c.CommandPath())
		}
	}
}

func captureStderr(t *testing.T, f func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stderr
	os.Stderr = w
	f()
	os.Stderr = old
	_ = w.Close()
	var b bytes.Buffer
	_, _ = b.ReadFrom(r)
	return b.String()
}
