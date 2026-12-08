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

const allOn = `project_id: demo
versions: {plat5: v0.7.0, auth: v0.2.0, operator: v0.5.0}
app: {web: "http://localhost:3001"}
operator: {config: ./operator.yml}
`

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func buildStack(t *testing.T, dir, yml string, exclude ...string) *Stack {
	t.Helper()
	if dir == "" {
		dir = t.TempDir()
	}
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

func mustOverride(t *testing.T, s *Stack) string {
	t.Helper()
	ov, err := s.override()
	if err != nil {
		t.Fatalf("override(): %v", err)
	}
	return ov
}

func envMap(pairs []string) map[string]string {
	m := make(map[string]string, len(pairs))
	for _, kv := range pairs {
		k, v, _ := strings.Cut(kv, "=")
		m[k] = v
	}
	return m
}

func needCompose(t *testing.T) {
	t.Helper()
	if err := exec.Command("docker", "compose", "version").Run(); err != nil {
		t.Skip("docker compose not available")
	}
}

func TestModulesAndExclude(t *testing.T) {
	s := buildStack(t, "", allOn)
	if strings.Join(s.Modules, ",") != "auth,observability,operator" {
		t.Fatalf("%v", s.Modules)
	}
	if got := strings.Join(s.Runner().Files, ","); got != "core.yml,db-init.yml,auth.yml,observability.yml,operator.yml,operator-auth.yml,override.yml" {
		t.Fatalf("files: %s", got)
	}
	s = buildStack(t, "", allOn, "observability")
	if got := strings.Join(s.Runner().Files, ","); got != "core.yml,db-init.yml,auth.yml,operator.yml,operator-auth.yml,override.yml" {
		t.Fatalf("files without obs: %s", got)
	}
	coreOnly := buildStack(t, "", "versions: {plat5: v0.18.1}\nmodules: {auth: false, operator: false}\nobservability: {mode: off}\nidp_config: ./idp.yml\n")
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

func TestEnvAndOverrideWireLocalAuthAndAlloyScope(t *testing.T) {
	s := buildStack(t, "", allOn)
	e := envMap(s.Env())
	for k, want := range map[string]string{
		"GATEWAY_PORT":                "5400",
		"CONTROL_PLANE_PORT":          "5402",
		"PLAT5_VERSION":               "v0.7.0",
		"AUTH_CLIENTS":                "plat5",
		"AUTH_REDIRECT_URIS":          "http://localhost:3001/callback",
		"OTEL_EXPORTER_OTLP_ENDPOINT": "http://alloy:4318",
		"AUTH_DEV_USERS":              "dev@example.com:password",
		"SECRET_BRAND":                "plat5",
		"PLAT5_LOG_PROJECTS":          `^(plat5-demo|demo|demo-infra)$`,
	} {
		if e[k] != want {
			t.Errorf("%s = %q, want %q", k, e[k], want)
		}
	}
	ov := mustOverride(t, s)
	for _, want := range []string{
		"AUTH_ISSUER: http://localhost:5401",
		"AUTH_JWKS_URI: http://auth:5000/.well-known/jwks.json",
		"AUTH_ALLOWED_AUDIENCES: plat5",
		"AUTH_SUBJECT_CLAIM: sub",
		"AUTH_NAME_CLAIMS: name,preferred_username",
		"type: bind",
		"target: /config/theme.json",
	} {
		if !strings.Contains(ov, want) {
			t.Errorf("override missing %q:\n%s", want, ov)
		}
	}
	if strings.Contains(ov, "IDP_CONFIG_FILE") {
		t.Errorf("local auth override must not set IDP_CONFIG_FILE:\n%s", ov)
	}
}

// Multi-client auth.clients emits AUTH_CLIENTS_FILE matching auth's strict JSON
// schema and clears flat AUTH_CLIENTS / AUTH_REDIRECT_URIS (C4-1, Q-3).
func TestMultiClientAuthEmitsClientsFileContract(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "operator.yml"), "services: {}\n")
	s := buildStack(t, dir, allOn+"auth:\n  clients: [mobile-app]\n  redirect_uris: [http://localhost:8080/cb]\n")
	if !s.UsesMultiClientAuthFile() {
		t.Fatal("expected UsesMultiClientAuthFile=true for 2 clients")
	}
	if err := s.Prepare(); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	e := envMap(s.Env())
	if e["AUTH_CLIENTS"] != "" || e["AUTH_REDIRECT_URIS"] != "" {
		t.Fatalf("multi-client mode must clear flat AUTH_CLIENTS/AUTH_REDIRECT_URIS: %q %q", e["AUTH_CLIENTS"], e["AUTH_REDIRECT_URIS"])
	}
	ov := mustOverride(t, s)
	if !strings.Contains(ov, "AUTH_CLIENTS_FILE: /config/auth-clients.json") || !strings.Contains(ov, "target: /config/auth-clients.json") {
		t.Fatalf("override missing AUTH_CLIENTS_FILE mount:\n%s", ov)
	}
	raw, err := os.ReadFile(filepath.Join(s.Dir, "auth-clients.json"))
	if err != nil {
		t.Fatalf("read auth-clients.json: %v", err)
	}
	var clients []AuthClientEntry
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&clients); err != nil {
		t.Fatalf("decode auth-clients.json strictly: %v", err)
	}
	if len(clients) != 2 || clients[0].ID != "plat5" || clients[1].ID != "mobile-app" {
		t.Fatalf("unexpected clients: %+v", clients)
	}
	for _, cl := range clients {
		if len(cl.RedirectURIs) != 2 || len(cl.Audiences) != 1 || cl.Audiences[0] != cl.ID {
			t.Fatalf("invalid client entry: %+v", cl)
		}
	}
}

