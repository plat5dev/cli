package bundle

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestMaterialize(t *testing.T) {
	dir := t.TempDir()
	if err := Materialize(dir); err != nil {
		t.Fatal(err)
	}
	for _, f := range Files {
		data, err := os.ReadFile(filepath.Join(dir, f))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(data), "services:") {
			t.Fatalf("%s has no services", f)
		}
	}
	for _, rel := range []string{"db-init.yml", "db-init.sh", "observability/config.alloy", "observability/config-otlp.alloy", "observability/dashboards.yaml", "observability/dashboards/service-health.json"} {
		if _, err := os.Stat(filepath.Join(dir, rel)); err != nil {
			t.Fatalf("%s: %v", rel, err)
		}
	}
	st, err := os.Stat(filepath.Join(dir, "db-init.sh"))
	if err != nil || st.Mode()&0o100 == 0 {
		t.Fatalf("db-init.sh must be executable: %v", st.Mode())
	}
}

// Local dev ports default to loopback (${PLAT5_BIND_HOST:-127.0.0.1}:), dead
// metrics.port labels are removed, and operator_auth uses isolated DB roles.
func TestLocalBindAddressNoDeadLabelsAndRoleIsolation(t *testing.T) {
	composeFiles := []string{"core.yml", "auth.yml", "operator.yml", "operator-auth.yml", "observability.yml", "alloy.yml"}
	for _, f := range composeFiles {
		raw, err := content.ReadFile("stack/" + f)
		if err != nil {
			t.Fatal(err)
		}
		text := string(raw)
		if strings.Contains(text, "metrics.port:") {
			t.Errorf("%s still contains dead metrics.port label (B-4)", f)
		}
		var doc struct {
			Services map[string]struct {
				Ports []string `yaml:"ports"`
			} `yaml:"services"`
		}
		if err := yaml.Unmarshal(raw, &doc); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		for svc, cfg := range doc.Services {
			for _, port := range cfg.Ports {
				if !strings.HasPrefix(port, "${PLAT5_BIND_HOST:-127.0.0.1}:") {
					t.Errorf("%s service %s port %q must default to ${PLAT5_BIND_HOST:-127.0.0.1}: (C4-2)", f, svc, port)
				}
			}
		}
	}

	dbInit, _ := content.ReadFile("stack/db-init.sh")
	for _, want := range []string{"operator_auth_owner", "operator_auth_app", "AUTHORIZATION operator_auth_owner"} {
		if !strings.Contains(string(dbInit), want) {
			t.Errorf("db-init.sh missing %q (S-4)", want)
		}
	}
	opAuth, _ := content.ReadFile("stack/operator-auth.yml")
	for _, want := range []string{"operator_auth_owner:operator_auth_owner", "operator_auth_app:operator_auth_app", `OTEL_METRIC_EXPORT_INTERVAL: "10000"`} {
		if !strings.Contains(string(opAuth), want) {
			t.Errorf("operator-auth.yml missing %q", want)
		}
	}
	authYML, _ := content.ReadFile("stack/auth.yml")
	if !strings.Contains(string(authYML), `OTEL_METRIC_EXPORT_INTERVAL: "10000"`) {
		t.Error("auth.yml missing OTEL_METRIC_EXPORT_INTERVAL")
	}
}

// Both Alloy configs strictly scope Docker log discovery to PLAT5_LOG_PROJECTS
// and parse JSON logs with request_id structured metadata (C4-2, B-4, Q-3).
func TestAlloyConfigsFilterProjectLogsAndParseJSON(t *testing.T) {
	for _, rel := range []string{"stack/observability/config.alloy", "stack/observability/config-otlp.alloy"} {
		raw, err := content.ReadFile(rel)
		if err != nil {
			t.Fatal(err)
		}
		text := string(raw)
		for _, want := range []string{
			`__meta_docker_container_label_com_docker_compose_project`,
			`sys.env("PLAT5_LOG_PROJECTS")`,
			`action        = "keep"`,
			`loki.process "docker"`,
			`request_id = "request_id"`,
			`stage.structured_metadata`,
		} {
			if !strings.Contains(text, want) {
				t.Errorf("%s missing %q", rel, want)
			}
		}
		if strings.Contains(text, `scope     = "scope"`) || strings.Contains(text, `scope = "scope"`) {
			t.Errorf("%s still extracts dead scope label", rel)
		}
	}
}

