package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/plat5dev/cli/internal/ports"
)

const fullYML = `project_id: My App
versions:
  plat5: v0.7.0
  auth: v0.2.0
  operator: v0.5.0
app:
  compose: ./docker-compose.yml
  web: http://localhost:3001/
`

func resolve(t *testing.T, yml string) (Resolved, error) {
	t.Helper()
	f, err := Parse([]byte(yml))
	if err != nil {
		t.Fatal(err)
	}
	return Resolve(f, "/proj/plat5.local.yml", Overrides{})
}

func TestResolveDefaults(t *testing.T) {
	r, err := resolve(t, fullYML)
	if err != nil {
		t.Fatal(err)
	}
	if r.ProjectID != "myapp" || r.ComposeProject != "plat5-myapp" || r.AppComposeProject != "myapp" {
		t.Fatalf("project: %q %q %q", r.ProjectID, r.ComposeProject, r.AppComposeProject)
	}
	for _, m := range Modules {
		if !r.Modules[m] {
			t.Fatalf("module %s = %t, want true", m, r.Modules[m])
		}
	}
	if r.Ports[ports.Gateway] != 5400 || r.GatewayURL() != "http://localhost:5400" {
		t.Fatalf("gateway: %v", r.Ports)
	}
	if r.ControlPlaneURL != "http://localhost:5402" || r.AdminToken != DefaultAdminToken {
		t.Fatalf("control plane: %s %s", r.ControlPlaneURL, r.AdminToken)
	}
	if r.AppCompose != filepath.Clean("/proj/docker-compose.yml") || r.AppWeb != "http://localhost:3001" {
		t.Fatalf("app: %q %q", r.AppCompose, r.AppWeb)
	}
	if r.Path != filepath.Clean("/proj/plat5.local.yml") || r.ConfigPath != filepath.Clean("/proj/plat5.yml") {
		t.Fatalf("paths: %q %q", r.Path, r.ConfigPath)
	}
	if got := strings.Join(r.AuthRedirectURIs(), ","); got != "http://localhost:3001/callback" {
		t.Fatalf("redirects: %s", got)
	}
	if got := strings.Join(r.AuthClients(), ","); got != "plat5" {
		t.Fatalf("clients: %s", got)
	}
}

func TestUnknownKeysAreErrors(t *testing.T) {
	// Removed deployment/env mirror keys and unknown keys are strictly rejected.
	for _, key := range []string{"services", "roles", "upstreams", "billing", "plat5_version", "idp", "authorizer", "gateway", "routes", "secret_brand"} {
		if _, err := Parse([]byte(key + ": x\n")); err == nil || !strings.Contains(err.Error(), `unknown key "`+key+`"`) {
			t.Errorf("%s: want unknown key error, got %v", key, err)
		}
	}
	for yml, want := range map[string]string{
		fullYML + "modules: {billing: true}\n":                                                    "modules.billing",
		fullYML + "ports: {console: 5412}\n":                                                      "ports.console",
		fullYML + "source: {billing: ../billing}\n":                                               "source.billing",
		fullYML + "ports: {gateway: 5401}\n":                                                      "both 5401",
		fullYML + "ports: {operator_auth: 5400}\n":                                                "both 5400",
		"versions: {auth: v0.2.2}\n":                                                              "versions.plat5 is required",
		"versions: {plat5: v0.8.0, auth: v0.2.2}\n":                                               "versions.operator is required (plat5 init writes the latest tag, or turn modules.operator off)",
		"versions: {plat5: v0.8.0, auth: v0.2.2, operator: v0.5.0}\napp: {web: localhost:3001}\n": "app.web",
		fullYML + "operator: {console: {web: localhost:5412}}\n":                                  "operator.console.web",
		fullYML + "idp_config: ./idp.yml\n":                                                       "turn modules.auth off",
		fullYML + "operator: {auth: true}\noperator_idp_config: ./op-idp.yml\n":                   "turn operator.auth off",
	} {
		f, err := Parse([]byte(yml))
		if err == nil {
			_, err = Resolve(f, "/proj/plat5.local.yml", Overrides{})
		}
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: want error containing %q, got %v", yml, want, err)
		}
	}
}