func TestOverrideWithIDPConfigFile(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "idp.yml"), "issuers:\n  - name: auth0\n    issuer: https://idp.test\n    jwks_uri: https://idp.test/jwks\n    audiences: [api]\n")
	s := buildStack(t, dir, "versions: {plat5: v0.8.0}\nmodules: {auth: false, operator: false}\nobservability: {mode: off}\nidp_config: ./idp.yml\n")
	if err := s.Prepare(); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	ov := mustOverride(t, s)
	if !strings.Contains(ov, "IDP_CONFIG_FILE: /config/idp.yml") || !strings.Contains(ov, "source: "+filepath.Join(dir, "idp.yml")) {
		t.Fatalf("expected long-syntax IDP_CONFIG_FILE mount in override:\n%s", ov)
	}
	if strings.Contains(ov, "AUTH_ISSUER:") || strings.Contains(ov, "AUTH_JWKS_URI:") {
		t.Fatalf("IDP_CONFIG_FILE mode must not emit single-issuer AUTH_* vars:\n%s", ov)
	}
}

func TestOverrideSourceBuildsAndHostAliases(t *testing.T) {
	s := buildStack(t, "", allOn+"source: {plat5: ../plat5, auth: ../auth}\notel: {endpoint: \"http://host.docker.internal:4318\"}\n")
	s.OnHost = []string{"web", "api"}
	o := mustOverride(t, s)
	plat5Dir := filepath.Join(s.Config.Dir, "../plat5")
	for _, want := range []string{
		"target: /config/theme.json",
		"image: plat5-source/control-plane:demo",
		"image: plat5-source/gateway:demo",
		"image: plat5-source/identity:demo",
		"image: plat5-source/audit:demo",
		"image: plat5-source/auth:demo",
		"plat5: " + plat5Dir,
		"host.docker.internal:host-gateway",
		"- api:host-gateway",
		"- web:host-gateway",
	} {
		if !strings.Contains(o, want) {
			t.Errorf("override missing %q:\n%s", want, o)
		}
	}
	if !s.Builds() || envMap(s.Env())["PLAT5_VERSION"] != "source" {
		t.Fatal("source checkouts build")
	}
}