// Dashboards use otel-lgtm's datasource uids, valid units/thresholds, and known
// Plat5/Go/process Prometheus metric names (Q-3).
func TestDashboardsMetricCatalogAndUnits(t *testing.T) {
	knownMetrics := map[string]bool{
		"http_requests_total":                      true,
		"http_request_duration_seconds_bucket":     true,
		"db_operations_total":                      true,
		"db_operation_errors_total":                true,
		"db_operation_duration_seconds_bucket":     true,
		"auth_decisions_total":                     true,
		"auth_success_total":                       true,
		"auth_failures_total":                      true,
		"auth_cache_hits_total":                    true,
		"auth_cache_misses_total":                  true,
		"upstream_requests_total":                  true,
		"upstream_request_duration_seconds_bucket": true,
		"authorizer_requests_total":                true,
		"authorizer_duration_seconds_bucket":       true,
		"audit_writes_total":                       true,
		"audit_queue_depth":                        true,
		"pgxpool_acquired_conns":                   true,
		"pgxpool_max_conns":                        true,
		"process_start_time_seconds":               true,
		"process_cpu_seconds_total":                true,
		"process_resident_memory_bytes":            true,
		"go_goroutines":                            true,
	}
	metricRE := regexp.MustCompile(`\b([a-z][a-z0-9_]+)\{`)

	entries, err := content.ReadDir("stack/observability/dashboards")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		data, err := content.ReadFile("stack/observability/dashboards/" + e.Name())
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(data), `"mimir"`) {
			t.Fatalf("%s references the mimir datasource", e.Name())
		}
		var dash struct {
			Templating struct {
				List []struct {
					Name    string `json:"name"`
					Current struct {
						Value string `json:"value"`
					} `json:"current"`
				} `json:"list"`
			} `json:"templating"`
			Panels []struct {
				ID          int    `json:"id"`
				Title       string `json:"title"`
				FieldConfig struct {
					Defaults struct {
						Unit   string `json:"unit"`
						Custom struct {
							AxisSoftMax *float64 `json:"axisSoftMax"`
						} `json:"custom"`
						Thresholds struct {
							Steps []struct {
								Color string   `json:"color"`
								Value *float64 `json:"value"`
							} `json:"steps"`
						} `json:"thresholds"`
					} `json:"defaults"`
				} `json:"fieldConfig"`
				Targets []struct {
					Expr string `json:"expr"`
				} `json:"targets"`
			} `json:"panels"`
		}
		if err := json.Unmarshal(data, &dash); err != nil {
			t.Fatalf("%s: invalid json: %v", e.Name(), err)
		}
		for _, v := range dash.Templating.List {
			if v.Name == "service" && v.Current.Value == "api" {
				t.Errorf("%s: $service default must not be hardcoded to 'api'", e.Name())
			}
		}
		for _, p := range dash.Panels {
			if p.FieldConfig.Defaults.Custom.AxisSoftMax != nil && *p.FieldConfig.Defaults.Custom.AxisSoftMax < 0 {
				t.Errorf("%s panel %d (%s): negative axisSoftMax", e.Name(), p.ID, p.Title)
			}
			for _, step := range p.FieldConfig.Defaults.Thresholds.Steps {
				if step.Color == "red" && step.Value != nil && *step.Value == 80 {
					t.Errorf("%s panel %d (%s): bogus Grafana default red=80 threshold", e.Name(), p.ID, p.Title)
				}
			}
			for _, tgt := range p.Targets {
				if strings.Contains(tgt.Expr, "_seconds_bucket") && p.FieldConfig.Defaults.Unit == "ms" {
					t.Errorf("%s panel %d (%s): *_seconds_bucket must use unit 's', not 'ms'", e.Name(), p.ID, p.Title)
				}
				// Check Prometheus queries (not LogQL `{service_name=...}`).
				if strings.HasPrefix(strings.TrimSpace(tgt.Expr), "{") {
					continue
				}
				for _, m := range metricRE.FindAllStringSubmatch(tgt.Expr, -1) {
					name := m[1]
					if !knownMetrics[name] {
						t.Errorf("%s panel %d (%s): unknown metric %q in %q", e.Name(), p.ID, p.Title, name, tgt.Expr)
					}
				}
			}
		}
	}
}

