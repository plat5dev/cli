package cmd

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/plat5dev/cli/internal/config"
	"github.com/plat5dev/cli/internal/stack"
	"github.com/plat5dev/cli/internal/state"
)

func summaryStack(t *testing.T, exclude ...string) *stack.Stack {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	f, err := config.Parse([]byte(`project_id: demo
versions: {plat5: v0.9.0, auth: v0.2.2, operator: v0.5.0}
app: {compose: ./docker-compose.yml, web: "http://localhost:3001"}
operator:
  config: ./operator.yml
  console: {compose: ./operator-console/docker-compose.yml, web: "http://localhost:5412"}
`))
	if err != nil {
		t.Fatal(err)
	}
	r, err := config.Resolve(f, filepath.Join(t.TempDir(), config.FileName), config.Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	s, err := stack.New(r, exclude)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// The summary leads with the consoles and their logins, then Plat5's links in
// one block, then the dev person's key: no curl recipes, no dev nodes.
func TestSummary(t *testing.T) {
	st := state.State{AppCompose: "/x/docker-compose.yml", Dev: &state.Dev{
		Email: config.DevEmail, Key: "plat5-uk-1-abc",
		Nodes: []state.DevNode{{Kind: "organization", ID: "0193-org", Slug: "dev", Path: "/orgs/dev"}},
	}}
	out := captureStdout(t, func() { printSummary(summaryStack(t), st) })
	want := `demo is running.

  Web app           http://localhost:3001  dev@example.com / password
  Operator console  http://localhost:5412  operator@example.com / password

Plat5
  Gateway           http://localhost:5400
  Auth              http://localhost:5401  sign-up codes: plat5 logs auth | grep code
  Control plane     http://localhost:5402  admin token dev-admin-token
  Operator gateway  http://localhost:5410  config: operator.yml
  Operator IdP      http://localhost:5411
  Grafana           http://localhost:5403  Plat5 folder: Service Health, Auth, Debug

Dev person  dev@example.com
  Personal key      plat5-uk-1-abc         acts as them in every tree

`
	if out != want {
		t.Errorf("summary:\n%s\nwant:\n%s", out, want)
	}

	out = captureStdout(t, func() { printSummary(summaryStack(t, "operator"), st) })
	if strings.Contains(out, "5410") || strings.Contains(out, "5412") {
		t.Errorf("-x operator: the summary names the operator plane:\n%s", out)
	}

	// Without the apps running, there's no console to lead with, nor to open.
	out = captureStdout(t, func() { printSummary(summaryStack(t), state.State{}) })
	if !strings.HasPrefix(out, "demo is running.\n\nPlat5\n") {
		t.Errorf("no apps:\n%s", out)
	}
	if out := captureStdout(t, func() { printOpen(summaryStack(t), state.State{}) }); out != "" {
		t.Errorf("no apps, open: %q", out)
	}
	if out := captureStdout(t, func() { printOpen(summaryStack(t), st) }); out != "Open http://localhost:3001 and sign in as dev@example.com / password.\n" {
		t.Errorf("open: %q", out)
	}

	// Bare stack with no app.web prints a ready-to-run curl quickstart when a dev key exists (D-4).
	bareOpen := captureStdout(t, func() {
		printOpen(summaryStack(t), state.State{Dev: st.Dev})
	})
	if !strings.Contains(bareOpen, "curl -sS -H \"Authorization: Bearer plat5-uk-1-abc\" http://localhost:5400/user") {
		t.Errorf("bare open curl quickstart: %q", bareOpen)
	}

	// Custom frontend with app.web and no app.compose still shows Web app.
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	f, err := config.Parse([]byte("project_id: custom\nversions: {plat5: v0.9.0, auth: v0.2.2}\nmodules: {operator: false}\napp: {web: \"http://localhost:3001\"}\n"))
	if err != nil {
		t.Fatal(err)
	}
	r, err := config.Resolve(f, filepath.Join(t.TempDir(), config.FileName), config.Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	customStk, err := stack.New(r, nil)
	if err != nil {
		t.Fatal(err)
	}
	out = captureStdout(t, func() { printSummary(customStk, state.State{}) })
	if !strings.Contains(out, "  Web app        http://localhost:3001  dev@example.com / password\n") {
		t.Errorf("custom frontend summary:\n%s", out)
	}

	// Remote PLAT5_CONTROL_PLANE_URL / PLAT5_TOKEN in caller shell must never leak into local status output.
	t.Setenv("PLAT5_CONTROL_PLANE_URL", "https://prod.example.com")
	t.Setenv("PLAT5_TOKEN", "prod-secret-should-never-print")
	remoteEnvOut := captureStdout(t, func() { printSummary(summaryStack(t), state.State{}) })
	if strings.Contains(remoteEnvOut, "https://prod.example.com") || strings.Contains(remoteEnvOut, "prod-secret-should-never-print") {
		t.Fatalf("remote env leaked into local status summary:\n%s", remoteEnvOut)
	}
	if !strings.Contains(remoteEnvOut, "http://localhost:5402  admin token dev-admin-token") {
		t.Fatalf("expected local control plane in summary:\n%s", remoteEnvOut)
	}
}