// Secrets (UPSTREAM_SIGNING_KEY, OPERATOR_UPSTREAM_SIGNING_KEY, ADMIN_TOKEN,
// OTEL_EXPORTER_OTLP_HEADERS) must NEVER appear in override.yml or AppEnv/InfraEnv (C4-5, S-2).
func TestSecretsStayOutOfOverrideAndAppEnv(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "operator.yml"), "services: {}\n")
	custSeed := make([]byte, ed25519.SeedSize)
	opSeed := make([]byte, ed25519.SeedSize)
	for i := range custSeed {
		custSeed[i] = byte(i + 1)
		opSeed[i] = byte(i + 101)
	}
	custB64 := base64.RawURLEncoding.EncodeToString(custSeed)
	opB64 := base64.RawURLEncoding.EncodeToString(opSeed)

	writeFile(t, filepath.Join(dir, ".env.local"),
		"AUTH_SCOPE_CLAIM=scope\n"+
			"AUDIT_MODE=async\n"+
			"OTEL_TOKEN=tok$1$2\n"+
			"UPSTREAM_SIGNING_KEY="+custB64+"\n"+
			"UPSTREAM_SIGNING_KEY_ID=cust-k1\n"+
			"OPERATOR_UPSTREAM_SIGNING_KEY="+opB64+"\n"+
			"OPERATOR_UPSTREAM_SIGNING_KEY_ID=op-k1\n"+
			"ADMIN_TOKEN=super-secret-admin\n",
	)
	s := buildStack(t, dir, allOn+"observability:\n  mode: off\notel:\n  endpoint: https://otlp.example.com\n  headers:\n    Authorization: \"Bearer ${OTEL_TOKEN}\"\n")
	if err := s.Prepare(); err != nil {
		t.Fatalf("Prepare: %v", err)
	}

	// State dir 0700 and override.yml 0600.
	overridePath := filepath.Join(s.Dir, "override.yml")
	st, err := os.Stat(overridePath)
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("override.yml perm = %v err = %v, want 0600", st.Mode(), err)
	}
	dst, err := os.Stat(filepath.Dir(s.Dir))
	if err != nil || dst.Mode().Perm() != 0o700 {
		t.Fatalf("project state dir perm = %v err = %v, want 0700", dst.Mode(), err)
	}

	// override.yml must contain NO plaintext signing keys or OTLP auth headers!
	rawOv, _ := os.ReadFile(overridePath)
	ov := string(rawOv)
	for _, forbidden := range []string{custB64, opB64, "tok$1$2", "OTEL_EXPORTER_OTLP_HEADERS", "UPSTREAM_SIGNING_KEY"} {
		if strings.Contains(ov, forbidden) {
			t.Errorf("secret %q leaked into override.yml:\n%s", forbidden, ov)
		}
	}

	// Stack Env carries per-plane keys, derived public verification keys (for
	// identity, audit, operator-audit), and percent-encoded OTLP headers for
	// compose interpolation.
	e := envMap(s.Env())
	if e["UPSTREAM_SIGNING_KEY"] != custB64 || e["UPSTREAM_SIGNING_KEY_ID"] != "cust-k1" {
		t.Errorf("customer signing env wrong: %q %q", e["UPSTREAM_SIGNING_KEY"], e["UPSTREAM_SIGNING_KEY_ID"])
	}
	if e["OPERATOR_UPSTREAM_SIGNING_KEY"] != opB64 || e["OPERATOR_UPSTREAM_SIGNING_KEY_ID"] != "op-k1" {
		t.Errorf("operator signing env wrong: %q %q", e["OPERATOR_UPSTREAM_SIGNING_KEY"], e["OPERATOR_UPSTREAM_SIGNING_KEY_ID"])
	}
	if !strings.HasPrefix(e["UPSTREAM_SIGNING_PUBLIC_KEYS"], "cust-k1=") || !strings.HasPrefix(e["OPERATOR_SIGNING_PUBLIC_KEYS"], "op-k1=") {
		t.Errorf("stack Env missing derived kid-prefixed public keys: cust=%q op=%q", e["UPSTREAM_SIGNING_PUBLIC_KEYS"], e["OPERATOR_SIGNING_PUBLIC_KEYS"])
	}
	if e["OTEL_EXPORTER_OTLP_HEADERS"] != "Authorization=Bearer%20tok$1$2" {
		t.Errorf("OTEL_EXPORTER_OTLP_HEADERS = %q", e["OTEL_EXPORTER_OTLP_HEADERS"])
	}

	// Explicit rotation overrides for *_SIGNING_PUBLIC_KEYS in process env must not be clobbered.
	t.Setenv("UPSTREAM_SIGNING_PUBLIC_KEYS", "old=AAA,cust-k1=BBB")
	t.Setenv("OPERATOR_SIGNING_PUBLIC_KEYS", "op-old=CCC,op-k1=DDD")
	eRot := envMap(s.Env())
	if eRot["UPSTREAM_SIGNING_PUBLIC_KEYS"] != "old=AAA,cust-k1=BBB" || eRot["OPERATOR_SIGNING_PUBLIC_KEYS"] != "op-old=CCC,op-k1=DDD" {
		t.Errorf("stack Env clobbered explicit public key rotation overrides: cust=%q op=%q", eRot["UPSTREAM_SIGNING_PUBLIC_KEYS"], eRot["OPERATOR_SIGNING_PUBLIC_KEYS"])
	}
	// Reset rotation overrides before checking AppEnv/InfraEnv default derivation below.
	t.Setenv("UPSTREAM_SIGNING_PUBLIC_KEYS", "")
	t.Setenv("OPERATOR_SIGNING_PUBLIC_KEYS", "")

	// AppEnv and InfraEnv strip private signing keys and ADMIN_TOKEN, exposing only public keys.
	for name, m := range map[string]map[string]string{
		"AppEnv":   envMap(s.AppEnv()),
		"InfraEnv": envMap(s.InfraEnv()),
	} {
		for _, secret := range []string{"UPSTREAM_SIGNING_KEY", "OPERATOR_UPSTREAM_SIGNING_KEY", "ADMIN_TOKEN"} {
			if _, leaked := m[secret]; leaked {
				t.Errorf("%s leaked secret %s", name, secret)
			}
		}
		if m["PLAT5_UPSTREAM_SIGNING_PUBLIC_KEY"] == "" || m["PLAT5_OPERATOR_SIGNING_PUBLIC_KEY"] == "" {
			t.Errorf("%s missing derived public keys: %+v", name, m)
		}
		if !strings.HasPrefix(m["UPSTREAM_SIGNING_PUBLIC_KEYS"], "cust-k1=") || !strings.HasPrefix(m["OPERATOR_SIGNING_PUBLIC_KEYS"], "op-k1=") {
			t.Errorf("%s missing kid-prefixed public keys: %q %q", name, m["UPSTREAM_SIGNING_PUBLIC_KEYS"], m["OPERATOR_SIGNING_PUBLIC_KEYS"])
		}
	}
}

