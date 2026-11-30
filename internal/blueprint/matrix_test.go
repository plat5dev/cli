package blueprint

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/plat5dev/cli/internal/config"
	"github.com/plat5dev/cli/internal/plugin"
	"github.com/plat5dev/cli/internal/stack"
)

// samplePrompts returns realistic valid prompt values for any first-party plugin.
func samplePrompts(p *plugin.Plugin) map[string]string {
	out := map[string]string{}
	for _, pr := range p.Manifest.Prompts {
		switch {
		case pr.Default != "" && !strings.Contains(pr.Default, "[["):
			out[pr.Key] = pr.Default
		case pr.Type == "secret":
			out[pr.Key] = "sec_test_value_987654321"
		case pr.Key == "domain":
			out[pr.Key] = "acme.us.auth0.com"
		case pr.Key == "issuer":
			out[pr.Key] = "https://acme.okta.com/oauth2/default"
		case pr.Key == "jwks_uri":
			out[pr.Key] = "https://idp.example.com/.well-known/jwks.json"
		case pr.Key == "audience":
			out[pr.Key] = "https://api.acme.com"
		case pr.Key == "client_id":
			out[pr.Key] = "client_123"
		case pr.Key == "url":
			out[pr.Key] = "http://pdp.internal:9000"
		case pr.Key == "otlp_endpoint" || pr.Key == "endpoint":
			out[pr.Key] = "https://otlp.example.com/v1"
		case pr.Key == "instance_id":
			out[pr.Key] = "123456"
		case pr.Key == "control_plane_url":
			out[pr.Key] = "https://cp.acme.com"
		case pr.Key == "header_name":
			out[pr.Key] = ""
		default:
			out[pr.Key] = "sample-val"
		}
	}
	return out
}

func assertValidAppliedProject(t *testing.T, dir string, secretMarkers []string) {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())

	localPath := filepath.Join(dir, config.FileName)
	localBytes, err := os.ReadFile(localPath)
	if err != nil {
		t.Fatalf("read %s: %v", config.FileName, err)
	}
	f, err := config.Parse(localBytes)
	if err != nil {
		t.Fatalf("config.Parse: %v\n%s", err, localBytes)
	}
	resolved, err := config.Resolve(f, localPath, config.Overrides{})
	if err != nil {
		t.Fatalf("config.Resolve: %v\n%s", err, localBytes)
	}
	stk, err := stack.New(resolved, nil)
	if err != nil {
		t.Fatalf("stack.New: %v", err)
	}
	if err := stk.CheckOperator(); err != nil {
		t.Fatalf("CheckOperator: %v", err)
	}
	if len(stk.Env()) == 0 || len(stk.AppEnv()) == 0 {
		t.Fatal("expected non-empty stack/app env")
	}

	// Secret hygiene: never leak secret prompt values into YAML or .env.example.
	if len(secretMarkers) > 0 {
		for _, rel := range []string{"plat5.yml", config.FileName, "operator.yml", "docker-compose.yml", "docker-compose.infra.yml", ".env.example"} {
			data, err := os.ReadFile(filepath.Join(dir, rel))
			if err != nil {
				continue
			}
			for _, sec := range secretMarkers {
				if strings.Contains(string(data), sec) {
					t.Fatalf("secret %q leaked into %s", sec, rel)
				}
			}
		}
		if fi, err := os.Stat(filepath.Join(dir, config.DefaultEnvFile)); err == nil {
			if fi.Mode().Perm() != 0o600 {
				t.Fatalf(".env.local mode = %o, want 0600", fi.Mode().Perm())
			}
		}
		gi, err := os.ReadFile(filepath.Join(dir, ".gitignore"))
		if err != nil || !strings.Contains(string(gi), config.DefaultEnvFile) {
			t.Fatalf(".gitignore must ignore %s, got: %q (%v)", config.DefaultEnvFile, string(gi), err)
		}
	}

	// Ensure no unrendered [[ tags leaked into YAML files.
	for _, rel := range []string{"plat5.yml", config.FileName, "operator.yml", "docker-compose.yml", "docker-compose.infra.yml"} {
		data, err := os.ReadFile(filepath.Join(dir, rel))
		if err != nil {
			continue
		}
		if strings.Contains(string(data), "[[") {
			t.Fatalf("unrendered template marker in %s:\n%s", rel, data)
		}
	}
}