func TestAuthDevMode(t *testing.T) {
	data, _ := content.ReadFile("stack/auth.yml")
	if !strings.Contains(string(data), `AUTH_DEV_MODE: "true"`) {
		t.Fatal("auth.yml: local Auth must enable AUTH_DEV_MODE")
	}
	if !strings.Contains(string(data), "ghcr.io/plat5dev/auth:${AUTH_VERSION:?}") {
		t.Fatal("auth.yml: Auth must be pinned by AUTH_VERSION")
	}
}

func TestCoreEnv(t *testing.T) {
	data, _ := content.ReadFile("stack/core.yml")
	core := string(data)
	for _, want := range []string{
		"control-plane-migrate:",
		"identity-migrate:",
		"audit-migrate:",
		"IDENTITY_INTERNAL_URL: http://identity:3001",
		"ADMIT_CACHE_TTL: 5s",
		"AUDIT_MODE: ${AUDIT_MODE:-sync}",
		"UPSTREAM_SIGNING_KEY: ${UPSTREAM_SIGNING_KEY:-}",
		"UPSTREAM_SIGNING_KEY_ID: ${UPSTREAM_SIGNING_KEY_ID:-}",
		"UPSTREAM_SIGNING_PUBLIC_KEYS: ${UPSTREAM_SIGNING_PUBLIC_KEYS:-}",
		"OPERATOR_SIGNING_PUBLIC_KEYS: ${OPERATOR_SIGNING_PUBLIC_KEYS:-}",
		"UPSTREAM_SIGNING_AUTHORITIES: ${UPSTREAM_SIGNING_AUTHORITIES:-}",
		"REQUIRE_UPSTREAM_SIGNATURE: ${REQUIRE_UPSTREAM_SIGNATURE:-false}",
		"AUTHORIZER_AUTH_SCHEME: ${AUTHORIZER_AUTH_SCHEME:-}",
	} {
		if !strings.Contains(core, want) {
			t.Errorf("core.yml lacks %q", want)
		}
	}
	if n := strings.Count(core, "IDENTITY_INTERNAL_URL: http://identity:3001"); n != 2 {
		t.Errorf("IDENTITY_INTERNAL_URL is set %d times, want the gateway and the control plane", n)
	}
	if n := strings.Count(core, "UPSTREAM_SIGNING_PUBLIC_KEYS: ${UPSTREAM_SIGNING_PUBLIC_KEYS:-}"); n != 2 {
		t.Errorf("UPSTREAM_SIGNING_PUBLIC_KEYS is set %d times, want identity and audit", n)
	}
	if n := strings.Count(core, "OPERATOR_SIGNING_PUBLIC_KEYS: ${OPERATOR_SIGNING_PUBLIC_KEYS:-}"); n != 2 {
		t.Errorf("OPERATOR_SIGNING_PUBLIC_KEYS is set %d times, want identity and audit", n)
	}
	opData, _ := content.ReadFile("stack/operator.yml")
	op := string(opData)
	for _, want := range []string{
		"OPERATOR_UPSTREAM_SIGNING_KEY: ${OPERATOR_UPSTREAM_SIGNING_KEY:-}",
		"OPERATOR_UPSTREAM_SIGNING_KEY_ID: ${OPERATOR_UPSTREAM_SIGNING_KEY_ID:-}",
		"OPERATOR_SIGNING_PUBLIC_KEYS: ${OPERATOR_SIGNING_PUBLIC_KEYS:-}",
		"UPSTREAM_SIGNING_AUTHORITIES: ${UPSTREAM_SIGNING_AUTHORITIES:-}",
		"REQUIRE_UPSTREAM_SIGNATURE: ${REQUIRE_UPSTREAM_SIGNATURE:-false}",
		"AUTHORIZER_AUTH_SCHEME: ${OPERATOR_AUTHORIZER_AUTH_SCHEME:-}",
	} {
		if !strings.Contains(op, want) {
			t.Errorf("operator.yml lacks %q", want)
		}
	}
}

func TestCoreEnvMatchesPlat5(t *testing.T) {
	theirs, err := os.ReadFile(filepath.Join("..", "..", "..", "plat5", "compose", "docker-compose.prod.yml"))
	if err != nil {
		if os.Getenv("CI") == "true" {
			t.Fatalf("plat5 sibling compose required in CI: %v", err)
		}
		t.Skipf("no plat5 compose beside the CLI: %v", err)
	}
	ours, _ := content.ReadFile("stack/core.yml")
	plat5, cli := composeEnv(t, theirs), composeEnv(t, ours)
	allowedExtra := map[string]bool{
		"OTEL_EXPORTER_OTLP_HEADERS": true,
		"UPSTREAM_SIGNING_KEY":       true,
		"UPSTREAM_SIGNING_KEY_ID":    true,
		"AUTHORIZER_AUTH_SCHEME":     true,
	}
	for svc, env := range cli {
		known, ok := plat5[svc]
		if !ok {
			continue
		}
		for k := range env {
			if !known[k] && !allowedExtra[k] {
				t.Errorf("core.yml sets %s on %s; plat5's compose doesn't", k, svc)
			}
		}
	}
}