func TestAppServicesAndNetworkModeSkip(t *testing.T) {
	s := buildStack(t, "", allOn)
	networks := map[string][]string{"api": {"default"}, "sidecar": {"default"}, "db": {"default"}}
	netModes := map[string]string{"sidecar": "host"}
	got, err := s.appServices(networks, netModes, []string{"api", "sidecar", "identity", "billing", "api"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, ",") != "api" {
		t.Fatalf("joined: %v (expected sidecar skipped)", got)
	}
	if _, err := s.appServices(map[string][]string{"gateway": nil}, nil, []string{"gateway"}); err == nil {
		t.Fatal("a service named like a Plat5 one must not join")
	}
}

func TestAppOverrideYAML(t *testing.T) {
	networks := map[string][]string{"api": {"backend", "default"}, "web": nil}
	got, err := appOverride("plat5-demo", []string{"api"}, networks)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"api:", "backend: {}", "default: {}", "plat5-stack: {}", "name: plat5-demo_plat5", "external: true"} {
		if !strings.Contains(got, want) {
			t.Fatalf("override missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "web:") {
		t.Fatalf("web must not join:\n%s", got)
	}
}

func withConsole(t *testing.T, extra string, exclude ...string) *Stack {
	t.Helper()
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "operator.yml"), "services: {}\n")
	writeFile(t, filepath.Join(dir, "operator-console", "docker-compose.yml"), "services:\n  operator-console:\n    image: busybox\n")
	yml := strings.Replace(allOn, "operator: {config: ./operator.yml}\n",
		"operator:\n  config: ./operator.yml\n  console: {compose: ./operator-console/docker-compose.yml, web: \"http://localhost:5412\"}\n", 1) + extra
	return buildStack(t, dir, yml, exclude...)
}

func TestOperatorAndCheckOperator(t *testing.T) {
	s := withConsole(t, "")
	if err := s.CheckOperator(); err != nil {
		t.Fatal(err)
	}
	if err := s.Prepare(); err != nil {
		t.Fatal(err)
	}
	if s.OperatorConfigChanged() {
		t.Fatal("unchanged config should not report changed")
	}
	writeFile(t, filepath.Join(s.Config.Dir, "operator.yml"), "services:\n  api: {url: http://api:4000}\n")
	if !s.OperatorConfigChanged() {
		t.Fatal("modified config should report changed")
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
}

func TestOperatorOffAndNoBuildPolicy(t *testing.T) {
	for name, s := range map[string]*Stack{
		"-x operator":      withConsole(t, "", "operator"),
		"modules.operator": withConsole(t, "modules: {operator: false}\n"),
	} {
		if s.Has("operator") || strings.Contains(mustOverride(t, s), "operator") {
			t.Errorf("%s: operator should be excluded", name)
		}
	}

	dir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(dir, "plat5"), 0o755)
	s := buildStack(t, dir, "project_id: nobuild\nmodules: {auth: false, operator: false}\nidp_config: ./idp.yml\nsource: {plat5: ./plat5}\n")
	if ov := mustOverride(t, s); !strings.Contains(ov, "pull_policy: build") {
		t.Fatalf("want pull_policy: build:\n%s", ov)
	}
	s.NoBuild = true
	if ov := mustOverride(t, s); !strings.Contains(ov, "pull_policy: never") {
		t.Fatalf("want pull_policy: never:\n%s", ov)
	}
}

