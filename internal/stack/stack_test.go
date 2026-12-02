package stack

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/plat5dev/cli/internal/compose"
	"github.com/plat5dev/cli/internal/config"
)

func resolved(t *testing.T, yml string) config.Resolved {
	t.Helper()
	dir := t.TempDir()
	f, err := config.Parse([]byte(yml))
	if err != nil {
		t.Fatal(err)
	}
	r, err := config.Resolve(f, filepath.Join(dir, config.FileName), config.Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

const allOn = `project_id: demo
versions: {plat5: v0.7.0, auth: v0.2.0, operator: v0.5.0}
app: {web: "http://localhost:3001"}
operator: {config: ./operator.yml}
`

func newStack(t *testing.T, yml string, exclude ...string) *Stack {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	s, err := New(resolved(t, yml), exclude)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func env(s *Stack) map[string]string {
	m := map[string]string{}
	for _, kv := range s.Env() {
		k, v, _ := strings.Cut(kv, "=")
		m[k] = v
	}
	return m
}

func TestModulesAndExclude(t *testing.T) {
	s := newStack(t, allOn)
	if strings.Join(s.Modules, ",") != "auth,observability,operator" {
		t.Fatalf("%v", s.Modules)
	}
	files := strings.Join(s.Runner().Files, ",")
	if files != "core.yml,db-init.yml,auth.yml,observability.yml,operator.yml,operator-auth.yml,override.yml" {
		t.Fatalf("files: %s", files)
	}
	s = newStack(t, allOn, "observability")
	if s.Has("observability") || !s.Has("auth") {
		t.Fatalf("%v", s.Modules)
	}
	files = strings.Join(s.Runner().Files, ",")
	if files != "core.yml,db-init.yml,auth.yml,operator.yml,operator-auth.yml,override.yml" {
		t.Fatalf("files: %s", files)
	}
	// Core still includes db-init.yml because migrate containers depend on it for least-privilege roles/schemas.
	coreOnly := newStack(t, `versions: {plat5: v0.18.1}
modules: {auth: false, operator: false}
observability: {mode: off}
idp_config: ./idp.yml
`)
	if got := strings.Join(coreOnly.Runner().Files, ","); got != "core.yml,db-init.yml,override.yml" {
		t.Fatalf("core-only files: %s", got)
	}
	if _, err := New(s.Config, []string{"grafana"}); err == nil {
		t.Fatal("unknown module must be an error")
	}
	if _, err := New(s.Config, []string{"auth"}); err == nil || !strings.Contains(err.Error(), "idp_config:") {
		t.Fatalf("excluding auth without an external IdP must be an error, got %v", err)
	}
}

func TestEnvAndOverrideWireLocalAuth(t *testing.T) {
	s := newStack(t, allOn)
	e := env(s)
	for k, want := range map[string]string{
		"GATEWAY_PORT":                "5400",
		"CONTROL_PLANE_PORT":          "5402",
		"PLAT5_VERSION":               "v0.7.0",
		"AUTH_REDIRECT_URIS":          "http://localhost:3001/callback",
		"OTEL_EXPORTER_OTLP_ENDPOINT": "http://alloy:4318",
		"AUTH_DEV_USERS":              "dev@example.com:password",
		"SECRET_BRAND":                "plat5",
	} {
		if e[k] != want {
			t.Errorf("%s = %q, want %q", k, e[k], want)
		}
	}
	ov := s.override()
	for _, want := range []string{
		`AUTH_ISSUER: "http://localhost:5401"`,
		`AUTH_JWKS_URI: "http://auth:5000/.well-known/jwks.json"`,
		`AUTH_ALLOWED_AUDIENCES: "plat5"`,
		`AUTH_SUBJECT_CLAIM: "sub"`,
		`AUTH_NAME_CLAIMS: "name,preferred_username"`,
	} {
		if !strings.Contains(ov, want) {
			t.Errorf("override missing %s:\n%s", want, ov)
		}
	}
	if strings.Contains(ov, "IDP_CONFIG_FILE") {
		t.Errorf("local auth override must not set IDP_CONFIG_FILE:\n%s", ov)
	}
}

func TestOverrideWithIDPConfigFile(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "idp.yml"), `issuers:
  - name: auth0
    issuer: https://idp.test
    jwks_uri: https://idp.test/jwks
    audiences: [api]
`)
	f, err := config.Parse([]byte(`versions: {plat5: v0.8.0}
modules: {auth: false, operator: false}
observability: {mode: off}
idp_config: ./idp.yml
`))
	if err != nil {
		t.Fatal(err)
	}
	r, err := config.Resolve(f, filepath.Join(dir, config.FileName), config.Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	s, err := New(r, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Prepare(); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	ov := s.override()
	if !strings.Contains(ov, `IDP_CONFIG_FILE: "/config/idp.yml"`) || !strings.Contains(ov, filepath.Join(dir, "idp.yml")+":/config/idp.yml:ro") {
		t.Fatalf("expected IDP_CONFIG_FILE mount in override:\n%s", ov)
	}
	if strings.Contains(ov, "AUTH_ISSUER:") || strings.Contains(ov, "AUTH_JWKS_URI:") {
		t.Fatalf("IDP_CONFIG_FILE mode must not emit single-issuer AUTH_* vars:\n%s", ov)
	}
}

func TestOverride(t *testing.T) {
	s := newStack(t, allOn+"source: {plat5: ../plat5, auth: ../auth}\notel: {endpoint: \"http://host.docker.internal:4318\"}\n")
	s.OnHost = []string{"web", "api"}
	o := s.override()
	plat5Dir := filepath.Join(s.Config.Dir, "../plat5")
	for _, want := range []string{
		"auth-theme.json:/config/theme.json:ro",
		"image: plat5-source/control-plane:demo",
		"image: plat5-source/control-plane-migrate:demo",
		"image: plat5-source/gateway:demo",
		"image: plat5-source/identity:demo",
		"image: plat5-source/identity-migrate:demo",
		"image: plat5-source/auth:demo",
		"image: plat5-source/auth-migrate:demo",
		"additional_contexts:\n        plat5: \"" + plat5Dir + "\"",
		"host.docker.internal:host-gateway",
		"      - \"api:host-gateway\"\n      - \"web:host-gateway\"\n",
	} {
		if !strings.Contains(o, want) {
			t.Errorf("override missing %q:\n%s", want, o)
		}
	}
	if strings.Count(o, "      - \"api:host-gateway\"\n      - \"web:host-gateway\"\n") != 2 {
		t.Errorf("want host aliases on both gateway and operator:\n%s", o)
	}
	// Both control-plane and control-plane-migrate use the plat5 named context.
	if strings.Count(o, "additional_contexts:") != 2 {
		t.Errorf("want plat5 additional_contexts on control-plane and control-plane-migrate:\n%s", o)
	}
	if strings.Count(o, "\n  auth:\n") != 1 || strings.Count(o, "\n  gateway:\n") != 1 {
		t.Fatalf("service repeated:\n%s", o)
	}
	if !s.Builds() || env(s)["PLAT5_VERSION"] != "source" {
		t.Fatal("source checkouts build")
	}
}

func TestAppEnv(t *testing.T) {
	s := newStack(t, allOn)
	got := strings.Join(s.AppEnv(), " ")
	for _, want := range []string{
		"PLAT5_GATEWAY_URL=http://localhost:5400", "PLAT5_AUTH_URL=http://localhost:5401", "OTEL_EXPORTER_OTLP_ENDPOINT=http://host.docker.internal:4318",
		"PLAT5_OPERATOR_URL=http://localhost:5410", "PLAT5_OPERATOR_AUTH_URL=http://localhost:5411", "PLAT5_OPERATOR_CLIENT_ID=operator-console",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("app env missing %s: %s", want, got)
		}
	}
	if s.AppRunner() != nil {
		t.Fatal("no app.compose, no app runner")
	}
}

func TestDotEnvRuntimeOverridesAndUpstreamSigning(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	seed := make([]byte, ed25519.SeedSize)
	for i := range seed {
		seed[i] = byte(i + 1)
	}
	seedB64 := base64.RawURLEncoding.EncodeToString(seed)
	writeFile(t, filepath.Join(dir, ".env.local"),
		"AUTH_SCOPE_CLAIM=scope\n"+
			"AUDIT_MODE=async\n"+
			"RATE_LIMIT_ENABLED=false\n"+
			"CORS_ALLOWED_HEADERS=X-Custom\n"+
			"SECRET_BRAND=acme\n"+
			"UPSTREAM_SIGNING_KEY="+seedB64+"\n",
	)
	f, err := config.Parse([]byte(allOn))
	if err != nil {
		t.Fatal(err)
	}
	r, err := config.Resolve(f, filepath.Join(dir, config.FileName), config.Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	s, err := New(r, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Prepare(); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	e := env(s)
	if e["CORS_ALLOWED_ORIGINS"] != "http://localhost:3001" {
		t.Errorf("CORS_ALLOWED_ORIGINS = %q, want http://localhost:3001", e["CORS_ALLOWED_ORIGINS"])
	}
	if e["CORS_ALLOWED_HEADERS"] != "X-Custom" || e["AUDIT_MODE"] != "async" || e["RATE_LIMIT_ENABLED"] != "false" || e["SECRET_BRAND"] != "acme" {
		t.Errorf("env = %+v", e)
	}
	ov := s.override()
	if !strings.Contains(ov, `AUTH_SCOPE_CLAIM: "scope"`) {
		t.Errorf("override missing AUTH_SCOPE_CLAIM:\n%s", ov)
	}
	if strings.Count(ov, `UPSTREAM_SIGNING_KEY: "`+seedB64+`"`) != 2 {
		t.Errorf("want UPSTREAM_SIGNING_KEY on both gateway and operator:\n%s", ov)
	}
	appEnv := strings.Join(s.AppEnv(), " ")
	if !strings.Contains(appEnv, "PLAT5_UPSTREAM_SIGNING_PUBLIC_KEY=") {
		t.Errorf("app env missing derived PLAT5_UPSTREAM_SIGNING_PUBLIC_KEY: %s", appEnv)
	}
}

// The real files, env, and override make a valid compose project.
func TestComposeConfig(t *testing.T) {
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker not installed")
	}
	if err := exec.Command("docker", "compose", "version").Run(); err != nil {
		t.Skip("docker compose not available")
	}
	idpDir := t.TempDir()
	writeFile(t, filepath.Join(idpDir, "idp.yml"), "issuers:\n  - name: test\n    issuer: https://idp.test\n    jwks_uri: https://idp.test/jwks\n    audiences: [api]\n    name_claims: []\n")
	fIDP, err := config.Parse([]byte("versions: {plat5: v0.8.0}\nmodules: {auth: false, operator: false}\nobservability: {mode: off}\nidp_config: ./idp.yml\n"))
	if err != nil {
		t.Fatal(err)
	}
	rIDP, err := config.Resolve(fIDP, filepath.Join(idpDir, config.FileName), config.Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	sIDP, err := New(rIDP, nil)
	if err != nil {
		t.Fatal(err)
	}

	for name, s := range map[string]*Stack{
		"all":          newStack(t, allOn+"source: {plat5: ../plat5}\n"),
		"core":         newStack(t, allOn, "observability"),
		"no-operator":  newStack(t, allOn, "operator"),
		"operator-src": newStack(t, allOn+"source: {operator: ../operator, auth: ../auth}\n"),
		"own-idp-file": sIDP,
	} {
		if err := s.Prepare(); err != nil {
			t.Fatal(err)
		}
		r := s.Runner()
		r.Quiet = true
		args := append(r.Files[:0:0], "compose", "-p", r.ProjectName, "--project-directory", r.Dir)
		for _, f := range r.Files {
			args = append(args, "-f", f)
		}
		cmd := exec.Command("docker", append(args, "config", "--quiet")...)
		cmd.Dir = r.Dir
		cmd.Env = append(os.Environ(), r.Env...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s: docker compose config: %v\n%s\n--- override.yml\n%s", name, err, out, s.override())
		}
	}
}

func TestAppServices(t *testing.T) {
	s := newStack(t, allOn)
	networks := map[string][]string{"api": {"default"}, "db": {"default"}}
	got, err := s.appServices(networks, []string{"api", "identity", "billing", "api"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, ",") != "api" {
		t.Fatalf("joined: %v", got)
	}
	if _, err := s.appServices(map[string][]string{"gateway": nil}, []string{"gateway"}); err == nil {
		t.Fatal("a service named like a Plat5 one must not join")
	}
}

func TestAppOverride(t *testing.T) {
	networks := map[string][]string{"api": {"backend", "default"}, "web": nil}
	got := appOverride("plat5-demo", []string{"api"}, networks)
	for _, want := range []string{
		"  api:\n    networks:\n      backend: {}\n      default: {}\n      plat5-stack: {}\n",
		"networks:\n  plat5-stack:\n    name: plat5-demo_plat5\n    external: true\n",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("override missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "web:") {
		t.Fatalf("web is no url host and must not join:\n%s", got)
	}
}

func withConsole(t *testing.T, extra string, exclude ...string) *Stack {
	t.Helper()
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "operator.yml"), "services: {}\n")
	writeFile(t, filepath.Join(dir, "operator-console", "docker-compose.yml"), "services:\n  operator-console:\n    image: busybox\n")
	yml := strings.Replace(allOn, "operator: {config: ./operator.yml}\n",
		"operator:\n  config: ./operator.yml\n  console: {compose: ./operator-console/docker-compose.yml, web: \"http://localhost:5412\"}\n", 1) + extra
	f, err := config.Parse([]byte(yml))
	if err != nil {
		t.Fatal(err)
	}
	r, err := config.Resolve(f, filepath.Join(dir, config.FileName), config.Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	s, err := New(r, exclude)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestOperatorEnv(t *testing.T) {
	s := withConsole(t, "")
	e := env(s)
	for k, want := range map[string]string{
		"OPERATOR_VERSION":           "v0.5.0",
		"AUTH_VERSION":               "v0.2.0",
		"OPERATOR_PORT":              "5410",
		"OPERATOR_AUTH_PORT":         "5411",
		"OPERATOR_ORIGINS":           "http://localhost:5412",
		"OPERATOR_REDIRECT_URIS":     "http://localhost:5412/callback",
		"OPERATOR_DEV_USERS":         "operator@example.com:password",
		"OPERATOR_AUTH_DISPLAY_NAME": "demo operator",
	} {
		if e[k] != want {
			t.Errorf("%s = %q, want %q", k, e[k], want)
		}
	}
	got := s.Ports()
	if got["operator"] != 5410 || got["operator_auth"] != 5411 {
		t.Fatalf("ports: %v", got)
	}
	if err := s.CheckOperator(); err != nil {
		t.Fatal(err)
	}
	if !s.RunsOperatorConsole() {
		t.Fatal("the console runs with the module")
	}
	if skip, err := s.SkippedAppServices(); err != nil || len(skip) != 0 {
		t.Fatalf("with the module, nothing is skipped: %v %v", skip, err)
	}
}

func TestOperatorOff(t *testing.T) {
	for name, s := range map[string]*Stack{
		"-x operator":      withConsole(t, "", "operator"),
		"modules.operator": withConsole(t, "modules: {operator: false}\n"),
	} {
		if s.Has("operator") || strings.Contains(strings.Join(s.Runner().Files, ","), "operator.yml") {
			t.Errorf("%s: %v %v", name, s.Modules, s.Runner().Files)
		}
		if _, ok := s.Ports()["operator"]; ok {
			t.Errorf("%s: operator port checked: %v", name, s.Ports())
		}
		if s.RunsOperatorConsole() || s.CheckOperator() != nil {
			t.Errorf("%s: the console runs, or the module is checked", name)
		}
		if strings.Contains(s.override(), "operator") {
			t.Errorf("%s: override names operator:\n%s", name, s.override())
		}
		if _, err := exec.LookPath("docker"); err != nil {
			continue
		}
		skip, err := s.SkippedAppServices()
		if err != nil || strings.Join(skip, ",") != "operator-console" {
			t.Errorf("%s: skipped %v %v", name, skip, err)
		}
	}
}

func TestCheckOperator(t *testing.T) {
	s := newStack(t, strings.Replace(allOn, "operator: {config: ./operator.yml}\n", "", 1))
	if err := s.CheckOperator(); err == nil || !strings.Contains(err.Error(), "operator.config") {
		t.Fatalf("no config: %v", err)
	}
	s = newStack(t, allOn)
	if err := s.CheckOperator(); err == nil || !strings.Contains(err.Error(), "file not found") {
		t.Fatalf("missing config file: %v", err)
	}
	writeFile(t, filepath.Join(s.Config.Dir, "operator.yml"), "not: [valid\n")
	if err := s.CheckOperator(); err == nil || !strings.Contains(err.Error(), "operator.config") {
		t.Fatalf("bad yaml: %v", err)
	}
	// Reject legacy non-portable keys in operator.yml.
	writeFile(t, filepath.Join(s.Config.Dir, "operator.yml"), "control_plane:\n  url: http://control-plane:5003\n")
	if err := s.CheckOperator(); err == nil || !strings.Contains(err.Error(), "control_plane:") {
		t.Fatalf("legacy control_plane should be rejected: %v", err)
	}
	writeFile(t, filepath.Join(s.Config.Dir, "operator.yml"), "authorizer:\n  mode: authzen\n  url: http://cerbos:3592\n")
	if err := s.CheckOperator(); err == nil || !strings.Contains(err.Error(), "authorizer.url") {
		t.Fatalf("legacy authorizer.url should be rejected: %v", err)
	}
	writeFile(t, filepath.Join(s.Config.Dir, "operator.yml"), "services:\n  api: {url: http://api:3000}\nauthorizer: {mode: disabled}\n")
	if err := s.CheckOperator(); err != nil {
		t.Fatalf("valid config: %v", err)
	}
	if s.OperatorConfigChanged() {
		t.Fatal("fresh stack should not report changed")
	}
	if err := s.Prepare(); err != nil {
		t.Fatal(err)
	}
	if s.OperatorConfigChanged() {
		t.Fatal("unchanged config should not report changed")
	}
	writeFile(t, filepath.Join(s.Config.Dir, "operator.yml"), "services:\n  api: {url: http://api:4000}\nauthorizer: {mode: disabled}\n")
	if !s.OperatorConfigChanged() {
		t.Fatal("modified config should report changed")
	}
}

func TestOperatorOverride(t *testing.T) {
	s := withConsole(t, "source: {operator: ../operator, auth: ../auth}\n")
	o := s.override()
	for _, want := range []string{
		filepath.Join(s.Config.Dir, "operator.yml") + ":/etc/operator/operator.yml:ro",
		"operator-auth-theme.json:/config/theme.json:ro",
		"dev.plat5.operator-config-sha256: ",
		"image: plat5-source/operator:demo",
		"image: plat5-source/operator-audit:demo",
		"image: plat5-source/operator-audit-migrate:demo",
		"image: plat5-source/operator-auth:demo",
		"image: plat5-source/operator-auth-migrate:demo",
		"      target: operator-audit\n",
	} {
		if !strings.Contains(o, want) {
			t.Errorf("override missing %q:\n%s", want, o)
		}
	}
	if strings.Count(o, "\n  operator:\n") != 1 || env(s)["OPERATOR_VERSION"] != "source" {
		t.Fatalf("service repeated, or the pin not replaced:\n%s", o)
	}
}

func TestOperatorComposeConfig(t *testing.T) {
	if err := exec.Command("docker", "compose", "version").Run(); err != nil {
		t.Skip("docker compose not available")
	}
	s := withConsole(t, "")
	if err := s.Prepare(); err != nil {
		t.Fatal(err)
	}
	r := s.Runner()
	args := []string{"compose", "-p", r.ProjectName, "--project-directory", r.Dir}
	for _, f := range r.Files {
		args = append(args, "-f", f)
	}
	cmd := exec.Command("docker", append(args, "config", "--format", "json")...)
	cmd.Dir = r.Dir
	cmd.Env = append(os.Environ(), r.Env...)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("docker compose config: %v", err)
	}
	var cfg struct {
		Services map[string]struct {
			Image       string            `json:"image"`
			Environment map[string]string `json:"environment"`
			Networks    map[string]any    `json:"networks"`
			Volumes     []struct {
				Source, Target string
			} `json:"volumes"`
			Ports []struct {
				Target    int    `json:"target"`
				Published string `json:"published"`
			} `json:"ports"`
		} `json:"services"`
	}
	if err := json.Unmarshal(out, &cfg); err != nil {
		t.Fatal(err)
	}
	op := cfg.Services["operator"]
	if op.Image != "ghcr.io/plat5dev/operator:v0.5.0" || cfg.Services["operator-audit"].Image != "ghcr.io/plat5dev/operator-audit:v0.5.0" || cfg.Services["operator-auth"].Image != "ghcr.io/plat5dev/auth:v0.2.0" {
		t.Errorf("images: %s %s %s", op.Image, cfg.Services["operator-audit"].Image, cfg.Services["operator-auth"].Image)
	}
	for k, want := range map[string]string{
		"CONFIG_FILE":              "/etc/operator/operator.yml",
		"CONTROL_PLANE_URL":        "http://control-plane:5003",
		"IDENTITY_URL":             "http://identity:3000",
		"IDENTITY_INTERNAL_URL":    "http://identity:3001",
		"PLAT5_AUDIT_URL":          "http://audit:3002",
		"PLAT5_AUDIT_INTERNAL_URL": "http://audit:3003",
		"AUTH_ISSUER":              "http://localhost:5411",
		"AUTH_ALLOWED_AUDIENCES":   "operator-console",
		"CORS_ALLOWED_ORIGINS":     "http://localhost:5412",
		"AUDIT_MODE":               "sync",
		"AUDIT_URL":                "http://operator-audit:8005",
	} {
		if op.Environment[k] != want {
			t.Errorf("operator %s = %q, want %q", k, op.Environment[k], want)
		}
	}
	if _, ok := op.Networks["plat5"]; !ok {
		t.Errorf("operator is not on Plat5's network: %v", op.Networks)
	}
	mounted := false
	for _, v := range op.Volumes {
		mounted = mounted || (v.Target == "/etc/operator/operator.yml" && v.Source == filepath.Join(s.Config.Dir, "operator.yml"))
	}
	if !mounted || len(op.Ports) != 1 || op.Ports[0].Published != "5410" || op.Ports[0].Target != 5004 {
		t.Errorf("operator volumes %+v, ports %+v", op.Volumes, op.Ports)
	}
	if !strings.Contains(cfg.Services["operator-audit"].Environment["DATABASE_URL"], "@postgres:5432/operator?") {
		t.Errorf("operator-audit's database: %v", cfg.Services["operator-audit"].Environment)
	}
	auth := cfg.Services["operator-auth"].Environment
	if auth["PUBLIC_ISSUER_URL"] != "http://localhost:5411" || auth["AUTH_ALLOWED_REDIRECT_URIS"] != "http://localhost:5412/callback" || auth["AUTH_THEME_FILE"] != "/config/theme.json" {
		t.Errorf("operator-auth: %v", auth)
	}
	if !strings.Contains(auth["DATABASE_URL"], "auth_app:auth_app@postgres:5432/operator_auth?") {
		t.Errorf("operator-auth should use least-privilege auth_app role: %v", auth["DATABASE_URL"])
	}
}

func appProject(t *testing.T, r compose.Runner, withP bool) string {
	t.Helper()
	args := []string{"compose"}
	if withP {
		args = append(args, "-p", r.ProjectName)
	}
	args = append(args, "--project-directory", r.Dir)
	for _, f := range r.Files {
		args = append(args, "-f", f)
	}
	cmd := exec.Command("docker", append(args, "config", "--format", "json")...)
	cmd.Dir = r.Dir
	cmd.Env = append(os.Environ(), append(r.Env, "COMPOSE_PROJECT_NAME=")...)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("docker %s: %v", strings.Join(args, " "), err)
	}
	var cfg struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(out, &cfg); err != nil {
		t.Fatal(err)
	}
	return cfg.Name
}

func needCompose(t *testing.T) {
	t.Helper()
	if err := exec.Command("docker", "compose", "version").Run(); err != nil {
		t.Skip("docker compose not available")
	}
}

func appIn(t *testing.T, parent, folder, idLine string) *Stack {
	t.Helper()
	dir := filepath.Join(parent, folder)
	writeFile(t, filepath.Join(dir, "docker-compose.yml"), "services:\n  api:\n    image: busybox\n")
	f, err := config.Parse([]byte(idLine + "versions: {plat5: v0.7.0, auth: v0.2.0, operator: v0.5.0}\napp: {compose: ./docker-compose.yml}\nmodules: {operator: false}\n"))
	if err != nil {
		t.Fatal(err)
	}
	r, err := config.Resolve(f, filepath.Join(dir, config.FileName), config.Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	s, err := New(r, nil)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestAppProjectIsProjectID(t *testing.T) {
	a := appIn(t, t.TempDir(), "app", "project_id: a-app\n")
	b := appIn(t, t.TempDir(), "app", "project_id: b-app\n")
	if a.AppRunner().ProjectName != "a-app" || b.AppRunner().ProjectName != "b-app" {
		t.Fatalf("app projects: %q %q", a.AppRunner().ProjectName, b.AppRunner().ProjectName)
	}
	if got := a.AppRunnerFor(a.Config.AppCompose).ProjectName; got != "a-app" {
		t.Fatalf("an earlier start's app: %q", got)
	}
	needCompose(t)
	if pa, pb := appProject(t, *a.AppRunner(), true), appProject(t, *b.AppRunner(), true); pa != "a-app" || pb != "b-app" {
		t.Fatalf("compose ran them as %q and %q", pa, pb)
	}
}

func TestDefaultIDAppProjectUnchanged(t *testing.T) {
	needCompose(t)
	parent := t.TempDir()
	for _, folder := range []string{"my-app", "My.App", "my app", "_lead", "trail-", "a__b", "Über", "x.y-z"} {
		s := appIn(t, parent, folder, "")
		r := *s.AppRunner()
		before, now := appProject(t, r, false), appProject(t, r, true)
		if before != now || now != s.Config.ProjectID {
			t.Errorf("%q: compose names it %q, plat5 runs it as %q (id %q)", folder, before, now, s.Config.ProjectID)
		}
	}
}

func TestExternalOperatorIdPAndAlloyOnlyAndAppEnv(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "idp", "idp.yml"), `issuers:
  - name: auth0
    issuer: https://acme.us.auth0.com/
    jwks_uri: https://acme.us.auth0.com/.well-known/jwks.json
    audiences: [https://api.acme.com]
    subject_claim: sub
`)
	writeFile(t, filepath.Join(dir, "operator-idp", "idp.yml"), `issuers:
  - name: okta
    issuer: https://acme.okta.com/oauth2/default
    jwks_uri: https://acme.okta.com/oauth2/default/v1/keys
    audiences: [plat5-operator]
`)
	writeFile(t, filepath.Join(dir, ".env.local"), "PLAT5_AUTH_CLIENT_ID=spa-client\nPLAT5_OPERATOR_CLIENT_ID=op-client\n")
	f, err := config.Parse([]byte(`project_id: ext
versions: {plat5: v0.18.0, operator: v0.9.0}
modules: {auth: false}
infra: {compose: ./docker-compose.infra.yml}
idp_config: ./idp/idp.yml
operator_idp_config: ./operator-idp/idp.yml
operator:
  config: ./operator.yml
observability:
  mode: alloy-only
otel:
  endpoint: https://otlp.grafana.net/otlp
  headers:
    Authorization: "Basic abc"
`))
	if err != nil {
		t.Fatal(err)
	}
	r, err := config.Resolve(f, filepath.Join(dir, config.FileName), config.Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	s, err := New(r, nil)
	if err != nil {
		t.Fatal(err)
	}
	if s.HasLocalOperatorAuth() {
		t.Fatal("external operator_idp_config must disable local operator-auth")
	}
	if s.HasLocalLGTM() {
		t.Fatal("alloy-only mode must disable local lgtm")
	}
	if got := strings.Join(s.Runner().Files, ","); got != "core.yml,db-init.yml,alloy.yml,operator.yml,override.yml" {
		t.Fatalf("files: %s", got)
	}
	if _, hasGrafana := s.Ports()["grafana"]; hasGrafana {
		t.Fatalf("alloy-only should not claim grafana port: %v", s.Ports())
	}
	if _, hasOpAuth := s.Ports()["operator_auth"]; hasOpAuth {
		t.Fatalf("external operator_idp_config should not claim operator_auth port: %v", s.Ports())
	}
	e := env(s)
	for k, want := range map[string]string{
		"REMOTE_OTLP_ENDPOINT":     "https://otlp.grafana.net/otlp",
		"REMOTE_OTLP_HEADERS_JSON": `{"Authorization":"Basic abc"}`,
	} {
		if e[k] != want {
			t.Errorf("env %s = %q, want %q", k, e[k], want)
		}
	}
	ov := s.override()
	if strings.Count(ov, `IDP_CONFIG_FILE: "/config/idp.yml"`) != 2 {
		t.Fatalf("expected IDP_CONFIG_FILE on both gateway and operator:\n%s", ov)
	}
	appEnv := map[string]string{}
	for _, kv := range s.AppEnv() {
		k, v, _ := strings.Cut(kv, "=")
		appEnv[k] = v
	}
	for k, want := range map[string]string{
		"PLAT5_AUTH_URL":           "https://acme.us.auth0.com/",
		"PLAT5_AUTH_CLIENT_ID":     "spa-client",
		"PLAT5_AUTH_AUDIENCE":      "https://api.acme.com",
		"PLAT5_AUTH_SUBJECT_CLAIM": "sub",
		"PLAT5_OPERATOR_AUTH_URL":  "https://acme.okta.com/oauth2/default",
		"PLAT5_OPERATOR_CLIENT_ID": "op-client",
		"PLAT5_OPERATOR_AUDIENCE":  "plat5-operator",
	} {
		if appEnv[k] != want {
			t.Errorf("appEnv %s = %q, want %q", k, appEnv[k], want)
		}
	}
	if ir := s.InfraRunner(); ir == nil || ir.ProjectName != "ext-infra" {
		t.Fatalf("InfraRunner = %+v", ir)
	}
}

func TestEnvForwardsOperatorAuthorizerTokenWithProcessPrecedence(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "operator.yml"), "services:\n  identity:\n    url: http://identity:3000\nauthorizer:\n  mode: authzen\n")
	writeFile(t, filepath.Join(dir, ".env.local"), "OPERATOR_AUTHORIZER_URL=https://pdp.example.com\nOPERATOR_AUTHORIZER_TOKEN=from-dotenv-secret\n")

	f, err := config.Parse([]byte(`project_id: op-tok
versions: {plat5: v0.20.0, auth: v0.4.2, operator: v0.10.0}
operator:
  config: ./operator.yml
`))
	if err != nil {
		t.Fatal(err)
	}
	r, err := config.Resolve(f, filepath.Join(dir, config.FileName), config.Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	s, err := New(r, nil)
	if err != nil {
		t.Fatal(err)
	}

	if got := env(s)["OPERATOR_AUTHORIZER_TOKEN"]; got != "from-dotenv-secret" {
		t.Fatalf("OPERATOR_AUTHORIZER_TOKEN = %q, want from-dotenv-secret", got)
	}

	t.Setenv("OPERATOR_AUTHORIZER_TOKEN", "from-process-env")
	if got := env(s)["OPERATOR_AUTHORIZER_TOKEN"]; got != "from-process-env" {
		t.Fatalf("process env override = %q, want from-process-env", got)
	}
}

func TestOverrideNoBuildPullPolicy(t *testing.T) {
	dir := t.TempDir()
	srcPlat5 := filepath.Join(dir, "plat5")
	if err := os.MkdirAll(srcPlat5, 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := config.Parse([]byte(`project_id: nobuild
modules: {auth: false, operator: false}
idp_config: ./idp.yml
source:
  plat5: ./plat5
`))
	if err != nil {
		t.Fatal(err)
	}
	r, err := config.Resolve(f, filepath.Join(dir, config.FileName), config.Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	s, err := New(r, nil)
	if err != nil {
		t.Fatal(err)
	}

	if over := s.override(); !strings.Contains(over, "pull_policy: build") || strings.Contains(over, "pull_policy: never") {
		t.Fatalf("default override should use pull_policy: build:\n%s", over)
	}
	s.NoBuild = true
	if over := s.override(); !strings.Contains(over, "pull_policy: never") || strings.Contains(over, "pull_policy: build") {
		t.Fatalf("NoBuild override should use pull_policy: never:\n%s", over)
	}
}

func TestOverrideEscapesDollarAndWrites0600(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "operator.yml"), "services:\n  identity:\n    url: http://identity:3000\nauthorizer:\n  mode: authzen\n")
	writeFile(t, filepath.Join(dir, ".env.local"), "OTEL_TOKEN=tok$1$2\n")

	f, err := config.Parse([]byte(`project_id: sec-ov
versions: {plat5: v0.21.0, auth: v0.4.2, operator: v0.10.0}
observability:
  mode: off
otel:
  endpoint: https://otlp.example.com
  headers:
    Authorization: "Bearer ${OTEL_TOKEN}"
operator:
  config: ./operator.yml
`))
	if err != nil {
		t.Fatal(err)
	}
	r, err := config.Resolve(f, filepath.Join(dir, config.FileName), config.Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	s, err := New(r, nil)
	if err != nil {
		t.Fatal(err)
	}

	if err := os.MkdirAll(s.Dir, 0o755); err != nil {
		t.Fatal(err)
	}
	overridePath := filepath.Join(s.Dir, "override.yml")
	if err := os.WriteFile(overridePath, []byte("old\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := s.Prepare(); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	st, err := os.Stat(overridePath)
	if err != nil {
		t.Fatal(err)
	}
	if perm := st.Mode().Perm(); perm != 0o600 {
		t.Fatalf("override.yml mode = %04o, want 0600", perm)
	}
	raw, err := os.ReadFile(overridePath)
	if err != nil {
		t.Fatal(err)
	}
	ov := string(raw)
	if !strings.Contains(ov, `OTEL_EXPORTER_OTLP_HEADERS: "Authorization=Bearer tok$$1$$2"`) {
		t.Fatalf("expected escaped $ in OTEL_EXPORTER_OTLP_HEADERS:\n%s", ov)
	}
}

func TestOverrideOperatorAuthorizerHostGateway(t *testing.T) {
	mk := func(t *testing.T, authzURL string) string {
		t.Helper()
		dir := t.TempDir()
		writeFile(t, filepath.Join(dir, "operator.yml"), "services:\n  identity:\n    url: http://identity:3000\nauthorizer:\n  mode: authzen\n")
		writeFile(t, filepath.Join(dir, ".env.local"), "OPERATOR_AUTHORIZER_URL="+authzURL+"\n")
		f, err := config.Parse([]byte(`project_id: op-hg
versions: {plat5: v0.21.0, auth: v0.4.2, operator: v0.10.0}
operator:
  config: ./operator.yml
`))
		if err != nil {
			t.Fatal(err)
		}
		r, err := config.Resolve(f, filepath.Join(dir, config.FileName), config.Overrides{})
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		s, err := New(r, nil)
		if err != nil {
			t.Fatal(err)
		}
		return s.override()
	}

	ovHost := mk(t, "http://host.docker.internal:3592")
	if !strings.Contains(ovHost, "  operator:\n") || !strings.Contains(ovHost, "    extra_hosts:\n      - \"host.docker.internal:host-gateway\"\n") {
		t.Fatalf("expected host.docker.internal extra_hosts on operator:\n%s", ovHost)
	}
	if strings.Contains(ovHost, "\n  identity:\n") {
		t.Fatalf("unexpected identity extra_hosts when only operator authorizer is on host:\n%s", ovHost)
	}

	ovContainer := mk(t, "http://cerbos:3592")
	if strings.Contains(ovContainer, "extra_hosts:") {
		t.Fatalf("did not expect extra_hosts for container-hosted operator authorizer:\n%s", ovContainer)
	}
}