func TestOperatorEnvMatchesOperator(t *testing.T) {
	theirs, err := os.ReadFile(filepath.Join("..", "..", "..", "operator", "compose", "docker-compose.yml"))
	if err != nil {
		if os.Getenv("CI") == "true" {
			t.Fatalf("operator sibling compose required in CI: %v", err)
		}
		t.Skipf("no operator compose beside the CLI: %v", err)
	}
	ours, _ := content.ReadFile("stack/operator.yml")
	oursAuth, _ := content.ReadFile("stack/operator-auth.yml")
	op, cli := composeEnv(t, theirs), composeEnv(t, ours)
	for svc, env := range composeEnv(t, oursAuth) {
		if cli[svc] == nil {
			cli[svc] = map[string]bool{}
		}
		for k, v := range env {
			cli[svc][k] = v
		}
	}
	cliExtra := map[string]bool{
		"OTEL_EXPORTER_OTLP_ENDPOINT":      true,
		"OTEL_EXPORTER_OTLP_HEADERS":       true,
		"OTEL_METRIC_EXPORT_INTERVAL":      true,
		"OTEL_SERVICE_NAME":                true,
		"OTEL_RESOURCE_ATTRIBUTES":         true,
		"OPERATOR_UPSTREAM_SIGNING_KEY":    true,
		"OPERATOR_UPSTREAM_SIGNING_KEY_ID": true,
		"OPERATOR_SIGNING_PUBLIC_KEYS":     true,
		"UPSTREAM_SIGNING_AUTHORITIES":     true,
		"REQUIRE_UPSTREAM_SIGNATURE":       true,
		"AUTHORIZER_AUTH_SCHEME":           true,
	}
	overrideAuth := map[string]bool{
		"AUTH_ISSUER":               true,
		"AUTH_JWKS_URI":             true,
		"AUTH_ALLOWED_AUDIENCES":    true,
		"AUTH_OPERATOR_ID_CLAIM":    true,
		"AUTH_OPERATOR_EMAIL_CLAIM": true,
	}
	for svc, env := range cli {
		known, ok := op[svc]
		if !ok {
			t.Errorf("operator.yml runs %s; operator's compose doesn't", svc)
			continue
		}
		for k := range env {
			if !known[k] && !cliExtra[k] {
				t.Errorf("operator.yml sets %s on %s; operator's compose doesn't", k, svc)
			}
		}
		for k := range known {
			if !env[k] && (svc != "operator" || !overrideAuth[k]) {
				t.Errorf("operator's compose sets %s on %s; operator.yml doesn't", k, svc)
			}
		}
	}
}

func composeEnv(t *testing.T, data []byte) map[string]map[string]bool {
	t.Helper()
	var doc struct {
		Services map[string]struct {
			Environment map[string]any `yaml:"environment"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	out := map[string]map[string]bool{}
	for svc, s := range doc.Services {
		out[svc] = map[string]bool{}
		for k := range s.Environment {
			out[svc][k] = true
		}
	}
	return out
}

func TestServices(t *testing.T) {
	names, err := Services()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"gateway", "identity", "auth", "lgtm", "operator", "operator-audit", "operator-auth"} {
		found := false
		for _, n := range names {
			found = found || n == want
		}
		if !found {
			t.Fatalf("%s missing from %v", want, names)
		}
	}
}

func TestMaterializeRemovesStaleFiles(t *testing.T) {
	dir := t.TempDir()
	stale := filepath.Join(dir, "observability", "dashboards", "issuer.json")
	generated := filepath.Join(dir, "override.yml")
	_ = os.MkdirAll(filepath.Dir(stale), 0o755)
	_ = os.WriteFile(stale, []byte("{}"), 0o644)
	_ = os.WriteFile(generated, []byte("services: {}"), 0o644)
	if err := Materialize(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("stale dashboard kept: %v", err)
	}
	if _, err := os.Stat(generated); err != nil {
		t.Fatalf("generated file removed: %v", err)
	}
}