func TestComposeConfigValidation(t *testing.T) {
	needCompose(t)
	custSeed := make([]byte, ed25519.SeedSize)
	opSeed := make([]byte, ed25519.SeedSize)
	for i := range custSeed {
		custSeed[i] = byte(i + 11)
		opSeed[i] = byte(i + 71)
	}
	t.Setenv("UPSTREAM_SIGNING_KEY", base64.RawURLEncoding.EncodeToString(custSeed))
	t.Setenv("UPSTREAM_SIGNING_KEY_ID", "cust-k2")
	t.Setenv("OPERATOR_UPSTREAM_SIGNING_KEY", base64.RawURLEncoding.EncodeToString(opSeed))
	t.Setenv("OPERATOR_UPSTREAM_SIGNING_KEY_ID", "op-k2")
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
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("docker compose config: %v\n%s", err, out)
	}
	var cfg struct {
		Services map[string]struct {
			Environment map[string]string `json:"environment"`
			Ports       []struct {
				HostIP    string `json:"host_ip"`
				Target    int    `json:"target"`
				Published string `json:"published"`
			} `json:"ports"`
		} `json:"services"`
	}
	if err := json.Unmarshal(out, &cfg); err != nil {
		t.Fatal(err)
	}
	if got := cfg.Services["operator-auth"].Environment["DATABASE_URL"]; !strings.Contains(got, "operator_auth_app:operator_auth_app@postgres:5432/operator_auth?") {
		t.Fatalf("operator-auth must use isolated operator_auth_app role: %q", got)
	}
	if ports := cfg.Services["gateway"].Ports; len(ports) != 1 || ports[0].HostIP != "127.0.0.1" {
		t.Fatalf("gateway must bind 127.0.0.1 by default: %+v", ports)
	}
	for _, svc := range []string{"identity", "audit"} {
		env := cfg.Services[svc].Environment
		if !strings.HasPrefix(env["UPSTREAM_SIGNING_PUBLIC_KEYS"], "cust-k2=") {
			t.Fatalf("%s missing UPSTREAM_SIGNING_PUBLIC_KEYS: %q", svc, env["UPSTREAM_SIGNING_PUBLIC_KEYS"])
		}
		if !strings.HasPrefix(env["OPERATOR_SIGNING_PUBLIC_KEYS"], "op-k2=") {
			t.Fatalf("%s missing OPERATOR_SIGNING_PUBLIC_KEYS: %q", svc, env["OPERATOR_SIGNING_PUBLIC_KEYS"])
		}
	}
	if got := cfg.Services["operator-audit"].Environment["OPERATOR_SIGNING_PUBLIC_KEYS"]; !strings.HasPrefix(got, "op-k2=") {
		t.Fatalf("operator-audit missing OPERATOR_SIGNING_PUBLIC_KEYS: %q", got)
	}
	// Multi-client compose config also validates cleanly!
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "operator.yml"), "services: {}\n")
	sMulti := buildStack(t, dir, allOn+"auth:\n  clients: [mobile]\n")
	if err := sMulti.Prepare(); err != nil {
		t.Fatal(err)
	}
	rm := sMulti.Runner()
	mArgs := []string{"compose", "-p", rm.ProjectName, "--project-directory", rm.Dir}
	for _, f := range rm.Files {
		mArgs = append(mArgs, "-f", f)
	}
	mCmd := exec.Command("docker", append(mArgs, "config", "--quiet")...)
	mCmd.Dir = rm.Dir
	mCmd.Env = append(os.Environ(), rm.Env...)
	if out, err := mCmd.CombinedOutput(); err != nil {
		t.Fatalf("multi-client docker compose config: %v\n%s", err, out)
	}
}

func TestAppProjectName(t *testing.T) {
	needCompose(t)
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "docker-compose.yml"), "services:\n  api:\n    image: busybox\n")
	s := buildStack(t, dir, "project_id: a-app\nversions: {plat5: v0.7.0, auth: v0.2.0}\napp: {compose: ./docker-compose.yml}\nmodules: {operator: false}\n")
	r := *s.AppRunner()
	if r.ProjectName != "a-app" {
		t.Fatalf("project name = %q", r.ProjectName)
	}
	_ = compose.Runner(r)
}

