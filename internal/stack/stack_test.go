package stack

import (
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
	// Core still includes db-init.yml because audit-migrate depends on it for audit roles/schema.
	coreOnly := newStack(t, `versions: {plat5: v0.18.1}
modules: {auth: false, operator: false}
observability: {mode: off}
idp: {issuer: "https://idp.test", jwks_uri: "https://idp.test/jwks", audiences: [api]}
`)
	if got := strings.Join(coreOnly.Runner().Files, ","); got != "core.yml,db-init.yml,override.yml" {
		t.Fatalf("core-only files: %s", got)
	}
	if _, err := New(s.Config, []string{"grafana"}); err == nil {
		t.Fatal("unknown module must be an error")
	}
	if _, err := New(s.Config, []string{"auth"}); err == nil || !strings.Contains(err.Error(), "idp:") {
		t.Fatalf("excluding auth without an idp: must be an error, got %v", err)
	}
}

func TestEnvWiresLocalAuth(t *testing.T) {
	e := env(newStack(t, allOn))
	for k, want := range map[string]string{
		"GATEWAY_PORT":                "5400",
		"CONTROL_PLANE_PORT":          "5402",
		"PLAT5_VERSION":               "v0.7.0",
		"IDP_ISSUER":                  "http://localhost:5401",
		"IDP_JWKS_URI":                "http://auth:5000/.well-known/jwks.json",
		"IDP_AUDIENCES":               "plat5",
		"AUTH_REDIRECT_URIS":          "http://localhost:3001/callback",
		"IDP_SUBJECT_CLAIM":           "sub",
		"IDP_NAME_CLAIMS":             "name,preferred_username",
		"OTEL_EXPORTER_OTLP_ENDPOINT": "http://alloy:4318",
		"AUTH_DEV_USERS":              "dev@example.com:password",
	} {
		if e[k] != want {
			t.Errorf("%s = %q, want %q", k, e[k], want)
		}
	}
}

func TestEnvWithOwnIdP(t *testing.T) {
	s := newStack(t, `versions: {plat5: v0.8.0}
modules: {auth: false, operator: false}
observability: {mode: off}
idp: {issuer: "https://idp.test", jwks_uri: "https://idp.test/jwks", audiences: [api]}
`)
	e := env(s)
	if e["IDP_ISSUER"] != "https://idp.test" || e["IDP_SUBJECT_CLAIM"] != "sub" || e["IDP_NAME_CLAIMS"] != "name,preferred_username" || e["OTEL_EXPORTER_OTLP_ENDPOINT"] != "" {
		t.Fatalf("%v", e)
	}

	// Explicit empty name_claims emits "" to disable name seeding.
	s = newStack(t, `versions: {plat5: v0.8.0}
modules: {auth: false, operator: false}
observability: {mode: off}
idp: {issuer: "https://idp.test", jwks_uri: "https://idp.test/jwks", audiences: [api], name_claims: []}
`)
	if got := env(s)["IDP_NAME_CLAIMS"]; got != "" {
		t.Fatalf("empty name_claims: got %q, want empty", got)
	}

	// Custom name_claims joins entries with commas.
	s = newStack(t, `versions: {plat5: v0.8.0}
modules: {auth: false, operator: false}
observability: {mode: off}
idp: {issuer: "https://idp.test", jwks_uri: "https://idp.test/jwks", audiences: [api], name_claims: [given_name, nickname]}
`)
	if got := env(s)["IDP_NAME_CLAIMS"]; got != "given_name,nickname" {
		t.Fatalf("custom name_claims: got %q", got)
	}
}