// TestCombinatorialInitMatrix exhaustively validates preset x auth x authz x
// observability, all services, all recipes, and operator configurations in memory.
func TestCombinatorialInitMatrix(t *testing.T) {
	res := siblingResolver(t)
	baseSpec := Spec{
		ProjectID: "matrix-app",
		Versions:  map[string]string{"plat5": "v0.19.0", "auth": "v0.4.2", "operator": "v0.9.0"},
	}

	presets := []string{"minimal", "saas", "enterprise", "public"}
	auths := []string{"plat5-auth", "auth0", "okta", "keycloak", "custom-oidc"}
	authzs := []string{"plat5-rbac", "cerbos", "topaz", "custom-authzen"}
	observabilities := []string{"local-lgtm", "grafana-cloud", "custom-otlp"}

	// 1. Full cross-product: preset x auth x authz (4 * 5 * 4 = 80 combos)
	for _, pr := range presets {
		for _, au := range auths {
			for _, az := range authzs {
				name := pr + "/" + au + "/" + az
				t.Run(name, func(t *testing.T) {
					pPreset := mustLoad(t, res, pr, plugin.SlotPreset, "", nil)
					pAuth := mustLoad(t, res, au, plugin.SlotIdP, "", nil)
					pAuth.Prompts = samplePrompts(pAuth)
					pAuthZ := mustLoad(t, res, az, plugin.SlotAuthorizer, "", nil)
					pAuthZ.Prompts = samplePrompts(pAuthZ)

					var secrets []string
					for _, p := range []*plugin.Plugin{pAuth, pAuthZ} {
						for _, pm := range p.Manifest.Prompts {
							if pm.Type == "secret" && p.Prompts[pm.Key] != "" {
								secrets = append(secrets, p.Prompts[pm.Key])
							}
						}
					}

					plan, err := Build(baseSpec, []*plugin.Plugin{pPreset, pAuth, pAuthZ}, nil)
					if err != nil {
						t.Fatalf("Build(%s): %v", name, err)
					}
					dir := t.TempDir()
					if _, err := plan.Apply(dir, false); err != nil {
						t.Fatalf("Apply(%s): %v", name, err)
					}
					assertValidAppliedProject(t, dir, secrets)
				})
			}
		}
	}

	// 2. All services x compatible presets + observability modes
	services := []string{
		"go-fiber-service", "bun-effect-service", "node-fastify-service",
		"go-fiber-tasks-api", "bun-effect-tasks-api", "node-fastify-tasks-api", "go-topaz-documents-api",
	}
	for _, svc := range services {
		for _, obs := range observabilities {
			name := "svc/" + svc + "/" + obs
			t.Run(name, func(t *testing.T) {
				pPreset := mustLoad(t, res, "saas", plugin.SlotPreset, "", nil)
				pSvc := mustLoad(t, res, svc, plugin.SlotService, "api", nil)
				pObs := mustLoad(t, res, obs, plugin.SlotObservability, "", nil)
				pObs.Prompts = samplePrompts(pObs)
				pCust := mustLoad(t, res, "solid-customer-console", plugin.SlotCustomerConsole, "", nil)
				pOp := mustLoad(t, res, "solid-operator-console", plugin.SlotOperatorConsole, "", nil)

				var secrets []string
				for _, pm := range pObs.Manifest.Prompts {
					if pm.Type == "secret" && pObs.Prompts[pm.Key] != "" {
						secrets = append(secrets, pObs.Prompts[pm.Key])
					}
				}
				plugins := []*plugin.Plugin{pPreset, pSvc, pObs, pCust, pOp}
				if svc == "go-topaz-documents-api" {
					plugins = append(plugins, mustLoad(t, res, "topaz", plugin.SlotAuthorizer, "", nil))
				}
				plan, err := Build(baseSpec, plugins, nil)
				if err != nil {
					t.Fatalf("Build(%s): %v", name, err)
				}
				dir := t.TempDir()
				if _, err := plan.Apply(dir, false); err != nil {
					t.Fatalf("Apply(%s): %v", name, err)
				}
				assertValidAppliedProject(t, dir, secrets)
			})
		}
	}

	// 3. All built-in recipes expanded end-to-end
	for _, rec := range []string{"quickstart", "b2b-saas", "enterprise-sso"} {
		t.Run("recipe/"+rec, func(t *testing.T) {
			rp := mustLoad(t, res, rec, "", "", nil)
			var list []*plugin.Plugin
			for slot, refs := range rp.Manifest.Recipe {
				for _, ref := range refs {
					p := mustLoad(t, res, ref, slot, "", nil)
					p.Prompts = samplePrompts(p)
					list = append(list, p)
				}
			}
			plan, err := Build(baseSpec, list, nil)
			if err != nil {
				t.Fatalf("Build(recipe %s): %v", rec, err)
			}
			dir := t.TempDir()
			if _, err := plan.Apply(dir, false); err != nil {
				t.Fatalf("Apply(recipe %s): %v", rec, err)
			}
			assertValidAppliedProject(t, dir, nil)
		})
	}

	// 4. Operator off + external operator SSO + operator AuthZEN
	t.Run("operator-off", func(t *testing.T) {
		noOpSpec := baseSpec
		noOpSpec.NoOperator = true
		plan, err := Build(noOpSpec, []*plugin.Plugin{
			mustLoad(t, res, "saas", plugin.SlotPreset, "", nil),
			mustLoad(t, res, "go-fiber-tasks-api", plugin.SlotService, "api", nil),
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		if _, err := plan.Apply(dir, false); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(dir, "operator.yml")); !os.IsNotExist(err) {
			t.Fatal("operator.yml should not be written when NoOperator=true")
		}
		assertValidAppliedProject(t, dir, nil)
	})

	// 5. Negative compatibility check: minimal preset lacks kind "project" required by go-fiber-api
	t.Run("negative/minimal-missing-project-kind", func(t *testing.T) {
		_, err := Build(baseSpec, []*plugin.Plugin{
			mustLoad(t, res, "minimal", plugin.SlotPreset, "", nil),
			mustLoad(t, res, "go-fiber-tasks-api", plugin.SlotService, "api", nil),
		}, nil)
		if err == nil || !strings.Contains(err.Error(), `requires kind "project"`) {
			t.Fatalf("expected missing kind error, got %v", err)
		}
	})

	// 6. Negative compatibility check: operator-console requires operator enabled
	t.Run("negative/operator-console-without-operator", func(t *testing.T) {
		noOpSpec := baseSpec
		noOpSpec.NoOperator = true
		_, err := Build(noOpSpec, []*plugin.Plugin{
			mustLoad(t, res, "saas", plugin.SlotPreset, "", nil),
			mustLoad(t, res, "solid-operator-console", plugin.SlotOperatorConsole, "", nil),
		}, nil)
		if err == nil || !strings.Contains(err.Error(), "requires the operator module") {
			t.Fatalf("expected operator requirement error, got %v", err)
		}
	})
}

// TestDay2AddMatrix tests adding every plugin onto an existing commented project.
func TestDay2AddMatrix(t *testing.T) {
	res := siblingResolver(t)
	baseSpec := Spec{
		ProjectID: "day2-matrix",
		Versions:  map[string]string{"plat5": "v0.19.0", "auth": "v0.4.2", "operator": "v0.9.0"},
	}

	addCases := []struct {
		name string
		ref  string
		slot string
		as   string
	}{
		{"add-auth0", "auth0", plugin.SlotIdP, ""},
		{"add-okta-operator", "okta", plugin.SlotOperatorIdP, ""},
		{"add-keycloak", "keycloak", plugin.SlotIdP, ""},
		{"add-cerbos", "cerbos", plugin.SlotAuthorizer, ""},
		{"add-cerbos-operator", "cerbos", plugin.SlotOperatorAuthorizer, ""},
		{"add-topaz", "topaz", plugin.SlotAuthorizer, ""},
		{"add-grafana-cloud", "grafana-cloud", plugin.SlotObservability, ""},
		{"add-custom-otlp", "custom-otlp", plugin.SlotObservability, ""},
		{"add-github-actions", "github-actions", plugin.SlotCI, ""},
		{"add-env-overlays", "env-overlays", plugin.SlotDeploy, ""},
		{"add-customer-console", "solid-customer-console", plugin.SlotCustomerConsole, ""},
		{"add-operator-console", "solid-operator-console", plugin.SlotOperatorConsole, ""},
		{"add-second-service-orders", "go-fiber-service", plugin.SlotService, "orders"},
	}

	for _, tc := range addCases {
		t.Run(tc.name, func(t *testing.T) {
			initPlan, err := Build(baseSpec, []*plugin.Plugin{
				mustLoad(t, res, "saas", plugin.SlotPreset, "", nil),
				mustLoad(t, res, "go-fiber-tasks-api", plugin.SlotService, "api", nil),
			}, nil)
			if err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			if _, err := initPlan.Apply(dir, false); err != nil {
				t.Fatal(err)
			}

			// Inject hand-written comments into plat5.yml and plat5.local.yml.
			const marker = "# KEEP THIS HAND-WRITTEN COMMENT"
			for _, rel := range []string{"plat5.yml", config.FileName} {
				p := filepath.Join(dir, rel)
				orig, _ := os.ReadFile(p)
				_ = os.WriteFile(p, []byte(marker+"\n"+string(orig)), 0o644)
			}

			existing, err := LoadExisting(dir)
			if err != nil {
				t.Fatal(err)
			}
			p := mustLoad(t, res, tc.ref, tc.slot, tc.as, nil)
			p.Prompts = samplePrompts(p)

			var secrets []string
			for _, pm := range p.Manifest.Prompts {
				if pm.Type == "secret" && p.Prompts[pm.Key] != "" {
					secrets = append(secrets, p.Prompts[pm.Key])
				}
			}

			addPlan, err := Build(baseSpec, []*plugin.Plugin{p}, existing)
			if err != nil {
				t.Fatalf("Day-2 Build(%s): %v", tc.name, err)
			}
			if _, err := addPlan.Apply(dir, false); err != nil {
				t.Fatalf("Day-2 Apply(%s): %v", tc.name, err)
			}

			for _, rel := range []string{"plat5.yml", config.FileName} {
				after, _ := os.ReadFile(filepath.Join(dir, rel))
				if !strings.Contains(string(after), marker) {
					t.Errorf("%s: hand-written comment was lost in %s", tc.name, rel)
				}
			}
			assertValidAppliedProject(t, dir, secrets)
		})
	}
}