func TestAppAndInfraRunnerStripProcessEnvSecrets(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "operator.yml"), "services: {}\n")
	writeFile(t, filepath.Join(dir, "docker-compose.yml"), "services:\n  api:\n    image: busybox\n")
	writeFile(t, filepath.Join(dir, "docker-compose.infra.yml"), "services:\n  pdp:\n    image: busybox\n")

	custSeed := make([]byte, ed25519.SeedSize)
	for i := range custSeed {
		custSeed[i] = byte(i + 7)
	}
	custB64 := base64.RawURLEncoding.EncodeToString(custSeed)

	// Export every platform secret in the caller's process environment (os.Environ()).
	t.Setenv("UPSTREAM_SIGNING_KEY", custB64)
	t.Setenv("OPERATOR_UPSTREAM_SIGNING_KEY", custB64)
	t.Setenv("ADMIN_TOKEN", "proc-admin-secret")
	t.Setenv("PLAT5_TOKEN", "proc-plat5-token")
	t.Setenv("AUTH_KEY_ENCRYPTION_KEY", "proc-auth-enc-key")
	t.Setenv("GRAFANA_CLOUD_OTLP_AUTH", "proc-grafana-basic")
	t.Setenv("AUTHORIZER_TOKEN", "proc-authz-tok")
	t.Setenv("OPERATOR_AUTHORIZER_TOKEN", "proc-op-authz-tok")
	t.Setenv("APP_CUSTOM_VAR", "safe-value")

	yml := strings.Replace(allOn, `app: {web: "http://localhost:3001"}`, "app:\n  compose: ./docker-compose.yml\n  web: http://localhost:3001", 1) + "infra:\n  compose: ./docker-compose.infra.yml\n"
	s := buildStack(t, dir, yml)

	// AppRunner must strip ALL 8 platform secrets from os.Environ() before invoking docker compose.
	appEff := envMap(s.AppRunner().EffectiveEnv())
	for _, secret := range []string{
		"UPSTREAM_SIGNING_KEY",
		"OPERATOR_UPSTREAM_SIGNING_KEY",
		"ADMIN_TOKEN",
		"PLAT5_TOKEN",
		"AUTH_KEY_ENCRYPTION_KEY",
		"GRAFANA_CLOUD_OTLP_AUTH",
		"AUTHORIZER_TOKEN",
		"OPERATOR_AUTHORIZER_TOKEN",
	} {
		if v, leaked := appEff[secret]; leaked {
			t.Errorf("AppRunner EffectiveEnv leaked %s=%q from os.Environ()", secret, v)
		}
	}
	if appEff["APP_CUSTOM_VAR"] != "safe-value" {
		t.Errorf("AppRunner EffectiveEnv dropped non-secret APP_CUSTOM_VAR: %q", appEff["APP_CUSTOM_VAR"])
	}
	if appEff["PLAT5_UPSTREAM_SIGNING_PUBLIC_KEY"] == "" {
		t.Errorf("AppRunner EffectiveEnv missing derived public signing key")
	}

	// InfraRunner strips core platform secrets (signing keys, admin/CLI tokens, OTLP auth),
	// while keeping AUTHORIZER_TOKEN / OPERATOR_AUTHORIZER_TOKEN available for local infra PDPs.
	infraEff := envMap(s.InfraRunner().EffectiveEnv())
	for _, secret := range []string{
		"UPSTREAM_SIGNING_KEY",
		"OPERATOR_UPSTREAM_SIGNING_KEY",
		"ADMIN_TOKEN",
		"PLAT5_TOKEN",
		"AUTH_KEY_ENCRYPTION_KEY",
		"GRAFANA_CLOUD_OTLP_AUTH",
	} {
		if v, leaked := infraEff[secret]; leaked {
			t.Errorf("InfraRunner EffectiveEnv leaked %s=%q from os.Environ()", secret, v)
		}
	}
	if infraEff["AUTHORIZER_TOKEN"] != "proc-authz-tok" || infraEff["OPERATOR_AUTHORIZER_TOKEN"] != "proc-op-authz-tok" {
		t.Errorf("InfraRunner should retain authorizer tokens for infra PDPs: authz=%q op=%q", infraEff["AUTHORIZER_TOKEN"], infraEff["OPERATOR_AUTHORIZER_TOKEN"])
	}
}
