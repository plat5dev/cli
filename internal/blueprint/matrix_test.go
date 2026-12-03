package blueprint

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/plat5dev/cli/internal/config"
	"github.com/plat5dev/cli/internal/plugin"
	"github.com/plat5dev/cli/internal/stack"
	"github.com/plat5dev/cli/internal/wizard"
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

// TestCoveringInitMatrix replaces the 45-project Cartesian disk matrix with
// targeted covering pairs across every IdP, authorizer, service template,
// console, observability mode, standalone example, and negative guard (Q-4).
func TestCoveringInitMatrix(t *testing.T) {
	res := siblingResolver(t)
	baseSpec := Spec{
		ProjectID: "matrix-app",
		Versions:  map[string]string{"plat5": "v0.23.0", "auth": "v0.7.0", "operator": "v0.13.0"},
	}

	// 1. Covering pairs across all 5 IdPs x 4 Authorizers x 3 Services x 3 Observability modes.
	covering := []struct {
		name     string
		idp      string
		authz    string
		service  string
		obs      string
		consoles bool
	}{
		{"plat5-auth/rbac/go/lgtm", "plat5-auth", "plat5-rbac", "go-fiber-service", "local-lgtm", true},
		{"auth0/cerbos/node/grafana-cloud", "auth0", "cerbos", "node-fastify-service", "grafana-cloud", true},
		{"okta/topaz/bun/custom-otlp", "okta", "topaz", "bun-effect-service", "custom-otlp", false},
		{"keycloak/custom-authzen/go/lgtm", "keycloak", "custom-authzen", "go-fiber-service", "local-lgtm", false},
		{"custom-oidc/rbac/node/custom-otlp", "custom-oidc", "plat5-rbac", "node-fastify-service", "custom-otlp", false},
	}
	for _, tc := range covering {
		t.Run(tc.name, func(t *testing.T) {
			pAuth := mustLoad(t, res, tc.idp, plugin.SlotIdP, "", nil)
			pAuth.Prompts = samplePrompts(pAuth)
			pAuthZ := mustLoad(t, res, tc.authz, plugin.SlotAuthorizer, "", nil)
			pAuthZ.Prompts = samplePrompts(pAuthZ)
			pSvc := mustLoad(t, res, tc.service, plugin.SlotService, "api", nil)
			pObs := mustLoad(t, res, tc.obs, plugin.SlotObservability, "", nil)
			pObs.Prompts = samplePrompts(pObs)
			plugs := []*plugin.Plugin{pAuth, pAuthZ, pSvc, pObs}
			if tc.consoles {
				plugs = append(plugs,
					mustLoad(t, res, "solid-customer-console", plugin.SlotCustomerConsole, "", nil),
					mustLoad(t, res, "solid-operator-console", plugin.SlotOperatorConsole, "", nil),
				)
			}
			var secrets []string
			for _, p := range plugs {
				for _, pm := range p.Manifest.Prompts {
					if pm.Type == "secret" && p.Prompts[pm.Key] != "" {
						secrets = append(secrets, p.Prompts[pm.Key])
					}
				}
			}
			plan, err := Build(baseSpec, plugs, nil)
			if err != nil {
				t.Fatalf("Build(%s): %v", tc.name, err)
			}
			dir := t.TempDir()
			if _, err := plan.Apply(dir, false); err != nil {
				t.Fatalf("Apply(%s): %v", tc.name, err)
			}
			assertValidAppliedProject(t, dir, secrets)
		})
	}

	// 2. All standalone examples resolved, built, applied, and schema-validated.
	for _, exID := range []string{"tasks-saas", "topaz-documents", "enterprise-sso"} {
		t.Run("example/"+exID, func(t *testing.T) {
			ex, err := res.ResolveExample(exID)
			if err != nil {
				t.Fatalf("ResolveExample(%s): %v", exID, err)
			}
			defer ex.Close()
			if err := ValidateExampleDir(ex.Dir); err != nil {
				t.Fatalf("ValidateExampleDir(%s): %v", exID, err)
			}
			plan, err := BuildExample(baseSpec, ex.Dir, exID)
			if err != nil {
				t.Fatalf("BuildExample(%s): %v", exID, err)
			}
			dir := t.TempDir()
			if _, err := plan.Apply(dir, false); err != nil {
				t.Fatalf("Apply(example %s): %v", exID, err)
			}
			assertValidAppliedProject(t, dir, nil)
		})
	}

	// 3. Operator off + negative compatibility check.
	t.Run("operator-off-and-negative", func(t *testing.T) {
		noOpSpec := baseSpec
		noOpSpec.NoOperator = true
		plan, err := Build(noOpSpec, []*plugin.Plugin{
			mustLoad(t, res, "go-fiber-service", plugin.SlotService, "api", nil),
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

		if _, err := Build(noOpSpec, []*plugin.Plugin{
			mustLoad(t, res, "solid-operator-console", plugin.SlotOperatorConsole, "", nil),
		}, nil); err == nil || !strings.Contains(err.Error(), "requires the operator module") {
			t.Fatalf("expected operator requirement error, got %v", err)
		}
	})
}

// TestDay2SwitchBackRoundTrips verifies init A -> add B -> add A round trips for
// every Day-2 switch-back plugin (plat5-auth, plat5-rbac, custom-otlp, local-lgtm)
// while preserving hand-written comments (C4-4, Q-3, Q-4).
func TestDay2SwitchBackRoundTrips(t *testing.T) {
	res := siblingResolver(t)
	baseSpec := Spec{
		ProjectID: "day2-roundtrip",
		Versions:  map[string]string{"plat5": "v0.23.0", "auth": "v0.7.0", "operator": "v0.13.0"},
	}

	applyStep := func(t *testing.T, dir, ref, slot, as string) {
		t.Helper()
		existing, err := LoadExisting(dir)
		if err != nil {
			t.Fatalf("LoadExisting before %s: %v", ref, err)
		}
		p := mustLoad(t, res, ref, slot, as, nil)
		p.Prompts = samplePrompts(p)
		plan, err := Build(baseSpec, []*plugin.Plugin{p}, existing)
		if err != nil {
			t.Fatalf("Day-2 Build(%s, slot=%s): %v", ref, slot, err)
		}
		if _, err := plan.Apply(dir, true); err != nil {
			t.Fatalf("Day-2 Apply(%s, slot=%s): %v", ref, slot, err)
		}
		assertValidAppliedProject(t, dir, nil)
	}

	seedProject := func(t *testing.T) string {
		t.Helper()
		initPlan, err := Build(baseSpec, []*plugin.Plugin{
			mustLoad(t, res, "go-fiber-service", plugin.SlotService, "api", nil),
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		if _, err := initPlan.Apply(dir, false); err != nil {
			t.Fatal(err)
		}
		const marker = "# KEEP THIS HAND-WRITTEN COMMENT"
		for _, rel := range []string{"plat5.yml", config.FileName} {
			p := filepath.Join(dir, rel)
			orig, _ := os.ReadFile(p)
			_ = os.WriteFile(p, []byte(marker+"\n"+string(orig)), 0o644)
		}
		return dir
	}

	assertComments := func(t *testing.T, dir string) {
		t.Helper()
		for _, rel := range []string{"plat5.yml", config.FileName} {
			after, _ := os.ReadFile(filepath.Join(dir, rel))
			if !strings.Contains(string(after), "# KEEP THIS HAND-WRITTEN COMMENT") {
				t.Errorf("hand-written comment lost in %s", rel)
			}
		}
	}

	t.Run("idp-auth0-back-to-plat5-auth", func(t *testing.T) {
		dir := seedProject(t)
		applyStep(t, dir, "auth0", plugin.SlotIdP, "")
		applyStep(t, dir, "plat5-auth", plugin.SlotIdP, "")
		localYML, _ := os.ReadFile(filepath.Join(dir, config.FileName))
		if strings.Contains(string(localYML), "idp_config:") {
			t.Fatalf("stale idp_config remained after switching back to plat5-auth:\n%s", localYML)
		}
		assertComments(t, dir)
	})

	t.Run("operator-idp-okta-back-to-plat5-auth", func(t *testing.T) {
		dir := seedProject(t)
		applyStep(t, dir, "okta", plugin.SlotOperatorIdP, "")
		applyStep(t, dir, "plat5-auth", plugin.SlotOperatorIdP, "")
		localYML, _ := os.ReadFile(filepath.Join(dir, config.FileName))
		if strings.Contains(string(localYML), "operator_idp_config:") {
			t.Fatalf("stale operator_idp_config remained after switching back to plat5-auth:\n%s", localYML)
		}
		assertComments(t, dir)
	})

	t.Run("authorizer-cerbos-and-topaz-back-to-plat5-rbac", func(t *testing.T) {
		for _, ext := range []string{"cerbos", "topaz", "custom-authzen"} {
			t.Run(ext, func(t *testing.T) {
				dir := seedProject(t)
				applyStep(t, dir, ext, plugin.SlotAuthorizer, "")
				applyStep(t, dir, "plat5-rbac", plugin.SlotAuthorizer, "")
				plat5YML, _ := os.ReadFile(filepath.Join(dir, "plat5.yml"))
				if strings.Contains(string(plat5YML), "authorizer:") {
					t.Fatalf("stale authorizer remained after switching from %s back to plat5-rbac:\n%s", ext, plat5YML)
				}
				assertComments(t, dir)
			})
		}
	})

	t.Run("observability-grafana-cloud-to-custom-otlp-to-local-lgtm", func(t *testing.T) {
		dir := seedProject(t)
		applyStep(t, dir, "grafana-cloud", plugin.SlotObservability, "")
		applyStep(t, dir, "custom-otlp", plugin.SlotObservability, "")
		afterCustom, _ := os.ReadFile(filepath.Join(dir, config.FileName))
		if strings.Contains(string(afterCustom), "Authorization:") {
			t.Fatalf("stale grafana-cloud otel.headers leaked after switching to custom-otlp:\n%s", afterCustom)
		}
		applyStep(t, dir, "local-lgtm", plugin.SlotObservability, "")
		afterLGTM, _ := os.ReadFile(filepath.Join(dir, config.FileName))
		if strings.Contains(string(afterLGTM), "otel:") {
			t.Fatalf("stale otel block remained after switching back to local-lgtm:\n%s", afterLGTM)
		}
		assertComments(t, dir)
	})

	t.Run("ci-deploy-and-second-service", func(t *testing.T) {
		dir := seedProject(t)
		applyStep(t, dir, "github-actions", plugin.SlotCI, "")
		applyStep(t, dir, "env-overlays", plugin.SlotDeploy, "")
		applyStep(t, dir, "go-fiber-service", plugin.SlotService, "orders")
		assertComments(t, dir)
	})
}

// TestCustomOIDCLiveVerifyWithTemplatedDefaultJWKS verifies that omitting
// jwks_uri on custom-oidc resolves its templated default from issuer before
// running wizard.RunVerifyCheck (Q-3, C4-4).
func TestCustomOIDCLiveVerifyWithTemplatedDefaultJWKS(t *testing.T) {
	res := siblingResolver(t)
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"keys":[]}`))
	}))
	defer srv.Close()

	p := mustLoad(t, res, "custom-oidc", plugin.SlotIdP, "", nil)
	p.Prompts = map[string]string{
		"issuer":   srv.URL,
		"audience": "https://api.example.com",
	}
	// Resolve templated defaults as collectMissingPrompts does.
	for _, pr := range p.Manifest.Prompts {
		if p.Prompts[pr.Key] == "" && pr.Default != "" {
			val, err := RenderPromptDefault(p.Manifest.Name, pr.Key, pr.Default, p.Prompts)
			if err != nil {
				t.Fatalf("RenderPromptDefault(%s): %v", pr.Key, err)
			}
			p.Prompts[pr.Key] = val
		}
	}
	if p.Prompts["jwks_uri"] != srv.URL+"/.well-known/jwks.json" {
		t.Fatalf("expected rendered default jwks_uri, got %q", p.Prompts["jwks_uri"])
	}

	outcome := wizard.RunVerifyCheck(context.Background(), p, srv.Client())
	if !outcome.OK || gotPath != "/.well-known/jwks.json" {
		t.Fatalf("verify failed: %+v (path=%q)", outcome, gotPath)
	}
}
