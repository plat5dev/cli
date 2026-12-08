package compose

import (
	"strings"
	"testing"
	"time"
)

func envValue(env []string, key string) string {
	for _, e := range env {
		if k, v, ok := strings.Cut(e, "="); ok && k == key {
			return v
		}
	}
	return ""
}

func TestOverlayEnvRunnerWins(t *testing.T) {
	base := []string{"PLAT5_VERSION=from-shell", "KEEP=1"}
	got := overlayEnv(base, []string{"PLAT5_VERSION=from-runner", "GATEWAY_PORT=5400"}, nil)
	if envValue(got, "PLAT5_VERSION") != "from-runner" || envValue(got, "KEEP") != "1" || envValue(got, "GATEWAY_PORT") != "5400" {
		t.Fatalf("%v", got)
	}
	if strings.Count(strings.Join(got, "\n"), "PLAT5_VERSION=") != 1 {
		t.Fatalf("duplicate key: %v", got)
	}
}

func TestRunnerStripEnvRemovesProcessEnvSecrets(t *testing.T) {
	t.Setenv("UPSTREAM_SIGNING_KEY", "secret-val")
	t.Setenv("ADMIN_TOKEN", "secret-admin")
	t.Setenv("SAFE_APP_VAR", "keep-me")

	// StripEnv removes secrets present in os.Environ() even when Env also tries to set them.
	r := Runner{
		Env:      []string{"APP_ONLY=1", "ADMIN_TOKEN=should-also-strip"},
		StripEnv: []string{"UPSTREAM_SIGNING_KEY", "ADMIN_TOKEN"},
	}
	c := r.cmd("up")
	if c.Env == nil {
		t.Fatal("expected non-nil c.Env when StripEnv is set")
	}
	if got := envValue(c.Env, "UPSTREAM_SIGNING_KEY"); got != "" {
		t.Fatalf("UPSTREAM_SIGNING_KEY leaked into c.Env: %q", got)
	}
	if got := envValue(c.Env, "ADMIN_TOKEN"); got != "" {
		t.Fatalf("ADMIN_TOKEN leaked into c.Env: %q", got)
	}
	if got := envValue(c.Env, "SAFE_APP_VAR"); got != "keep-me" {
		t.Fatalf("SAFE_APP_VAR = %q, want keep-me", got)
	}
	if got := envValue(c.Env, "APP_ONLY"); got != "1" {
		t.Fatalf("APP_ONLY = %q, want 1", got)
	}

	// StripEnv alone (with empty Env) still populates c.Env and strips process env keys.
	stripOnly := Runner{StripEnv: []string{"UPSTREAM_SIGNING_KEY"}}
	c2 := stripOnly.cmd("up")
	if c2.Env == nil {
		t.Fatal("expected non-nil c.Env for StripEnv-only runner")
	}
	if got := envValue(c2.Env, "UPSTREAM_SIGNING_KEY"); got != "" {
		t.Fatalf("UPSTREAM_SIGNING_KEY leaked into StripEnv-only c.Env: %q", got)
	}
}

func TestArgs(t *testing.T) {
	r := Runner{Dir: "/state/stack", ProjectName: "plat5-demo", Files: []string{"core.yml", "auth.yml"}}
	got := strings.Join(r.args("up", "-d"), " ")
	want := "compose -p plat5-demo --project-directory /state/stack -f core.yml -f auth.yml up -d"
	if got != want {
		t.Fatalf("\n got %s\nwant %s", got, want)
	}
}

func TestUpArgs(t *testing.T) {
	r := Runner{Quiet: true}
	c := r.cmd("up")
	if c.Stdout != nil {
		t.Fatal("quiet runner must not attach stdout")
	}
	if got := strings.Join(r.upArgs(UpOptions{Build: true, RemoveOrphans: true}), " "); got != "up -d --build --remove-orphans" {
		t.Fatalf("Build=true: got %q", got)
	}
	if got := strings.Join(r.upArgs(UpOptions{NoBuild: true, RemoveOrphans: true}), " "); got != "up -d --no-build --remove-orphans" {
		t.Fatalf("NoBuild=true: got %q", got)
	}
	if got := strings.Join(r.upArgs(UpOptions{NoBuild: true, Wait: time.Minute}), " "); got != "up -d --no-build --wait --wait-timeout 60" {
		t.Fatalf("NoBuild+Wait: got %q", got)
	}
	if got := strings.Join(r.upArgs(UpOptions{}), " "); got != "up -d" {
		t.Fatalf("default: got %q", got)
	}
}

func TestParsePublished(t *testing.T) {
	got := parsePublished("0.0.0.0:5400->5001/tcp, [::]:5400->5001/tcp\n127.0.0.1:5403->3000/tcp\n5432/tcp\n127.0.0.1:4317-4318->4317-4318/tcp\n")
	if !got[5400] || !got[5403] || !got[4317] || !got[4318] || got[5432] || len(got) != 4 {
		t.Fatalf("%v", got)
	}
}

func TestParseConfigNetworks(t *testing.T) {
	data := []byte(`{"services":{
		"api":{"networks":{"default":null,"backend":null},"ports":[{"target":3000,"published":"3000"}]},
		"db":{}}}`)
	got, err := parseConfigNetworks(data)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || strings.Join(got["api"], ",") != "backend,default" || len(got["db"]) != 0 {
		t.Fatalf("%+v", got)
	}
}

func TestParsePortProjects(t *testing.T) {
	got := parsePortProjects("plat5-e10s\t0.0.0.0:5400->5001/tcp, 127.0.0.1:4317-4318->4317-4318/tcp\n\tignored\ndxapp\t127.0.0.1:3000->3000/tcp\n")
	if got[5400] != "plat5-e10s" || got[4318] != "plat5-e10s" || got[3000] != "dxapp" || len(got) != 4 {
		t.Fatalf("%v", got)
	}
}