func TestModulesOffNeedFewerPins(t *testing.T) {
	r, err := resolve(t, `versions: {plat5: v0.8.0, auth: v0.2.2}
modules: {operator: false}
observability: {mode: off}
`)
	if err != nil {
		t.Fatal(err)
	}
	if r.Modules[ModuleObservability] || r.ObservabilityMode != ObservabilityOff || !r.Modules[ModuleAuth] {
		t.Fatalf("modules: %v obs: %q", r.Modules, r.ObservabilityMode)
	}
	if strings.Join(r.NeededVersions(), ",") != "plat5,auth" {
		t.Fatalf("needed: %v", r.NeededVersions())
	}
	if _, err := resolve(t, `versions: {plat5: v0.8.0, auth: v0.2.2}
modules: {observability: false}
`); err == nil || !strings.Contains(err.Error(), "observability.mode") {
		t.Fatalf("expected modules.observability rejection, got %v", err)
	}
}

func TestAuthOffNeedsIdPConfigOrEnv(t *testing.T) {
	_, err := resolve(t, "versions: {plat5: v0.8.0}\nmodules: {auth: false, operator: false}\n")
	if err == nil || !strings.Contains(err.Error(), "idp_config:") {
		t.Fatalf("want idp_config error, got %v", err)
	}

	// Via portable idp_config file.
	r, err := resolve(t, `versions: {plat5: v0.8.0}
modules: {auth: false, operator: false}
idp_config: ./idp/idp.yml
`)
	if err != nil {
		t.Fatal(err)
	}
	if r.IdPConfig != filepath.Clean("/proj/idp/idp.yml") || strings.Join(r.NeededVersions(), ",") != "plat5" {
		t.Fatalf("idp_config=%q needed=%v", r.IdPConfig, r.NeededVersions())
	}

	// Via single-issuer env shorthand in .env.local.
	f, err := Parse([]byte("versions: {plat5: v0.8.0}\nmodules: {auth: false, operator: false}\n"))
	if err != nil {
		t.Fatal(err)
	}
	r, err = ResolveWithEnv(f, "/proj/plat5.local.yml", Overrides{}, map[string]string{
		"AUTH_ISSUER":            "https://idp.test",
		"AUTH_ALLOWED_AUDIENCES": "api",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !r.HasExternalIdP() {
		t.Fatal("expected HasExternalIdP=true")
	}

	// Wildcard audience in AUTH_ALLOWED_AUDIENCES is forbidden.
	if _, err := ResolveWithEnv(f, "/proj/plat5.local.yml", Overrides{}, map[string]string{
		"AUTH_ISSUER":            "https://idp.test",
		"AUTH_ALLOWED_AUDIENCES": "*",
	}); err == nil || !strings.Contains(err.Error(), `wildcard "*"`) {
		t.Fatalf("want wildcard rejection, got %v", err)
	}
}

func TestSourceReplacesAVersion(t *testing.T) {
	r, err := resolve(t, `versions: {auth: v0.2.2}
source: {plat5: ../plat5, operator: ../operator}
`)
	if err != nil {
		t.Fatal(err)
	}
	if r.Source[VersionPlat5] != filepath.Clean("/plat5") || r.Source[VersionOperator] != filepath.Clean("/operator") {
		t.Fatalf("source: %v", r.Source)
	}
}

func TestOperator(t *testing.T) {
	r, err := resolve(t, fullYML+`operator:
  config: ./operator.yml
  console:
    compose: ./operator-console/docker-compose.yml
    web: http://localhost:5412/
`)
	if err != nil {
		t.Fatal(err)
	}
	if !r.Modules[ModuleOperator] || strings.Join(r.NeededVersions(), ",") != "plat5,auth,operator" {
		t.Fatalf("modules %v, needed %v", r.Modules, r.NeededVersions())
	}
	if r.OperatorConfig != filepath.Clean("/proj/operator.yml") || r.OperatorConsole != filepath.Clean("/proj/operator-console/docker-compose.yml") {
		t.Fatalf("files: %q %q", r.OperatorConfig, r.OperatorConsole)
	}
	if r.OperatorWeb != "http://localhost:5412" || strings.Join(r.OperatorRedirectURIs(), ",") != "http://localhost:5412/callback" {
		t.Fatalf("console: %q %v", r.OperatorWeb, r.OperatorRedirectURIs())
	}
	if r.Ports[ports.Operator] != 5410 || r.Ports[ports.OperatorAuth] != 5411 {
		t.Fatalf("ports: %v", r.Ports)
	}

	// operator.origins adds to the console's origin, each with its /callback.
	r, err = resolve(t, fullYML+`operator:
  config: ./operator.yml
  console: {web: "http://localhost:5412"}
  origins: ["http://localhost:5173/", "http://localhost:5412"]
`)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(r.OperatorOrigins(), ","); got != "http://localhost:5412,http://localhost:5173" {
		t.Fatalf("origins: %s", got)
	}
	if got := strings.Join(r.OperatorRedirectURIs(), ","); got != "http://localhost:5412/callback,http://localhost:5173/callback" {
		t.Fatalf("redirect uris: %s", got)
	}

	// With auth off, the local operator IdP still needs the auth pin.
	r, err = resolve(t, `versions: {plat5: v0.8.0, auth: v0.2.2, operator: v0.5.0}
modules: {auth: false}
idp_config: ./idp.yml
`)
	if err != nil || strings.Join(r.NeededVersions(), ",") != "plat5,auth,operator" {
		t.Fatalf("auth off: %v %v", r.NeededVersions(), err)
	}
}

func TestOverrides(t *testing.T) {
	// Remote shell env vars must NEVER contaminate local stack resolution (plat5 start/status/stop/reset).
	t.Setenv("PLAT5_CONTROL_PLANE_URL", "https://prod-cp.example.com/")
	t.Setenv("PLAT5_TOKEN", "prod-secret-from-env")
	f, _ := Parse([]byte(fullYML))

	local, err := Resolve(f, "/proj/plat5.local.yml", Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	if local.ControlPlaneURL != "http://localhost:5402" || local.AdminToken != DefaultAdminToken {
		t.Fatalf("local Resolve contaminated by remote env: url=%q token=%q", local.ControlPlaneURL, local.AdminToken)
	}
	if local.ControlPlaneExplicit || local.AdminTokenFromFlag {
		t.Fatalf("local Resolve unexpectedly set explicit flags: cp=%v tok=%v", local.ControlPlaneExplicit, local.AdminTokenFromFlag)
	}

	// Explicit programmatic Overrides still apply when supplied directly.
	explicit, err := Resolve(f, "/proj/plat5.local.yml", Overrides{
		ControlPlaneURL: "https://cp.example.com/",
		Token:           "explicit-override-tok",
	})
	if err != nil {
		t.Fatal(err)
	}
	if explicit.ControlPlaneURL != "https://cp.example.com" || explicit.AdminToken != "explicit-override-tok" {
		t.Fatalf("explicit overrides: %s %s", explicit.ControlPlaneURL, explicit.AdminToken)
	}
}

func TestNeedsHostGateway(t *testing.T) {
	if !NeedsHostGateway("http://host.docker.internal:4318") || NeedsHostGateway("http://alloy:4318") {
		t.Fatal("host gateway detection")
	}
}

func TestSanitizeProjectID(t *testing.T) {
	for in, want := range map[string]string{
		"my-app":                "my-app",
		"My.App":                "myapp",
		"my app":                "myapp",
		"_lead":                 "lead",
		"-lead":                 "lead",
		"trail-":                "trail-",
		"a__b":                  "a__b",
		"Über":                  "ber",
		"x.y-z":                 "xy-z",
		"!!!":                   "",
		strings.Repeat("a", 70): strings.Repeat("a", 63),
	} {
		if got := SanitizeProjectID(in); got != want {
			t.Errorf("%q: got %q, want %q", in, got, want)
		}
	}
}

func TestEnvFileAndExpansion(t *testing.T) {
	dir := t.TempDir()
	envContent := "# local secrets\nexport GRAFANA_TOKEN=\"tok_123\"\nCORS_ALLOWED_ORIGINS='http://localhost:3001/,https://app.example.com'\nINLINE=val # comment\n"
	if err := os.WriteFile(filepath.Join(dir, DefaultEnvFile), []byte(envContent), 0o600); err != nil {
		t.Fatal(err)
	}
	yml := `project_id: envdemo
versions: {plat5: v0.18.0}
modules: {auth: false, operator: false}
idp_config: ./idp.yml
observability: {mode: alloy-only}
otel:
  endpoint: "https://otlp.grafana.net/otlp"
  headers:
    Authorization: "Bearer ${GRAFANA_TOKEN}"
`
	f, err := Parse([]byte(yml))
	if err != nil {
		t.Fatal(err)
	}
	r, err := Resolve(f, filepath.Join(dir, FileName), Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	if r.EnvFile != filepath.Join(dir, DefaultEnvFile) {
		t.Fatalf("EnvFile = %q", r.EnvFile)
	}
	if r.Env["INLINE"] != "val" {
		t.Fatalf("env=%v", r.Env)
	}
	if got := strings.Join(r.GatewayCORSOrigins(), ","); got != "http://localhost:3001,https://app.example.com" {
		t.Fatalf("CORS origins = %q", got)
	}
	if r.ObservabilityMode != ObservabilityAlloyOnly || r.OtelHeadersEnv() != "Authorization=Bearer%20tok_123" {
		t.Fatalf("obs=%q headers=%q", r.ObservabilityMode, r.OtelHeadersEnv())
	}

	// Process env wins over .env.local.
	t.Setenv("GRAFANA_TOKEN", "from-process")
	r, err = Resolve(f, filepath.Join(dir, FileName), Overrides{})
	if err != nil || r.OtelHeaders["Authorization"] != "Bearer from-process" {
		t.Fatalf("process env override: %v %v", r.OtelHeaders, err)
	}

	// Unresolved ${VAR} without default is an error.
	fBad, _ := Parse([]byte("versions: {plat5: v0.18.0}\nmodules: {auth: false, operator: false}\nidp_config: ./idp.yml\notel: {endpoint: \"https://${MISSING_VAR}\"}\n"))
	if _, err := Resolve(fBad, filepath.Join(dir, FileName), Overrides{}); err == nil || !strings.Contains(err.Error(), "MISSING_VAR") {
		t.Fatalf("want missing var error, got %v", err)
	}

	// Explicit missing env_file is an error.
	fMissing, _ := Parse([]byte("env_file: ./nope.env\n" + fullYML))
	if _, err := Resolve(fMissing, filepath.Join(dir, FileName), Overrides{}); err == nil || !strings.Contains(err.Error(), "env_file") {
		t.Fatalf("want env_file error, got %v", err)
	}
}

func TestOperatorIdPConfigAndInfraAndObservability(t *testing.T) {
	r, err := resolve(t, `project_id: ent
versions: {plat5: v0.18.0, operator: v0.9.0}
modules: {auth: false}
infra:
  compose: ./docker-compose.infra.yml
idp_config: ./idp/idp.yml
operator_idp_config: ./operator-idp/idp.yml
operator:
  config: ./operator.yml
observability:
  mode: off
`)
	if err != nil {
		t.Fatal(err)
	}
	// Neither customer nor operator needs the auth pin when both use external IdPs.
	if got := strings.Join(r.NeededVersions(), ","); got != "plat5,operator" {
		t.Fatalf("NeededVersions = %q, want plat5,operator", got)
	}
	if r.InfraCompose != filepath.Clean("/proj/docker-compose.infra.yml") || r.InfraComposeProject != "ent-infra" {
		t.Fatalf("infra: %q %q", r.InfraCompose, r.InfraComposeProject)
	}
	if r.OperatorLocalAuth || r.OperatorIdPConfig != filepath.Clean("/proj/operator-idp/idp.yml") {
		t.Fatalf("operator idp: local=%v path=%q", r.OperatorLocalAuth, r.OperatorIdPConfig)
	}
	if r.Modules[ModuleObservability] || r.ObservabilityMode != ObservabilityOff {
		t.Fatalf("observability off: mod=%v mode=%q", r.Modules[ModuleObservability], r.ObservabilityMode)
	}

	// Wildcard audience is forbidden on OPERATOR_AUTH_AUDIENCES.
	fOpOff, _ := Parse([]byte(fullYML + "operator:\n  auth: false\n"))
	if _, err := ResolveWithEnv(fOpOff, "/proj/plat5.local.yml", Overrides{}, map[string]string{
		"OPERATOR_AUTH_ISSUER":    "https://acme.okta.com",
		"OPERATOR_AUTH_AUDIENCES": "*",
	}); err == nil || !strings.Contains(err.Error(), `wildcard "*"`) {
		t.Fatalf("want wildcard rejection, got %v", err)
	}

	// Invalid observability.mode is rejected.
	if _, err := resolve(t, fullYML+"observability: {mode: bogus}\n"); err == nil || !strings.Contains(err.Error(), "observability.mode") {
		t.Fatalf("want observability.mode error, got %v", err)
	}
}