func TestOverride(t *testing.T) {
	s := newStack(t, allOn+"source: {plat5: ../plat5, auth: ../auth}\notel: {endpoint: \"http://host.docker.internal:4318\"}\n")
	s.OnHost = []string{"web", "api"}
	o := s.override()
	for _, want := range []string{
		"auth-theme.json:/config/theme.json:ro",
		"image: plat5-source/gateway:demo",
		"image: plat5-source/auth:demo",
		"additional_contexts:\n        schema: \"" + filepath.Join(s.Config.Dir, "../plat5/schema") + "\"",
		"host.docker.internal:host-gateway",
		"      - \"api:host-gateway\"\n      - \"web:host-gateway\"\n",
	} {
		if !strings.Contains(o, want) {
			t.Errorf("override missing %q:\n%s", want, o)
		}
	}
	// Both gateway and operator get host aliases when running -x app.
	if strings.Count(o, "      - \"api:host-gateway\"\n      - \"web:host-gateway\"\n") != 2 {
		t.Errorf("want host aliases on both gateway and operator:\n%s", o)
	}
	// Only the control plane compiles the schema in.
	if strings.Count(o, "additional_contexts:") != 1 {
		t.Errorf("want the schema context on the control plane only:\n%s", o)
	}
	// Each service appears once: a duplicate key is invalid YAML.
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

func TestGatewayOverridesAndCORS(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	yml := allOn + `gateway:
  scope_claim: scope
  audit_mode: async
  rate_limit_enabled: false
  upstream_signing: true
  cors_allowed_headers: ["X-Custom"]
`
	f, err := config.Parse([]byte(yml))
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
	if e["CORS_ALLOWED_HEADERS"] != "X-Custom" {
		t.Errorf("CORS_ALLOWED_HEADERS = %q, want X-Custom", e["CORS_ALLOWED_HEADERS"])
	}
	ov := s.override()
	for _, want := range []string{
		`AUTH_SCOPE_CLAIM: "scope"`,
		`AUDIT_MODE: "async"`,
		`RATE_LIMIT_ENABLED: "false"`,
		`UPSTREAM_SIGNING_KEY: "`,
	} {
		if !strings.Contains(ov, want) {
			t.Errorf("override missing %s:\n%s", want, ov)
		}
	}
	if strings.Count(ov, `UPSTREAM_SIGNING_KEY: "`) != 2 {
		t.Errorf("want UPSTREAM_SIGNING_KEY on both gateway and operator:\n%s", ov)
	}
	appEnv := strings.Join(s.AppEnv(), " ")
	if !strings.Contains(appEnv, "PLAT5_UPSTREAM_SIGNING_PUBLIC_KEY=") {
		t.Errorf("app env missing PLAT5_UPSTREAM_SIGNING_PUBLIC_KEY: %s", appEnv)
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
	for name, s := range map[string]*Stack{
		"all":          newStack(t, allOn+"source: {plat5: ../plat5}\n"),
		"core":         newStack(t, allOn, "observability"),
		"no-operator":  newStack(t, allOn, "operator"),
		"operator-src": newStack(t, allOn+"source: {operator: ../operator, auth: ../auth}\n"),
		"own-idp-no-name": newStack(t, `versions: {plat5: v0.8.0}
modules: {auth: false, operator: false}
observability: {mode: off}
idp: {issuer: "https://idp.test", jwks_uri: "https://idp.test/jwks", audiences: [api], name_claims: []}
`),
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

// withConsole is allOn with the operator console, in a project dir whose route
// file and console compose file exist.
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

// The operator module: its ports, the operator IdP's allowlists from the
// console's origin, its dev login, and its pin.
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

// -x operator and modules.operator: false run none of it, and leave the
// console's services out of the app.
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
	writeFile(t, filepath.Join(s.Config.Dir, "operator.yml"), "services:\n  api: {}\n")
	if err := s.CheckOperator(); err == nil || !strings.Contains(err.Error(), "services.api.url") {
		t.Fatalf("missing url: %v", err)
	}
	writeFile(t, filepath.Join(s.Config.Dir, "operator.yml"), "services:\n  api: {url: http://api:3000}\nauthorizer: {mode: disabled}\n")
	if err := s.CheckOperator(); err != nil {
		t.Fatalf("valid config: %v", err)
	}
	// OperatorConfigChanged: false before first Prepare, false when unchanged, true after edit.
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

// The override mounts operator.yml as the gateway's CONFIG_FILE, labels
// it with the file's hash so a changed config recreates the gateway, themes the
// operator IdP, and builds operator's images from a checkout.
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

// The generated compose project runs operator as operator's compose does: the
// route file mounted, identity on Plat5's network, the operator IdP's issuer,
// and operator-audit on the shared Postgres's operator database.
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
		"CONFIG_FILE":            "/etc/operator/operator.yml",
		"IDENTITY_URL":           "http://identity:3000",
		"AUTH_ISSUER":            "http://localhost:5411",
		"AUTH_ALLOWED_AUDIENCES": "operator-console",
		"CORS_ALLOWED_ORIGINS":   "http://localhost:5412",
		"AUDIT_URL":              "http://operator-audit:8005",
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
	if auth["PUBLIC_ISSUER_URL"] != "http://localhost:5411" || auth["AUTH_ALLOWED_REDIRECT_URIS"] != "http://localhost:5412/callback" || auth["AUTH_TOKEN_EMAIL"] != "true" || auth["AUTH_THEME_FILE"] != "/config/theme.json" {
		t.Errorf("operator-auth: %v", auth)
	}
}

// appProject is the compose project docker compose runs r as, from its own
// config: what its containers, volumes and images are named after.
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
	// The app's env, and no COMPOSE_PROJECT_NAME from the shell running the test.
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

// appIn is a project in parent/folder with an app compose file, and plat5.local.yml's
// project_id line (empty: the default id).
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

// Two folders with the same name and different ids run separate app projects,
// each named after its id, from plat5.local.yml's file and an earlier start's alike.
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

// A project on the default id keeps the app project compose names its folder's
// file without -p, whatever the folder's name.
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
	s := newStack(t, `project_id: ext
versions: {plat5: v0.18.0, operator: v0.9.0}
modules: {auth: false}
infra: {compose: ./docker-compose.infra.yml}
idp:
  issuer: https://acme.us.auth0.com/
  jwks_uri: https://acme.us.auth0.com/.well-known/jwks.json
  audiences: [https://api.acme.com]
  client_id: spa-client
  subject_claim: sub
operator:
  config: ./operator.yml
  idp:
    issuer: https://acme.okta.com/oauth2/default
    jwks_uri: https://acme.okta.com/oauth2/default/v1/keys
    audiences: [plat5-operator]
    client_id: op-client
observability:
  mode: alloy-only
otel:
  endpoint: https://otlp.grafana.net/otlp
  headers:
    Authorization: "Basic abc"
`)
	if s.HasLocalOperatorAuth() {
		t.Fatal("external operator.idp must disable local operator-auth")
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
		t.Fatalf("external operator.idp should not claim operator_auth port: %v", s.Ports())
	}
	e := env(s)
	for k, want := range map[string]string{
		"OPERATOR_AUTH_ISSUER":      "https://acme.okta.com/oauth2/default",
		"OPERATOR_AUTH_JWKS_URI":    "https://acme.okta.com/oauth2/default/v1/keys",
		"OPERATOR_AUTH_AUDIENCES":   "plat5-operator",
		"OPERATOR_AUTH_ID_CLAIM":    "sub",
		"OPERATOR_AUTH_EMAIL_CLAIM": "email",
		"REMOTE_OTLP_ENDPOINT":      "https://otlp.grafana.net/otlp",
		"REMOTE_OTLP_HEADERS_JSON":  `{"Authorization":"Basic abc"}`,
	} {
		if e[k] != want {
			t.Errorf("env %s = %q, want %q", k, e[k], want)
		}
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

func TestOverrideInjectsOperatorAuthorizerTokenEnv(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "operator.yml"), `services:
  identity:
    url: http://identity:3000
authorizer:
  mode: authzen
  url: https://pdp.example.com
  token_env: OPERATOR_AUTHORIZER_TOKEN
`)
	writeFile(t, filepath.Join(dir, ".env.local"), "OPERATOR_AUTHORIZER_TOKEN=from-dotenv-secret\n")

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

	// From .env.local when not set in process env.
	over := s.override()
	if !strings.Contains(over, `OPERATOR_AUTHORIZER_TOKEN: "from-dotenv-secret"`) {
		t.Fatalf("expected OPERATOR_AUTHORIZER_TOKEN from .env.local in override:\n%s", over)
	}

	// Process env wins over .env.local.
	t.Setenv("OPERATOR_AUTHORIZER_TOKEN", "from-process-env")
	over2 := s.override()
	if !strings.Contains(over2, `OPERATOR_AUTHORIZER_TOKEN: "from-process-env"`) {
		t.Fatalf("expected process env override for OPERATOR_AUTHORIZER_TOKEN:\n%s", over2)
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
idp:
  issuer: https://idp.example.com
  jwks_uri: https://idp.example.com/jwks
  audiences: [api]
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
	writeFile(t, filepath.Join(dir, "operator.yml"), `services:
  identity:
    url: http://identity:3000
authorizer:
  mode: authzen
  url: https://pdp.example.com
  token_env: OPERATOR_AUTHORIZER_TOKEN
`)
	writeFile(t, filepath.Join(dir, ".env.local"), "OPERATOR_AUTHORIZER_TOKEN=p@ss$word${RAW}\nOTEL_TOKEN=tok$1$2\n")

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

	// Pre-create override.yml with loose 0644 perms to verify Prepare tightens it to 0600.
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
	if !strings.Contains(ov, `OPERATOR_AUTHORIZER_TOKEN: "p@ss$$word$${RAW}"`) {
		t.Fatalf("expected escaped $ in OPERATOR_AUTHORIZER_TOKEN:\n%s", ov)
	}
	if !strings.Contains(ov, `OTEL_EXPORTER_OTLP_HEADERS: "Authorization=Bearer tok$$1$$2"`) {
		t.Fatalf("expected escaped $ in OTEL_EXPORTER_OTLP_HEADERS:\n%s", ov)
	}
}

func TestOverrideOperatorAuthorizerHostGateway(t *testing.T) {
	mk := func(t *testing.T, authzURL string) string {
		t.Helper()
		dir := t.TempDir()
		writeFile(t, filepath.Join(dir, "operator.yml"), "services:\n  identity:\n    url: http://identity:3000\nauthorizer:\n  mode: authzen\n  url: "+authzURL+"\n")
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
	if strings.Contains(ovHost, "\n  gateway:\n") || strings.Contains(ovHost, "\n  identity:\n") {
		t.Fatalf("unexpected gateway/identity extra_hosts when only operator authorizer is on host:\n%s", ovHost)
	}

	ovContainer := mk(t, "http://cerbos:3592")
	if strings.Contains(ovContainer, "extra_hosts:") {
		t.Fatalf("did not expect extra_hosts for container-hosted operator authorizer:\n%s", ovContainer)
	}
}
