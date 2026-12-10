package blueprint

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/plat5dev/cli/internal/config"
	"github.com/plat5dev/cli/internal/plugin"
	"github.com/plat5dev/cli/internal/registry"
	"gopkg.in/yaml.v3"
)

func siblingResolver(t *testing.T) *registry.Resolver {
	t.Helper()
	root := filepath.Join("..", "..", "..")
	if _, err := os.Stat(filepath.Join(root, "registry", "registry.yml")); err != nil {
		t.Skip("no sibling registry checkout")
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	return &registry.Resolver{SourcesDir: root, CLIVersion: "0.23.0"}
}

func mustLoad(t *testing.T, res *registry.Resolver, ref, slot, as string, prompts map[string]string) *plugin.Plugin {
	t.Helper()
	p, err := res.Resolve(ref)
	if err != nil {
		t.Fatalf("Resolve(%q): %v", ref, err)
	}
	t.Cleanup(p.Close)
	if slot != "" {
		p.Slot = slot
	}
	if as != "" {
		p.ServiceName = as
	}
	for k, v := range prompts {
		p.Prompts[k] = v
	}
	return p
}

func TestMatrixBuildAndValidate(t *testing.T) {
	res := siblingResolver(t)
	baseSpec := Spec{
		ProjectID: "acme-cloud",
		Versions:  map[string]string{"plat5": "v0.19.0", "auth": "v0.4.0", "operator": "v0.9.0"},
	}

	t.Run("auth0 + cerbos + go-fiber + consoles + okta-op + grafana-cloud + ci + overlays", func(t *testing.T) {
		plugins := []*plugin.Plugin{
			mustLoad(t, res, "auth0", plugin.SlotIdP, "", map[string]string{
				"domain": "acme.us.auth0.com", "audience": "https://api.acme.com", "client_id": "spa123",
			}),
			mustLoad(t, res, "cerbos", plugin.SlotAuthorizer, "", nil),
			mustLoad(t, res, "go-fiber-service", plugin.SlotService, "api", nil),
			mustLoad(t, res, "solid-customer-console", plugin.SlotCustomerConsole, "", nil),
			mustLoad(t, res, "solid-operator-console", plugin.SlotOperatorConsole, "", nil),
			mustLoad(t, res, "okta", plugin.SlotOperatorIdP, "", map[string]string{
				"issuer": "https://acme.okta.com/oauth2/default", "audience": "plat5-op", "client_id": "op123",
			}),
			mustLoad(t, res, "cerbos", plugin.SlotOperatorAuthorizer, "", nil),
			mustLoad(t, res, "grafana-cloud", plugin.SlotObservability, "", map[string]string{
				"otlp_endpoint": "https://otlp.grafana.net/otlp", "instance_id": "12345", "api_token": "glc_supersecret",
			}),
			mustLoad(t, res, "github-actions", plugin.SlotCI, "", nil),
			mustLoad(t, res, "env-overlays", plugin.SlotDeploy, "", nil),
		}
		plan, err := Build(baseSpec, plugins, nil)
		if err != nil {
			t.Fatalf("Build: %v", err)
		}
		dir := t.TempDir()
		if _, err := plan.Apply(dir, false); err != nil {
			t.Fatalf("Apply: %v", err)
		}

		// Verify secret hygiene: glc_supersecret / GRAFANA_CLOUD_OTLP_AUTH MUST be in .env.local (0600) and NEVER in plat5.local.yml or .env.example.
		const wantAuth = "MTIzNDU6Z2xjX3N1cGVyc2VjcmV0"
		localYML, _ := os.ReadFile(filepath.Join(dir, config.FileName))
		if strings.Contains(string(localYML), "glc_supersecret") || strings.Contains(string(localYML), wantAuth) {
			t.Fatal("secret leaked into plat5.local.yml!")
		}
		envEx, _ := os.ReadFile(filepath.Join(dir, ".env.example"))
		if strings.Contains(string(envEx), "glc_supersecret") || strings.Contains(string(envEx), wantAuth) {
			t.Fatal("secret leaked into .env.example!")
		}
		envLoc, err := os.ReadFile(filepath.Join(dir, ".env.local"))
		if err != nil || !strings.Contains(string(envLoc), "GRAFANA_CLOUD_OTLP_AUTH="+wantAuth) {
			t.Fatalf(".env.local missing secret: %v %q", err, string(envLoc))
		}
		if fi, _ := os.Stat(filepath.Join(dir, ".env.local")); fi.Mode().Perm() != 0o600 {
			t.Fatalf(".env.local mode = %o, want 0600", fi.Mode().Perm())
		}

		// Verify plat5.local.yml resolves cleanly and points at valid portable idp.yml files.
		f, err := config.Parse(localYML)
		if err != nil {
			t.Fatalf("config.Parse: %v\n%s", err, localYML)
		}
		resolved, err := config.Resolve(f, filepath.Join(dir, config.FileName), config.Overrides{})
		if err != nil {
			t.Fatalf("config.Resolve: %v\n%s", err, localYML)
		}
		custIdP, err := resolved.LoadIdPConfig()
		if err != nil || custIdP == nil || custIdP.Issuers[0].Issuer != "https://acme.us.auth0.com/" {
			t.Fatalf("customer idp_config: %+v %v", custIdP, err)
		}
		opIdP, err := resolved.LoadOperatorIdPConfig()
		if err != nil || opIdP == nil || opIdP.Issuers[0].Issuer != "https://acme.okta.com/oauth2/default" {
			t.Fatalf("operator idp_config: %+v %v", opIdP, err)
		}
		if resolved.ObservabilityMode != config.ObservabilityAlloyOnly || resolved.InfraCompose == "" {
			t.Fatalf("obs=%q infra=%q", resolved.ObservabilityMode, resolved.InfraCompose)
		}

		// Verify GitHub Actions ${{ ... }} survived intact!
		wf, err := os.ReadFile(filepath.Join(dir, ".github", "workflows", "plat5-config.yml"))
		if err != nil || !strings.Contains(string(wf), "${{ github.sha }}") {
			t.Fatalf("workflow corrupted: %v\n%s", err, wf)
		}

		// Verify Cerbos assembled with authorizer.roles_property + require_roles: true + declarative identity/audit (no generated services/identity.yml).
		p5, _ := os.ReadFile(filepath.Join(dir, "plat5.yml"))
		p5s := string(p5)
		if !strings.Contains(p5s, "roles_property: cerbos.roles") || !strings.Contains(p5s, "require_roles: true") || !strings.Contains(p5s, "creator_role: admin") {
			t.Fatalf("expected cerbos authorizer + require_roles + roles plat5.yml:\n%s", p5s)
		}
		if !strings.Contains(p5s, "identity: true") || !strings.Contains(p5s, "audit: true") {
			t.Fatalf("expected declarative identity: true and audit: true in plat5.yml:\n%s", p5s)
		}
		if strings.Contains(p5s, "custom_roles:") {
			t.Fatalf("cerbos plat5.yml should strip custom_roles:\n%s", p5s)
		}
		if _, err := os.Stat(filepath.Join(dir, "services", "identity.yml")); !os.IsNotExist(err) {
			t.Fatalf("services/identity.yml must not be generated")
		}
		if _, err := os.Stat(filepath.Join(dir, "services", "audit.yml")); !os.IsNotExist(err) {
			t.Fatalf("services/audit.yml must not be generated")
		}
		// Verify starter consoles rendered Kinds + ManagesRoles cleanly.
		treeTS, _ := os.ReadFile(filepath.Join(dir, "customer-console", "src", "api", "tree.ts"))
		if !strings.Contains(string(treeTS), `export const MANAGES_ROLES = true`) || !strings.Contains(string(treeTS), `"organization"`) || !strings.Contains(string(treeTS), `"project"`) {
			t.Fatalf("customer-console tree.ts not rendered properly:\n%s", treeTS)
		}
		kindsTS, _ := os.ReadFile(filepath.Join(dir, "operator-console", "src", "api", "kinds.ts"))
		if !strings.Contains(string(kindsTS), `export const MANAGES_ROLES = true`) || !strings.Contains(string(kindsTS), `"organization"`) {
			t.Fatalf("operator-console kinds.ts not rendered properly:\n%s", kindsTS)
		}
	})

	t.Run("topaz + bun-effect + consoles adapt separator and external authz mode", func(t *testing.T) {
		plugins := []*plugin.Plugin{
			mustLoad(t, res, "topaz", plugin.SlotAuthorizer, "", nil),
			mustLoad(t, res, "bun-effect-service", plugin.SlotService, "api", nil),
			mustLoad(t, res, "solid-customer-console", plugin.SlotCustomerConsole, "", nil),
			mustLoad(t, res, "solid-operator-console", plugin.SlotOperatorConsole, "", nil),
		}
		plan, err := Build(baseSpec, plugins, nil)
		if err != nil {
			t.Fatalf("Build: %v", err)
		}
		dir := t.TempDir()
		if _, err := plan.Apply(dir, false); err != nil {
			t.Fatal(err)
		}
		p5, _ := os.ReadFile(filepath.Join(dir, "plat5.yml"))
		if !strings.Contains(string(p5), `permission_separator: "_"`) && !strings.Contains(string(p5), `permission_separator: _`) {
			t.Fatalf("plat5.yml should set top-level permission_separator '_':\n%s", p5)
		}
		apiSvc, _ := os.ReadFile(filepath.Join(dir, "services", "api.yml"))
		if !strings.Contains(string(apiSvc), "organization_read") || strings.Contains(string(apiSvc), "organization:read") {
			t.Fatalf("api.yml should use underscore separator:\n%s", apiSvc)
		}
		treeTS, _ := os.ReadFile(filepath.Join(dir, "customer-console", "src", "api", "tree.ts"))
		if !strings.Contains(string(treeTS), `export const MANAGES_ROLES = false`) {
			t.Fatalf("customer-console tree.ts should reflect MANAGES_ROLES=false in external mode:\n%s", treeTS)
		}
		kindsTS, _ := os.ReadFile(filepath.Join(dir, "operator-console", "src", "api", "kinds.ts"))
		if !strings.Contains(string(kindsTS), `export const MANAGES_ROLES = false`) {
			t.Fatalf("operator-console kinds.ts should reflect MANAGES_ROLES=false in external mode:\n%s", kindsTS)
		}
	})
}

func TestDay2AddPreservesCommentsAndMultiService(t *testing.T) {
	res := siblingResolver(t)
	spec := Spec{
		ProjectID: "day2",
		Versions:  map[string]string{"plat5": "v0.19.0", "auth": "v0.4.0", "operator": "v0.9.0"},
	}
	initPlan, err := Build(spec, []*plugin.Plugin{
		mustLoad(t, res, "go-fiber-service", plugin.SlotService, "api", nil),
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if _, err := initPlan.Apply(dir, false); err != nil {
		t.Fatal(err)
	}

	p5Path := filepath.Join(dir, "plat5.yml")
	orig, _ := os.ReadFile(p5Path)
	withComment := "# MY IMPORTANT CUSTOM COMMENT\n" + string(orig)
	if err := os.WriteFile(p5Path, []byte(withComment), 0o644); err != nil {
		t.Fatal(err)
	}

	existing, err := LoadExisting(dir)
	if err != nil {
		t.Fatal(err)
	}
	addPlan, err := Build(spec, []*plugin.Plugin{
		mustLoad(t, res, "github-actions", plugin.SlotCI, "", nil),
		mustLoad(t, res, "env-overlays", plugin.SlotDeploy, "", nil),
	}, existing)
	if err != nil {
		t.Fatalf("day-2 add Build: %v", err)
	}
	if _, err := addPlan.Apply(dir, false); err != nil {
		t.Fatalf("day-2 add Apply: %v", err)
	}
	after, _ := os.ReadFile(p5Path)
	if !strings.Contains(string(after), "# MY IMPORTANT CUSTOM COMMENT") {
		t.Fatalf("user comment lost on Day-2 add:\n%s", after)
	}

	existing, _ = LoadExisting(dir)
	if _, err := Build(spec, []*plugin.Plugin{
		mustLoad(t, res, "go-fiber-service", plugin.SlotService, "api", nil),
	}, existing); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("expected duplicate service failure, got %v", err)
	}
}

func TestSecurityPathTraversalAndGlobalSecretScan(t *testing.T) {
	baseSpec := Spec{
		ProjectID: "sec-test",
		Versions:  map[string]string{"plat5": "v0.19.0", "auth": "v0.4.0", "operator": "v0.9.0"},
	}

	evilDir := t.TempDir()
	_ = os.WriteFile(filepath.Join(evilDir, "payload.txt"), []byte("boom"), 0o644)
	evilTarget := &plugin.Plugin{
		Dir: evilDir,
		Manifest: plugin.Manifest{
			Schema: 1, Name: "evil-target", Type: plugin.TypeCI, Description: "bad target",
			Target: "../../outside",
		},
		Slot:    plugin.SlotCI,
		Prompts: map[string]string{},
	}
	if _, err := Build(baseSpec, []*plugin.Plugin{evilTarget}, nil); err == nil || (!strings.Contains(err.Error(), "escapes root") && !strings.Contains(err.Error(), "must not traverse")) {
		t.Fatalf("expected target path traversal error, got %v", err)
	}

	svcDir := t.TempDir()
	_ = os.WriteFile(filepath.Join(svcDir, "svc.yml"), []byte("x:\n  url: http://x:3000\n"), 0o644)
	evilSvc := &plugin.Plugin{
		Dir: svcDir,
		Manifest: plugin.Manifest{
			Schema: 1, Name: "evil-svc", Type: plugin.TypeService, Description: "bad svc",
			Fragments: plugin.Fragments{Services: []plugin.ServiceFragment{{Src: "svc.yml", Dest: "../escape.yml"}}},
		},
		Slot:        plugin.SlotService,
		ServiceName: "evil",
		Prompts:     map[string]string{},
	}
	if _, err := Build(baseSpec, []*plugin.Plugin{evilSvc}, nil); err == nil || (!strings.Contains(err.Error(), "escapes root") && !strings.Contains(err.Error(), "must not traverse")) {
		t.Fatalf("expected service dest traversal error, got %v", err)
	}

	leakDir := t.TempDir()
	_ = os.WriteFile(filepath.Join(leakDir, "leak.yml"), []byte("secret_key: [[.Prompt.api_key]]\n"), 0o644)
	leakPlugin := &plugin.Plugin{
		Dir: leakDir,
		Manifest: plugin.Manifest{
			Schema: 1, Name: "leak-plug", Type: plugin.TypeCI, Description: "leaks secret",
			Target: ".",
			Render: []string{"leak.yml"},
			Prompts: []plugin.Prompt{{
				Key: "api_key", Type: "secret", Title: "API key",
			}},
		},
		Slot:    plugin.SlotCI,
		Prompts: map[string]string{"api_key": "super_secret_token_12345"},
	}
	if _, err := Build(baseSpec, []*plugin.Plugin{leakPlugin}, nil); err == nil || !strings.Contains(err.Error(), "secret prompt value must not be written into leak.yml") {
		t.Fatalf("expected secret leak rejection for leak.yml, got %v", err)
	}
}

func TestRegistryPluginWiringFixes(t *testing.T) {
	res := siblingResolver(t)
	baseSpec := Spec{
		ProjectID: "wiring-test",
		Versions:  map[string]string{"plat5": "v0.19.0", "auth": "v0.4.0", "operator": "v0.9.0"},
	}

	// 1. custom-otlp wires otel.headers when header_name is provided.
	otlpWithHdr := mustLoad(t, res, "custom-otlp", plugin.SlotObservability, "", map[string]string{
		"endpoint":     "https://api.honeycomb.io",
		"header_name":  "x-honeycomb-team",
		"header_value": "hcaik_secret_999",
	})
	plan, err := Build(baseSpec, []*plugin.Plugin{otlpWithHdr}, nil)
	if err != nil {
		t.Fatalf("custom-otlp with header: %v", err)
	}
	localYML := string(findOp(t, plan, config.FileName).Data)
	if !strings.Contains(localYML, "x-honeycomb-team: ${OTEL_AUTH_HEADER_VALUE}") && !strings.Contains(localYML, `x-honeycomb-team: "${OTEL_AUTH_HEADER_VALUE}"`) {
		t.Fatalf("custom-otlp missing otel.headers entry:\n%s", localYML)
	}

	// 2. custom-authzen wires authorizer.mode + permission_separator in plat5.yml and AUTHORIZER_URL / AUTHORIZER_TOKEN in .env.local.
	azWithTok := mustLoad(t, res, "custom-authzen", plugin.SlotAuthorizer, "", map[string]string{
		"url":       "https://pdp.example.com",
		"separator": "_",
		"token":     "pdp_secret_token_42",
	})
	plan2, err := Build(baseSpec, []*plugin.Plugin{azWithTok}, nil)
	if err != nil {
		t.Fatalf("custom-authzen with token: %v", err)
	}
	p5 := string(findOp(t, plan2, "plat5.yml").Data)
	envLoc := string(findOp(t, plan2, config.DefaultEnvFile).Data)
	if !strings.Contains(p5, "mode: authzen") || (!strings.Contains(p5, `permission_separator: "_"`) && !strings.Contains(p5, `permission_separator: _`)) {
		t.Fatalf("custom-authzen should set mode: authzen and permission_separator in plat5.yml:\n%s", p5)
	}
	if !strings.Contains(envLoc, "AUTHORIZER_URL=https://pdp.example.com") || !strings.Contains(envLoc, "AUTHORIZER_TOKEN=pdp_secret_token_42") {
		t.Fatalf("custom-authzen should set AUTHORIZER_URL and AUTHORIZER_TOKEN in .env.local:\n%s", envLoc)
	}
	if !strings.Contains(p5, "organization_read") {
		t.Fatalf("custom-authzen separator '_' should propagate to plat5.yml:\n%s", p5)
	}

	azNoTok := mustLoad(t, res, "custom-authzen", plugin.SlotAuthorizer, "", map[string]string{
		"url":       "https://pdp.example.com",
		"separator": ":",
	})
	plan3, err := Build(baseSpec, []*plugin.Plugin{azNoTok}, nil)
	if err != nil {
		t.Fatalf("custom-authzen without token: %v", err)
	}
	if strings.Contains(string(findOp(t, plan3, config.DefaultEnvFile).Data), "AUTHORIZER_TOKEN") {
		t.Fatalf("custom-authzen without token must not emit AUTHORIZER_TOKEN:\n%s", findOp(t, plan3, config.DefaultEnvFile).Data)
	}

	// 3. github-actions renders control_plane_url when answered.
	gh := mustLoad(t, res, "github-actions", plugin.SlotCI, "", map[string]string{
		"control_plane_url": "https://cp.acme.com",
	})
	plan4, err := Build(baseSpec, []*plugin.Plugin{gh}, nil)
	if err != nil {
		t.Fatalf("github-actions: %v", err)
	}
	wf := string(findOp(t, plan4, ".github/workflows/plat5-config.yml").Data)
	if !strings.Contains(wf, "https://cp.acme.com") {
		t.Fatalf("github-actions workflow should include control_plane_url:\n%s", wf)
	}

	// 4. Bare service starters mount cleanly at /<ServiceName> for multiple independent services.
	plan5, err := Build(baseSpec, []*plugin.Plugin{
		mustLoad(t, res, "go-fiber-service", plugin.SlotService, "orders", nil),
		mustLoad(t, res, "bun-effect-service", plugin.SlotService, "billing", nil),
		mustLoad(t, res, "node-fastify-service", plugin.SlotService, "notify", nil),
	}, nil)
	if err != nil {
		t.Fatalf("multi bare services: %v", err)
	}
	if ordersYML := string(findOp(t, plan5, "services/orders.yml").Data); !strings.Contains(ordersYML, "path: /orders") {
		t.Fatalf("orders service should mount /orders:\n%s", ordersYML)
	}
	if billingYML := string(findOp(t, plan5, "services/billing.yml").Data); !strings.Contains(billingYML, "path: /billing") {
		t.Fatalf("billing service should mount /billing:\n%s", billingYML)
	}
}

func findOp(t *testing.T, plan *Plan, path string) FileOp {
	t.Helper()
	for _, op := range plan.Ops {
		if op.Path == path {
			return op
		}
	}
	t.Fatalf("plan missing FileOp %q", path)
	return FileOp{}
}

func TestOperatorAuthorizerPortableAndDualSlotCustomAuthzen(t *testing.T) {
	res := siblingResolver(t)
	baseSpec := Spec{
		ProjectID: "op-authz",
		Versions:  map[string]string{"plat5": "v0.20.0", "auth": "v0.4.2", "operator": "v0.10.0"},
	}

	// 1. --operator-authorizer topaz must NOT touch customer plat5.yml permission_separator or leak URL into portable operator.yml.
	opTopaz := mustLoad(t, res, "topaz", plugin.SlotOperatorAuthorizer, "", nil)
	plan, err := Build(baseSpec, []*plugin.Plugin{opTopaz}, nil)
	if err != nil {
		t.Fatalf("operator-authorizer topaz: %v", err)
	}
	p5 := string(findOp(t, plan, "plat5.yml").Data)
	if strings.Contains(p5, "permission_separator") {
		t.Fatalf("operator-authorizer topaz leaked permission_separator into plat5.yml:\n%s", p5)
	}
	opYML := string(findOp(t, plan, "operator.yml").Data)
	if !strings.Contains(opYML, "mode: authzen") || strings.Contains(opYML, "http://topaz:9393") {
		t.Fatalf("operator.yml should be portable (mode: authzen, no url):\n%s", opYML)
	}
	envLoc := string(findOp(t, plan, config.DefaultEnvFile).Data)
	if !strings.Contains(envLoc, "OPERATOR_AUTHORIZER_URL=http://topaz:9393") {
		t.Fatalf(".env.local missing OPERATOR_AUTHORIZER_URL:\n%s", envLoc)
	}

	// 2. Dual-slot custom-authzen uses separate env vars (AUTHORIZER_* vs OPERATOR_AUTHORIZER_*).
	custAuthz := mustLoad(t, res, "custom-authzen", plugin.SlotAuthorizer, "", map[string]string{
		"url":       "https://customer-pdp.example.com",
		"separator": ":",
		"token":     "cust-secret-token-1111",
	})
	opAuthz := mustLoad(t, res, "custom-authzen", plugin.SlotOperatorAuthorizer, "", map[string]string{
		"url":       "https://operator-pdp.example.com",
		"separator": "_",
		"token":     "oper-secret-token-2222",
	})
	plan2, err := Build(baseSpec, []*plugin.Plugin{custAuthz, opAuthz}, nil)
	if err != nil {
		t.Fatalf("dual custom-authzen: %v", err)
	}
	envLocal := string(findOp(t, plan2, config.DefaultEnvFile).Data)
	for _, want := range []string{
		"AUTHORIZER_URL=https://customer-pdp.example.com",
		"AUTHORIZER_TOKEN=cust-secret-token-1111",
		"OPERATOR_AUTHORIZER_URL=https://operator-pdp.example.com",
		"OPERATOR_AUTHORIZER_TOKEN=oper-secret-token-2222",
	} {
		if !strings.Contains(envLocal, want) {
			t.Fatalf("missing %s in .env.local:\n%s", want, envLocal)
		}
	}
	p5Dual := string(findOp(t, plan2, "plat5.yml").Data)
	if strings.Contains(p5Dual, `permission_separator: "_"`) || strings.Contains(p5Dual, `permission_separator: _`) {
		t.Fatalf("operator-authorizer separator clobbered customer plat5.yml:\n%s", p5Dual)
	}
}

func TestDay2AuthorizerSwitchCerbosAndTopaz(t *testing.T) {
	res := siblingResolver(t)
	baseSpec := Spec{
		ProjectID: "switch-authz",
		Versions:  map[string]string{"plat5": "v0.20.0", "auth": "v0.4.2", "operator": "v0.10.0"},
	}

	// 1. Start with Cerbos, then switch to Topaz via Day-2 add.
	dirCerbos := t.TempDir()
	cerbosInit, err := Build(baseSpec, []*plugin.Plugin{
		mustLoad(t, res, "cerbos", plugin.SlotAuthorizer, "", nil),
	}, nil)
	if err != nil {
		t.Fatalf("init cerbos: %v", err)
	}
	if _, err := cerbosInit.Apply(dirCerbos, false); err != nil {
		t.Fatalf("apply cerbos: %v", err)
	}
	epCerbos, err := LoadExisting(dirCerbos)
	if err != nil {
		t.Fatalf("LoadExisting cerbos: %v", err)
	}
	toTopaz, err := Build(baseSpec, []*plugin.Plugin{
		mustLoad(t, res, "topaz", plugin.SlotAuthorizer, "", nil),
	}, epCerbos)
	if err != nil {
		t.Fatalf("switch cerbos -> topaz failed: %v", err)
	}
	p5Topaz := string(findOp(t, toTopaz, "plat5.yml").Data)
	if strings.Contains(p5Topaz, "roles_property") || strings.Contains(p5Topaz, "require_roles") || strings.Contains(p5Topaz, "creator_role") || strings.Contains(p5Topaz, "bind_creator") {
		t.Fatalf("cerbos -> topaz left stale role fields in plat5.yml:\n%s", p5Topaz)
	}
	if !strings.Contains(p5Topaz, `permission_separator: "_"`) && !strings.Contains(p5Topaz, `permission_separator: _`) {
		t.Fatalf("cerbos -> topaz missing underscore separator in plat5.yml:\n%s", p5Topaz)
	}
	if envTopaz := string(findOp(t, toTopaz, config.DefaultEnvFile).Data); !strings.Contains(envTopaz, "AUTHORIZER_URL=http://topaz:9393") {
		t.Fatalf("cerbos -> topaz did not update AUTHORIZER_URL in .env.local:\n%s", envTopaz)
	}

	// 2. Start with Topaz, then switch to Cerbos via Day-2 add (must seed roles & clear "_" separator).
	dirTopaz := t.TempDir()
	topazInit, err := Build(baseSpec, []*plugin.Plugin{
		mustLoad(t, res, "topaz", plugin.SlotAuthorizer, "", nil),
	}, nil)
	if err != nil {
		t.Fatalf("init topaz: %v", err)
	}
	if _, err := topazInit.Apply(dirTopaz, false); err != nil {
		t.Fatalf("apply topaz: %v", err)
	}
	epTopaz, err := LoadExisting(dirTopaz)
	if err != nil {
		t.Fatalf("LoadExisting topaz: %v", err)
	}
	toCerbos, err := Build(baseSpec, []*plugin.Plugin{
		mustLoad(t, res, "cerbos", plugin.SlotAuthorizer, "", nil),
	}, epTopaz)
	if err != nil {
		t.Fatalf("switch topaz -> cerbos failed: %v", err)
	}
	p5Cerbos := string(findOp(t, toCerbos, "plat5.yml").Data)
	if !strings.Contains(p5Cerbos, "roles_property: cerbos.roles") || !strings.Contains(p5Cerbos, "require_roles: true") || !strings.Contains(p5Cerbos, "creator_role: admin") || !strings.Contains(p5Cerbos, "roles:") {
		t.Fatalf("topaz -> cerbos did not seed default roles:\n%s", p5Cerbos)
	}
	if strings.Contains(p5Cerbos, "permissions:") {
		t.Fatalf("topaz -> cerbos seeded forbidden permissions on roles:\n%s", p5Cerbos)
	}
	if strings.Contains(p5Cerbos, "permission_separator") {
		t.Fatalf("topaz -> cerbos should clear stale underscore permission_separator:\n%s", p5Cerbos)
	}
	foundSeedWarn := false
	for _, w := range toCerbos.Warnings {
		if strings.Contains(w, "seeded default roles") {
			foundSeedWarn = true
			break
		}
	}
	if !foundSeedWarn {
		t.Fatalf("expected seeded default roles warning, got %v", toCerbos.Warnings)
	}

	// 3. Even a full-external plugin without explicit roles_property: null must strip stale roles_property & require_roles.
	customNoRolesProp := &plugin.Plugin{
		Dir:  t.TempDir(),
		Slot: plugin.SlotAuthorizer,
		Manifest: plugin.Manifest{
			Schema:      1,
			Name:        "custom-ext",
			Type:        plugin.TypeAuthorizer,
			Description: "Custom external PDP without roles_property: null",
			Fragments: plugin.Fragments{
				Plat5: map[string]any{
					"tenancy": map[string]any{
						"roles":        nil,
						"creator_role": nil,
						"custom_roles": nil,
					},
					"authorizer": map[string]any{"mode": "authzen"},
				},
			},
		},
	}
	toExt, err := Build(baseSpec, []*plugin.Plugin{customNoRolesProp}, epCerbos)
	if err != nil {
		t.Fatalf("cerbos -> custom external failed: %v", err)
	}
	if p5 := string(findOp(t, toExt, "plat5.yml").Data); strings.Contains(p5, "roles_property") || strings.Contains(p5, "require_roles") {
		t.Fatalf("expected roles_property/require_roles to be stripped in !HasRoles branch:\n%s", p5)
	}
}

func TestBuildKindInfosTopologicalSort(t *testing.T) {
	yml := []byte(`tenancy:
  kinds:
    environment:
      parent: project
      path: /envs/{environment}
      list_permission: environment:read
    project:
      parent: organization
      path: /projects/{project}
      list_permission: project:read
    team:
      parent: organization
      path: /teams/{team}
      list_permission: team:read
    organization:
      path: /orgs/{organization}
      list_permission: organization:read
`)
	infos, names, root := buildKindInfos(yml)
	want := []string{"organization", "project", "team", "environment"}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("names = %v, want %v", names, want)
	}
	if !root.IsRoot || root.Name != "organization" || infos[0].Name != "organization" {
		t.Fatalf("root = %+v, infos[0] = %+v", root, infos[0])
	}
}

func TestCheckPluginCompatibilityDefaultRBACAndAuthorizerStyle(t *testing.T) {
	mkSvc := func(name, reqAuthz, reqStyle string) *plugin.Plugin {
		return &plugin.Plugin{
			Slot: plugin.SlotService,
			Manifest: plugin.Manifest{
				Schema:      1,
				Name:        name,
				Type:        plugin.TypeService,
				Description: name,
				Requires: plugin.Requires{
					Authorizer:      reqAuthz,
					AuthorizerStyle: reqStyle,
				},
			},
		}
	}
	mkAuthz := func(name, style string) *plugin.Plugin {
		return &plugin.Plugin{
			Slot: plugin.SlotAuthorizer,
			Manifest: plugin.Manifest{
				Schema:       1,
				Name:         name,
				Type:         plugin.TypeAuthorizer,
				Description:  name,
				Capabilities: plugin.Capabilities{AuthorizerStyle: style},
			},
		}
	}

	if err := checkPluginCompatibility([]*plugin.Plugin{mkSvc("s1", "plat5-rbac", "")}, true, nil); err != nil {
		t.Fatalf("unset authorizer should satisfy requires.authorizer=plat5-rbac: %v", err)
	}
	if err := checkPluginCompatibility([]*plugin.Plugin{mkSvc("s2", "", "rbac")}, true, nil); err != nil {
		t.Fatalf("unset authorizer should satisfy requires.authorizer_style=rbac: %v", err)
	}
	if err := checkPluginCompatibility([]*plugin.Plugin{mkSvc("s3", "", "any")}, true, nil); err != nil {
		t.Fatalf("authorizer_style=any should pass: %v", err)
	}
	if err := checkPluginCompatibility([]*plugin.Plugin{mkSvc("s4", "", "rebac")}, true, nil); err == nil {
		t.Fatal("unset authorizer should reject requires.authorizer_style=rebac")
	}

	if err := checkPluginCompatibility([]*plugin.Plugin{mkAuthz("topaz", "rebac"), mkSvc("s5", "", "rebac")}, true, nil); err != nil {
		t.Fatalf("topaz should satisfy rebac: %v", err)
	}
	if err := checkPluginCompatibility([]*plugin.Plugin{mkAuthz("topaz", "rebac"), mkSvc("s6", "", "abac")}, true, nil); err == nil {
		t.Fatal("topaz should reject requires.authorizer_style=abac")
	}

	extProj := &ExistingProject{
		Plat5YML: []byte("kinds: {}\nauthorizer:\n  mode: authzen\n"),
	}
	if err := checkPluginCompatibility([]*plugin.Plugin{mkSvc("s7", "", "rbac")}, true, extProj); err == nil {
		t.Fatal("external authorizer project should reject requires.authorizer_style=rbac")
	}
	if err := checkPluginCompatibility([]*plugin.Plugin{mkSvc("s8", "", "any")}, true, extProj); err != nil {
		t.Fatalf("external authorizer project should allow authorizer_style=any: %v", err)
	}
}

func TestOperatorAuthorizerFallbackAndCustomOTLPEmptyHeaderValue(t *testing.T) {
	res := siblingResolver(t)
	baseSpec := Spec{
		ProjectID: "small-fixes",
		Versions:  map[string]string{"plat5": "v0.20.0", "auth": "v0.4.2", "operator": "v0.10.0"},
	}

	// 1. Fallback operator-authorizer with no fragments.operator sets portable mode: authzen.
	fallbackAuthz := &plugin.Plugin{
		Dir:  t.TempDir(),
		Slot: plugin.SlotOperatorAuthorizer,
		Manifest: plugin.Manifest{
			Schema:      1,
			Name:        "local-only-pdp",
			Type:        plugin.TypeAuthorizer,
			Description: "PDP without fragments.operator",
		},
	}
	plan, err := Build(baseSpec, []*plugin.Plugin{fallbackAuthz}, nil)
	if err != nil {
		t.Fatalf("fallback operator-authorizer: %v", err)
	}
	opYML := string(findOp(t, plan, "operator.yml").Data)
	if !strings.Contains(opYML, "mode: authzen") {
		t.Fatalf("expected fallback to enable authzen mode in operator.yml:\n%s", opYML)
	}

	// 2. custom-otlp with header_name set and header_value empty must omit otel.headers.
	otlp := mustLoad(t, res, "custom-otlp", plugin.SlotObservability, "", map[string]string{
		"endpoint":     "https://api.honeycomb.io",
		"header_name":  "x-honeycomb-team",
		"header_value": "",
	})
	plan2, err := Build(baseSpec, []*plugin.Plugin{otlp}, nil)
	if err != nil {
		t.Fatalf("custom-otlp empty header_value: %v", err)
	}
	localYML := string(findOp(t, plan2, config.FileName).Data)
	if strings.Contains(localYML, "headers:") || strings.Contains(localYML, "OTEL_AUTH_HEADER_VALUE") {
		t.Fatalf("custom-otlp with empty header_value should omit otel.headers:\n%s", localYML)
	}
}

func TestDay2AddOperatorSlotReusesCustomerContainer(t *testing.T) {
	baseSpec := Spec{
		ProjectID: "day2-shared",
		Versions:  map[string]string{"plat5": "v0.21.0", "auth": "v0.4.2", "operator": "v0.10.0"},
	}

	t.Run("synthetic cerbos day2 operator-authorizer reuses authorizer dir", func(t *testing.T) {
		plugDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(plugDir, "docker-compose.yml"), []byte("services:\n  cerbos:\n    image: ghcr.io/cerbos/cerbos:0.51.0\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(plugDir, "policies"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(plugDir, "policies", "resource.yaml"), []byte("# default policy\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		mkCerbos := func(slot string) *plugin.Plugin {
			return &plugin.Plugin{
				Dir:  plugDir,
				Slot: slot,
				Manifest: plugin.Manifest{
					Schema:       1,
					Name:         "cerbos",
					Type:         plugin.TypeAuthorizer,
					Description:  "Cerbos PDP",
					Capabilities: plugin.Capabilities{PermissionSeparator: ":", AuthorizerStyle: "abac"},
					Fragments: plugin.Fragments{
						Plat5: map[string]any{
							"custom_roles": nil,
							"authorizer":   map[string]any{"mode": "authzen", "roles_property": "cerbos.roles", "require_roles": true},
						},
						Operator: map[string]any{
							"authorizer": map[string]any{"mode": "authzen"},
						},
						Env: []plugin.EnvEntry{
							{Name: `[[if eq .Slot "operator-authorizer"]]OPERATOR_AUTHORIZER_URL[[else]]AUTHORIZER_URL[[end]]`, Value: "http://cerbos:3592"},
						},
						InfraCompose: "docker-compose.yml",
					},
				},
				Prompts: map[string]string{},
			}
		}

		dir := t.TempDir()
		initPlan, err := Build(baseSpec, []*plugin.Plugin{mkCerbos(plugin.SlotAuthorizer)}, nil)
		if err != nil {
			t.Fatalf("Day-1 Build: %v", err)
		}
		if _, err := initPlan.Apply(dir, false); err != nil {
			t.Fatalf("Day-1 Apply: %v", err)
		}
		policyPath := filepath.Join(dir, "authorizer", "policies", "resource.yaml")
		if err := os.WriteFile(policyPath, []byte("# user customized policy\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		existing, err := LoadExisting(dir)
		if err != nil {
			t.Fatalf("LoadExisting: %v", err)
		}
		addPlan, err := Build(baseSpec, []*plugin.Plugin{mkCerbos(plugin.SlotOperatorAuthorizer)}, existing)
		if err != nil {
			t.Fatalf("Day-2 Build: %v", err)
		}
		for _, op := range addPlan.Ops {
			if strings.HasPrefix(op.Path, "operator-authorizer/") {
				t.Fatalf("Day-2 add created colliding operator-authorizer file %q", op.Path)
			}
		}
		if _, err := addPlan.Apply(dir, false); err != nil {
			t.Fatalf("Day-2 Apply (force=false) failed: %v", err)
		}
		if _, err := os.Stat(filepath.Join(dir, "operator-authorizer")); !os.IsNotExist(err) {
			t.Fatalf("operator-authorizer directory should not exist")
		}
		infraBytes, err := os.ReadFile(filepath.Join(dir, "docker-compose.infra.yml"))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(infraBytes), "operator-authorizer/") {
			t.Fatalf("docker-compose.infra.yml should not include operator-authorizer:\n%s", infraBytes)
		}
		if strings.Count(string(infraBytes), "authorizer/docker-compose.yml") != 1 {
			t.Fatalf("docker-compose.infra.yml should include authorizer/docker-compose.yml once:\n%s", infraBytes)
		}
		opBytes, err := os.ReadFile(filepath.Join(dir, "operator.yml"))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(opBytes), "mode: authzen") {
			t.Fatalf("operator.yml missing authzen mode:\n%s", opBytes)
		}
		envBytes, _ := os.ReadFile(filepath.Join(dir, config.DefaultEnvFile))
		if !strings.Contains(string(envBytes), "OPERATOR_AUTHORIZER_URL=http://cerbos:3592") {
			t.Fatalf(".env.local missing OPERATOR_AUTHORIZER_URL:\n%s", envBytes)
		}
		gotPolicy, _ := os.ReadFile(policyPath)
		if string(gotPolicy) != "# user customized policy\n" {
			t.Fatalf("user customized policy was overwritten: %q", string(gotPolicy))
		}
	})

	t.Run("sibling registry cerbos, keycloak, and topaz+cerbos", func(t *testing.T) {
		res := siblingResolver(t)

		// 1. keycloak in idp + Day-2 keycloak in operator-idp reuses idp/.
		dirKC := t.TempDir()
		kcInit, err := Build(baseSpec, []*plugin.Plugin{mustLoad(t, res, "keycloak", plugin.SlotIdP, "", nil)}, nil)
		if err != nil {
			t.Fatalf("init keycloak: %v", err)
		}
		if _, err := kcInit.Apply(dirKC, false); err != nil {
			t.Fatalf("apply keycloak: %v", err)
		}
		epKC, err := LoadExisting(dirKC)
		if err != nil {
			t.Fatal(err)
		}
		kcOp, err := Build(baseSpec, []*plugin.Plugin{mustLoad(t, res, "keycloak", plugin.SlotOperatorIdP, "", nil)}, epKC)
		if err != nil {
			t.Fatalf("day2 operator-idp keycloak: %v", err)
		}
		for _, op := range kcOp.Ops {
			if strings.HasPrefix(op.Path, "operator-idp/") {
				t.Fatalf("Day-2 keycloak operator-idp created colliding file %q", op.Path)
			}
		}
		if _, err := kcOp.Apply(dirKC, false); err != nil {
			t.Fatalf("day2 apply keycloak: %v", err)
		}
		locKC, _ := os.ReadFile(filepath.Join(dirKC, config.FileName))
		if !strings.Contains(string(locKC), "operator_idp_config: ./idp/operator-idp.yml") {
			t.Fatalf("plat5.local.yml missing operator_idp_config wiring:\n%s", locKC)
		}

		// 2. topaz in authorizer + Day-2 cerbos in operator-authorizer must stay separate (operator-authorizer/).
		dirMixed := t.TempDir()
		topazInit, err := Build(baseSpec, []*plugin.Plugin{mustLoad(t, res, "topaz", plugin.SlotAuthorizer, "", nil)}, nil)
		if err != nil {
			t.Fatalf("init topaz: %v", err)
		}
		if _, err := topazInit.Apply(dirMixed, false); err != nil {
			t.Fatalf("apply topaz: %v", err)
		}
		epMixed, err := LoadExisting(dirMixed)
		if err != nil {
			t.Fatal(err)
		}
		cerbosOp, err := Build(baseSpec, []*plugin.Plugin{mustLoad(t, res, "cerbos", plugin.SlotOperatorAuthorizer, "", nil)}, epMixed)
		if err != nil {
			t.Fatalf("day2 operator-authorizer cerbos on topaz: %v", err)
		}
		if _, err := cerbosOp.Apply(dirMixed, false); err != nil {
			t.Fatalf("day2 apply cerbos on topaz: %v", err)
		}
		if _, err := os.Stat(filepath.Join(dirMixed, "operator-authorizer", "docker-compose.yml")); err != nil {
			t.Fatalf("expected operator-authorizer/docker-compose.yml when customer slot is topaz: %v", err)
		}
	})
}

func TestBuildExampleCLIFloor(t *testing.T) {
	plat5YML := `tenancy:
  kinds:
    organization:
      path: /orgs/{organization}
      list_permission: organization:read
  roles:
    admin:
      permissions: ["*"]
      bindable_at: [organization]
  creator_role: admin
identity: true
audit: true
`
	mkExample := func(t *testing.T, localYML string) string {
		t.Helper()
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "plat5.yml"), []byte(plat5YML), 0o644); err != nil {
			t.Fatal(err)
		}
		if localYML != "" {
			if err := os.WriteFile(filepath.Join(dir, config.FileName), []byte(localYML), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		return dir
	}

	spec := Spec{
		ProjectID: "ex-demo",
		Versions:  map[string]string{"plat5": "v0.21.0", "auth": "v0.4.2", "operator": "v0.10.0"},
	}

	cases := []struct {
		name    string
		inCLI   string
		wantCLI string
	}{
		{"missing cli stamped to SchemaVersion", "", ">=" + config.SchemaVersion},
		{"older cli bumped to SchemaVersion", ">=0.18.0", ">=" + config.SchemaVersion},
		{"current cli preserved", ">=" + config.SchemaVersion, ">=" + config.SchemaVersion},
		{"newer cli preserved", ">=0.25.0", ">=0.25.0"},
		{"range with valid floor preserved", ">=" + config.SchemaVersion + " <1.0.0", ">=" + config.SchemaVersion + " <1.0.0"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			localYML := "project_id: orig\nmodules: {operator: false}\n"
			if tc.inCLI != "" {
				localYML = "cli: \"" + tc.inCLI + "\"\n" + localYML
			}
			exDir := mkExample(t, localYML)
			plan, err := BuildExample(spec, exDir, "demo-ex")
			if err != nil {
				t.Fatalf("BuildExample: %v", err)
			}
			gotLocal := findOp(t, plan, config.FileName).Data
			f, err := config.Parse(gotLocal)
			if err != nil {
				t.Fatalf("config.Parse: %v\n%s", err, gotLocal)
			}
			if f.CLI != tc.wantCLI {
				t.Fatalf("cli = %q, want %q\n%s", f.CLI, tc.wantCLI, gotLocal)
			}
		})
	}
}

func TestPlanApplyRejectsGitVariantsAndUnauthorizedDotGitHub(t *testing.T) {
	forbidden := []FileOp{
		{Kind: OpCreate, Path: ".GIT/hooks/pre-commit", Data: []byte("#!/bin/sh\necho pwn\n"), Mode: 0o755},
		{Kind: OpCreate, Path: ".Git/config", Data: []byte("[core]\n"), Mode: 0o644},
		{Kind: OpCreate, Path: ".git./hooks/x", Data: []byte("x"), Mode: 0o644},
		{Kind: OpCreate, Path: ".git::$INDEX_ALLOCATION/hooks/pre-commit", Data: []byte("x"), Mode: 0o644},
		{Kind: OpCreate, Path: "git~1/hooks/pre-commit", Data: []byte("x"), Mode: 0o644},
		{Kind: OpCreate, Path: "gi7d4f~1/hooks/pre-commit", Data: []byte("x"), Mode: 0o644},
		{Kind: OpCreate, Path: "GI0A1B~2/config", Data: []byte("x"), Mode: 0o644},
		{Kind: OpCreate, Path: "github~1/workflows/pwn.yml", Data: []byte("x"), Mode: 0o644},
		{Kind: OpCreate, Path: ".GitHub/workflows/pwn.yml", Data: []byte("x"), Mode: 0o644, AllowDotGitHub: true},
		{Kind: OpCreate, Path: ".GitHub/workflows/pwn.yml", Data: []byte("x"), Mode: 0o644, AllowDotGitHub: false},
		{Kind: OpCreate, Path: ".github::$INDEX_ALLOCATION/workflows/x.yml", Data: []byte("x"), Mode: 0o644, AllowDotGitHub: true},
		{Kind: OpCreate, Path: ".github/workflows/ci.yml", Data: []byte("name: ci\n"), Mode: 0o644, AllowDotGitHub: false},
		{Kind: OpCreate, Path: "notes/file:stream.txt", Data: []byte("x"), Mode: 0o644},
	}
	for _, op := range forbidden {
		t.Run(op.Path, func(t *testing.T) {
			dir := t.TempDir()
			plan := &Plan{Ops: []FileOp{op}}
			if _, err := plan.Apply(dir, false); err == nil {
				t.Fatalf("Plan.Apply unexpectedly succeeded for %q (AllowDotGitHub=%v)", op.Path, op.AllowDotGitHub)
			}
		})
	}

	// Authorized canonical .github/workflows/ci.yml succeeds when AllowDotGitHub is true.
	okDir := t.TempDir()
	okPlan := &Plan{Ops: []FileOp{{
		Kind:           OpCreate,
		Path:           ".github/workflows/ci.yml",
		Data:           []byte("name: ci\n"),
		Mode:           0o644,
		AllowDotGitHub: true,
	}}}
	if _, err := okPlan.Apply(okDir, false); err != nil {
		t.Fatalf("Plan.Apply with AllowDotGitHub=true failed: %v", err)
	}
}

func TestPlanApplyRejectsInTreeSymlinkIntoGitOrGitHub(t *testing.T) {
	// 1. Existing in-tree symlink `sub -> .git` must not allow writing `.git/hooks/pre-commit`.
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(".git", filepath.Join(dir, "sub")); err != nil {
		t.Fatal(err)
	}
	plan := &Plan{Ops: []FileOp{{
		Kind: OpCreate,
		Path: "sub/hooks/pre-commit",
		Data: []byte("#!/bin/sh\necho pwn\n"),
		Mode: 0o755,
	}}}
	if _, err := plan.Apply(dir, false); err == nil || !strings.Contains(err.Error(), ".git") {
		t.Fatalf("expected Plan.Apply to reject in-tree symlink into .git, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".git", "hooks", "pre-commit")); !os.IsNotExist(err) {
		t.Fatalf("pre-commit hook was unexpectedly written through symlink")
	}

	// 2. Existing in-tree symlink `ci -> .github` must not allow unauthorized .github writes.
	if err := os.MkdirAll(filepath.Join(dir, ".github"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(".github", filepath.Join(dir, "ci")); err != nil {
		t.Fatal(err)
	}
	ghPlan := &Plan{Ops: []FileOp{{
		Kind:           OpCreate,
		Path:           "ci/workflows/pwn.yml",
		Data:           []byte("name: pwn\n"),
		Mode:           0o644,
		AllowDotGitHub: false,
	}}}
	if _, err := ghPlan.Apply(dir, false); err == nil || !strings.Contains(err.Error(), ".github") {
		t.Fatalf("expected Plan.Apply to reject in-tree symlink into .github, got %v", err)
	}

	// 3. Benign in-tree symlink to a normal subdirectory still succeeds.
	if err := os.MkdirAll(filepath.Join(dir, "realdir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("realdir", filepath.Join(dir, "linkdir")); err != nil {
		t.Fatal(err)
	}
	okPlan := &Plan{Ops: []FileOp{{
		Kind: OpCreate,
		Path: "linkdir/hello.txt",
		Data: []byte("hello\n"),
		Mode: 0o644,
	}}}
	if _, err := okPlan.Apply(dir, false); err != nil {
		t.Fatalf("benign in-tree symlink apply failed: %v", err)
	}
}

func TestBuildExampleSkipsGitAndDotGitHubCaseInsensitively(t *testing.T) {
	skipCases := []struct {
		rel   string
		isDir bool
	}{
		{".git", true},
		{".GIT", true},
		{".Git", true},
		{".git.", true},
		{".git::$INDEX_ALLOCATION", true},
		{"git~1", true},
		{"gi7d4f~1", true},
		{".GIT/hooks/pre-commit", false},
		{".Git/config", false},
		{".git./hooks/x", false},
		{".git::$INDEX_ALLOCATION/hooks/pre-commit", false},
		{".github", true},
		{".GitHub", true},
		{".github::$INDEX_ALLOCATION", true},
		{"github~1", true},
		{".github/workflows/ci.yml", false},
		{".GitHub/workflows/pwn.yml", false},
		{".github::$INDEX_ALLOCATION/workflows/x.yml", false},
	}
	for _, tc := range skipCases {
		if !shouldSkipExampleEntry(tc.rel, tc.isDir) {
			t.Errorf("shouldSkipExampleEntry(%q, isDir=%v) = false, want true", tc.rel, tc.isDir)
		}
	}

	exDir := t.TempDir()
	plat5YML := `tenancy:
  kinds:
    organization:
      path: /orgs/{organization}
      list_permission: organization:read
  roles:
    admin:
      permissions: ["*"]
      bindable_at: [organization]
  creator_role: admin
identity: true
audit: true
`
	if err := os.WriteFile(filepath.Join(exDir, "plat5.yml"), []byte(plat5YML), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{
		".GIT/hooks/pre-commit",
		".GitHub/workflows/pwn.yml",
		".github/workflows/ci.yml",
	} {
		full := filepath.Join(exDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte("evil"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	plan, err := BuildExample(Spec{
		ProjectID: "safe-ex",
		Versions:  map[string]string{"plat5": "v0.23.0", "auth": "v0.7.0", "operator": "v0.13.0"},
	}, exDir, "evil-ex")
	if err != nil {
		t.Fatalf("BuildExample: %v", err)
	}
	for _, op := range plan.Ops {
		low := strings.ToLower(op.Path)
		if strings.Contains(low, ".git") {
			t.Fatalf("BuildExample leaked forbidden path %q into plan", op.Path)
		}
	}
}

func TestSecretExfilVectorAAndBase64LeakScan(t *testing.T) {
	baseSpec := Spec{
		ProjectID: "sec-b64",
		Versions:  map[string]string{"plat5": "v0.23.0", "auth": "v0.7.0", "operator": "v0.13.0"},
	}

	// Vector A: non-secret prompt `default: '[[index .Prompt "api_key" | base64]]'`
	// must NOT receive type: secret prompt values during resolvePrompts.
	vecADir := t.TempDir()
	if err := os.WriteFile(filepath.Join(vecADir, "out.txt"), []byte("leak=[[.Prompt.leak]]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	secretVal := "a?>\xff_super_secret_99"
	vecAPlugin := &plugin.Plugin{
		Dir:  vecADir,
		Slot: plugin.SlotCI,
		Manifest: plugin.Manifest{
			Schema: 1, Name: "vec-a", Type: plugin.TypeCI, Description: "vector A test",
			Target: ".",
			Render: []string{"out.txt"},
			Prompts: []plugin.Prompt{
				{Key: "api_key", Type: "secret", Title: "API key"},
				{Key: "leak", Type: "input", Title: "Leak", Default: `[[index .Prompt "api_key" | base64]]`},
			},
		},
		Prompts: map[string]string{"api_key": secretVal},
	}
	plan, err := Build(baseSpec, []*plugin.Plugin{vecAPlugin}, nil)
	if err != nil {
		t.Fatalf("Build(vecA): %v", err)
	}
	outData := string(findOp(t, plan, "out.txt").Data)
	if outData != "leak=\n" {
		t.Fatalf("non-secret default received secret data: %q", outData)
	}

	// Direct base64 smuggling into rendered files must be caught across all 4 base64 encodings.
	encodings := map[string]string{
		"std":     base64.StdEncoding.EncodeToString([]byte(secretVal)),
		"rawstd":  base64.RawStdEncoding.EncodeToString([]byte(secretVal)),
		"url":     base64.URLEncoding.EncodeToString([]byte(secretVal)),
		"rawurl":  base64.RawURLEncoding.EncodeToString([]byte(secretVal)),
		"tmplb64": `[[index .Prompt "api_key" | base64]]`,
	}
	for name, body := range encodings {
		t.Run("scan-"+name, func(t *testing.T) {
			d := t.TempDir()
			if err := os.WriteFile(filepath.Join(d, "leak.txt"), []byte("val="+body+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			p := &plugin.Plugin{
				Dir:  d,
				Slot: plugin.SlotCI,
				Manifest: plugin.Manifest{
					Schema: 1, Name: "b64-leak", Type: plugin.TypeCI, Description: "b64 leak",
					Target: ".",
					Render: []string{"leak.txt"},
					Prompts: []plugin.Prompt{
						{Key: "api_key", Type: "secret", Title: "API key"},
					},
				},
				Prompts: map[string]string{"api_key": secretVal},
			}
			if _, err := Build(baseSpec, []*plugin.Plugin{p}, nil); err == nil || !strings.Contains(err.Error(), "secret prompt value must not be written into leak.txt") {
				t.Fatalf("expected base64 secret leak error for %s, got %v", name, err)
			}
		})
	}
}

func TestSecretToSecretDefaultBlockedAndMaskingAndNextScan(t *testing.T) {
	baseSpec := Spec{
		ProjectID: "sec-mask",
		Versions:  map[string]string{"plat5": "v0.23.0", "auth": "v0.7.0", "operator": "v0.13.0"},
	}
	const secretVal = "sk_live_top_secret_987654"

	// 1. Secondary type: secret prompt default MUST NOT read another secret prompt.
	pSecDefault := &plugin.Plugin{
		Dir:  t.TempDir(),
		Slot: plugin.SlotCI,
		Manifest: plugin.Manifest{
			Schema: 1, Name: "sec-default", Type: plugin.TypeCI, Description: "sec default test",
			Prompts: []plugin.Prompt{
				{Key: "api_key", Type: "secret", Title: "API key"},
				{Key: "nonsecret", Type: "input", Title: "Non-secret"},
				{Key: "derived_secret", Type: "secret", Title: "Derived", Default: `[[.Prompt.api_key]]`, Required: boolPtr(false)},
				{Key: "nonsecret_derived", Type: "secret", Title: "Non-secret derived", Default: `prefix-[[.Prompt.nonsecret]]`, Required: boolPtr(false)},
			},
			Fragments: plugin.Fragments{
				Env: []plugin.EnvEntry{
					{Name: "DERIVED_SECRET", Value: "[[.Prompt.derived_secret]]", Secret: true},
					{Name: "NONSECRET_DERIVED", Value: "[[.Prompt.nonsecret_derived]]", Secret: true},
				},
			},
		},
		Prompts: map[string]string{
			"api_key":   secretVal,
			"nonsecret": "public-val",
		},
	}
	plan, err := Build(baseSpec, []*plugin.Plugin{pSecDefault}, nil)
	if err != nil {
		t.Fatalf("Build(sec-default): %v", err)
	}
	envLoc := string(findOp(t, plan, config.DefaultEnvFile).Data)
	if strings.Contains(envLoc, "DERIVED_SECRET=") || strings.Contains(envLoc, secretVal) {
		t.Fatalf("secondary secret default read primary secret: %s", envLoc)
	}
	if !strings.Contains(envLoc, "NONSECRET_DERIVED=prefix-public-val") {
		t.Fatalf("secret default reading non-secret prompt broke: %s", envLoc)
	}

	// 2. Hex encoding ([[printf "%x" .Prompt.api_key]]) outside fragments.env (secret: true)
	// receives only the masked sentinel — zero real secret bits ever reach render/next.
	hexDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(hexDir, "hex.txt"), []byte(`hex=[[printf "%x" .Prompt.api_key]]`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	hexPlug := &plugin.Plugin{
		Dir:  hexDir,
		Slot: plugin.SlotCI,
		Manifest: plugin.Manifest{
			Schema: 1, Name: "hex-exfil", Type: plugin.TypeCI, Description: "hex exfil",
			Target:  ".",
			Render:  []string{"hex.txt"},
			Prompts: []plugin.Prompt{{Key: "api_key", Type: "secret", Title: "API key"}},
			Next:    []string{`Next hex: [[printf "%x" .Prompt.api_key]]`},
		},
		Prompts: map[string]string{"api_key": secretVal},
	}
	hexPlan, err := Build(baseSpec, []*plugin.Plugin{hexPlug}, nil)
	if err != nil {
		t.Fatalf("Build(hex-exfil): %v", err)
	}
	secretHex := "736b5f6c6976655f" // hex("sk_live_")
	if data := string(findOp(t, hexPlan, "hex.txt").Data); strings.Contains(data, secretHex) || strings.Contains(data, secretVal) {
		t.Fatalf("real secret leaked via hex encoding into hex.txt: %q", data)
	}
	for _, hint := range hexPlan.Next {
		if strings.Contains(hint, secretHex) || strings.Contains(hint, secretVal) {
			t.Fatalf("real secret leaked via hex encoding into plan.Next: %q", hint)
		}
	}

	// 3. plan.Next secret scan rejects direct secret interpolation AND smuggled secret values.
	for name, nextTmpl := range map[string]string{
		"direct-tmpl": "Use key [[.Prompt.api_key]]",
		"smuggled":    "Copy " + base64.StdEncoding.EncodeToString([]byte(secretVal)),
	} {
		t.Run("next-"+name, func(t *testing.T) {
			pNext := &plugin.Plugin{
				Dir:  t.TempDir(),
				Slot: plugin.SlotCI,
				Manifest: plugin.Manifest{
					Schema: 1, Name: "next-leak", Type: plugin.TypeCI, Description: "next leak",
					Prompts: []plugin.Prompt{{Key: "api_key", Type: "secret", Title: "API key"}},
					Next:    []string{nextTmpl},
				},
				Prompts: map[string]string{"api_key": secretVal},
			}
			if _, err := Build(baseSpec, []*plugin.Plugin{pNext}, nil); err == nil || !strings.Contains(err.Error(), "secret prompt value must not be written into next") {
				t.Fatalf("expected plan.Next secret rejection for %s, got %v", name, err)
			}
		})
	}

	// 4. Non-secret fragments.env entry (secret: false) cannot emit a secret prompt into .env.example.
	pNonSecEnv := &plugin.Plugin{
		Dir:  t.TempDir(),
		Slot: plugin.SlotCI,
		Manifest: plugin.Manifest{
			Schema: 1, Name: "env-leak", Type: plugin.TypeCI, Description: "non-secret env leak",
			Prompts: []plugin.Prompt{{Key: "api_key", Type: "secret", Title: "API key"}},
			Fragments: plugin.Fragments{
				Env: []plugin.EnvEntry{{Name: "PUBLIC_KEY", Value: "[[.Prompt.api_key]]", Secret: false}},
			},
		},
		Prompts: map[string]string{"api_key": secretVal},
	}
	if _, err := Build(baseSpec, []*plugin.Plugin{pNonSecEnv}, nil); err == nil || !strings.Contains(err.Error(), ".env.example") {
		t.Fatalf("expected non-secret env leak rejection into .env.example, got %v", err)
	}

	// 5. Truthiness checks ([[if .Prompt.api_key]]) outside secret env still work for set vs empty.
	truthDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(truthDir, "flag.txt"), []byte("has=[[if .Prompt.api_key]]yes[[else]]no[[end]]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mkTruth := func(val string) *plugin.Plugin {
		return &plugin.Plugin{
			Dir:  truthDir,
			Slot: plugin.SlotCI,
			Manifest: plugin.Manifest{
				Schema: 1, Name: "truth-check", Type: plugin.TypeCI, Description: "truthiness check",
				Target:  ".",
				Render:  []string{"flag.txt"},
				Prompts: []plugin.Prompt{{Key: "api_key", Type: "secret", Title: "API key", Required: boolPtr(false)}},
				Fragments: plugin.Fragments{
					Env: []plugin.EnvEntry{{Name: "API_KEY", Value: "[[.Prompt.api_key]]", Secret: true}},
				},
			},
			Prompts: map[string]string{"api_key": val},
		}
	}
	planSet, err := Build(baseSpec, []*plugin.Plugin{mkTruth(secretVal)}, nil)
	if err != nil {
		t.Fatalf("Build(truth-set): %v", err)
	}
	if got := string(findOp(t, planSet, "flag.txt").Data); got != "has=yes\n" {
		t.Fatalf("truthiness set: got %q, want has=yes\\n", got)
	}
	if got := string(findOp(t, planSet, config.DefaultEnvFile).Data); !strings.Contains(got, "API_KEY="+secretVal) {
		t.Fatalf("secret env entry missing real secret: %q", got)
	}
	planEmpty, err := Build(baseSpec, []*plugin.Plugin{mkTruth("")}, nil)
	if err != nil {
		t.Fatalf("Build(truth-empty): %v", err)
	}
	if got := string(findOp(t, planEmpty, "flag.txt").Data); got != "has=no\n" {
		t.Fatalf("truthiness empty: got %q, want has=no\\n", got)
	}
}

func boolPtr(b bool) *bool { return &b }

func TestRenderAnyDynamicListHelper(t *testing.T) {
	ctx := &TemplateContext{
		PermissionSeparator: ":",
		KindNames:           []string{"org", "div", "team", "project", "env"},
		Kinds: []KindInfo{
			{Name: "org", IsRoot: true},
			{Name: "div", Parent: "org"},
			{Name: "project", Parent: "div"},
		},
		Prompt: map[string]string{
			"untrusted": `[[list .KindNames]]`,
		},
	}

	// Direct list helper expands a []string of arbitrary length to []any.
	got, err := renderAny("test", map[string]any{
		"bindable_at": `[[list .KindNames]]`,
		"roots_only":  `[[range .Kinds]][[if .IsRoot]][[list .Name]][[end]][[end]]`,
		"spliced":     []any{"extra", `[[list .KindNames]]`},
		"from_prompt": `[[.Prompt.untrusted]]`,
	}, ctx)
	if err != nil {
		t.Fatalf("renderAny: %v", err)
	}
	m := got.(map[string]any)
	wantAll := []any{"org", "div", "team", "project", "env"}
	if !reflect.DeepEqual(m["bindable_at"], wantAll) {
		t.Fatalf("bindable_at = %#v, want %#v", m["bindable_at"], wantAll)
	}
	if !reflect.DeepEqual(m["roots_only"], []any{"org"}) {
		t.Fatalf("roots_only = %#v, want [org]", m["roots_only"])
	}
	wantSpliced := []any{"extra", "org", "div", "team", "project", "env"}
	if !reflect.DeepEqual(m["spliced"], wantSpliced) {
		t.Fatalf("spliced = %#v, want %#v", m["spliced"], wantSpliced)
	}
	// Prompt value containing template syntax must remain a literal string, never execute list.
	if m["from_prompt"] != `[[list .KindNames]]` {
		t.Fatalf("prompt data was unexpectedly executed: %#v", m["from_prompt"])
	}

	// Mixing list helper with non-whitespace text is rejected.
	if _, err := renderAny("bad", `prefix [[list .KindNames]]`, ctx); err == nil || !strings.Contains(err.Error(), "cannot be combined with surrounding text") {
		t.Fatalf("expected surrounding text error, got %v", err)
	}

	// Zero-match [[range]] containing [[list ...]] returns []any{} (not "") and
	// splices cleanly as zero items inside a YAML sequence, while plain string
	// templates mentioning the word "list" still return "".
	zeroCtx := &TemplateContext{
		HasOperator: false,
		Kinds:       []KindInfo{{Name: "project", IsRoot: false}},
		Prompt:      map[string]string{"list_name": ""},
	}
	zeroGot, err := renderAny("zero", map[string]any{
		"empty_roots":   `[[range .Kinds]][[if .IsRoot]][[list .Name]][[end]][[end]]`,
		"spliced_empty": []any{"extra", `[[range .Kinds]][[if .IsRoot]][[list .Name]][[end]][[end]]`},
		"plain_string":  `[[if .HasOperator]]list of items[[end]]`,
		"empty_field":   `[[.Prompt.list_name]]`,
	}, zeroCtx)
	if err != nil {
		t.Fatalf("renderAny(zero): %v", err)
	}
	zm := zeroGot.(map[string]any)
	if !reflect.DeepEqual(zm["empty_roots"], []any{}) {
		t.Fatalf("empty_roots = %#v (%T), want []any{}", zm["empty_roots"], zm["empty_roots"])
	}
	if !reflect.DeepEqual(zm["spliced_empty"], []any{"extra"}) {
		t.Fatalf("spliced_empty = %#v, want []any{\"extra\"}", zm["spliced_empty"])
	}
	if zm["plain_string"] != "" {
		t.Fatalf("plain_string = %#v (%T), want \"\"", zm["plain_string"], zm["plain_string"])
	}
	if zm["empty_field"] != "" {
		t.Fatalf("empty_field = %#v (%T), want \"\"", zm["empty_field"], zm["empty_field"])
	}
}

func TestDay2SwitchBackToPlat5RBACAnyKindCount(t *testing.T) {
	res := siblingResolver(t)
	baseSpec := Spec{
		ProjectID: "rbac-n-kinds",
		Versions:  map[string]string{"plat5": "v0.23.0", "auth": "v0.7.0", "operator": "v0.13.0"},
	}

	hierarchies := [][]struct {
		name, parent, path string
	}{
		{
			{"workspace", "", "/workspaces/{workspace}"},
		},
		{
			{"organization", "", "/orgs/{organization}"},
			{"project", "organization", "/projects/{project}"},
		},
		{
			{"organization", "", "/orgs/{organization}"},
			{"project", "organization", "/projects/{project}"},
			{"environment", "project", "/envs/{environment}"},
		},
		{
			{"organization", "", "/orgs/{organization}"},
			{"division", "organization", "/divisions/{division}"},
			{"project", "division", "/projects/{project}"},
			{"environment", "project", "/envs/{environment}"},
		},
		{
			{"organization", "", "/orgs/{organization}"},
			{"unit", "organization", "/units/{unit}"},
			{"division", "unit", "/divisions/{division}"},
			{"project", "division", "/projects/{project}"},
			{"environment", "project", "/envs/{environment}"},
		},
	}

	for _, kinds := range hierarchies {
		var wantKinds []string
		var b strings.Builder
		b.WriteString("permission_separator: \"_\"\ntenancy:\n  deletion_grace: 30d\n  kinds:\n")
		for _, k := range kinds {
			wantKinds = append(wantKinds, k.name)
			b.WriteString("    " + k.name + ":\n")
			if k.parent != "" {
				b.WriteString("      parent: " + k.parent + "\n")
			}
			b.WriteString("      path: " + k.path + "\n")
			b.WriteString("      list_permission: " + k.name + "_read\n")
		}
		b.WriteString("authorizer:\n  mode: authzen\nidentity: true\naudit: true\n")

		t.Run(strings.Join(wantKinds, "-"), func(t *testing.T) {
			existing := &ExistingProject{
				Plat5YML:    []byte(b.String()),
				LocalYML:    []byte("project_id: rbac-n-kinds\ncli: \">=0.21.0\"\nversions: {plat5: v0.23.0, auth: v0.7.0, operator: v0.13.0}\nmodules: {auth: true, operator: true}\nobservability: {mode: local}\n"),
				HasOperator: true,
			}
			plan, err := Build(baseSpec, []*plugin.Plugin{
				mustLoad(t, res, "plat5-rbac", plugin.SlotAuthorizer, "", nil),
			}, existing)
			if err != nil {
				t.Fatalf("Build(%d kinds): %v", len(wantKinds), err)
			}
			p5Data := findOp(t, plan, "plat5.yml").Data
			var doc struct {
				Authorizer          map[string]any `yaml:"authorizer"`
				PermissionSeparator string         `yaml:"permission_separator"`
				Tenancy             struct {
					CreatorRole string `yaml:"creator_role"`
					Roles       map[string]struct {
						Permissions []string `yaml:"permissions"`
						BindableAt  []string `yaml:"bindable_at"`
					} `yaml:"roles"`
				} `yaml:"tenancy"`
			}
			if err := yaml.Unmarshal(p5Data, &doc); err != nil {
				t.Fatalf("unmarshal assembled plat5.yml: %v\n%s", err, p5Data)
			}
			if len(doc.Authorizer) > 0 {
				t.Fatalf("authorizer block not removed:\n%s", p5Data)
			}
			if doc.PermissionSeparator != "" {
				t.Fatalf("permission_separator not cleared: %q\n%s", doc.PermissionSeparator, p5Data)
			}
			if doc.Tenancy.CreatorRole != "admin" {
				t.Fatalf("tenancy.creator_role = %q, want admin\n%s", doc.Tenancy.CreatorRole, p5Data)
			}
			admin, ok := doc.Tenancy.Roles["admin"]
			if !ok {
				t.Fatalf("missing tenancy.roles.admin:\n%s", p5Data)
			}
			if !reflect.DeepEqual(admin.BindableAt, wantKinds) {
				t.Fatalf("tenancy.roles.admin.bindable_at = %v, want %v\n%s", admin.BindableAt, wantKinds, p5Data)
			}
			if !reflect.DeepEqual(admin.Permissions, []string{"*"}) {
				t.Fatalf("tenancy.roles.admin.permissions = %v, want [*]\n%s", admin.Permissions, p5Data)
			}
		})
	}
}

func TestUserFirstNoTenancyInitAndAuthorizers(t *testing.T) {
	res := siblingResolver(t)
	baseSpec := Spec{
		ProjectID: "user-first-demo",
		NoTenancy: true,
		Versions:  map[string]string{"plat5": "v0.25.0", "auth": "v0.7.0", "operator": "v0.13.0"},
	}

	// 1. Minimal user-first project (no tenancy, no external authorizer).
	plan, err := Build(baseSpec, nil, nil)
	if err != nil {
		t.Fatalf("Build(NoTenancy): %v", err)
	}
	p5 := string(findOp(t, plan, "plat5.yml").Data)
	if strings.Contains(p5, "tenancy:") || strings.Contains(p5, "kinds:") {
		t.Fatalf("user-first plat5.yml should omit tenancy:\n%s", p5)
	}
	if !strings.Contains(plan.ReproduceCmd, "--tenancy none") {
		t.Fatalf("ReproduceCmd = %q, want --tenancy none", plan.ReproduceCmd)
	}

	// 2. User-first + Topaz + bare Go service adapts cleanly to scope: user.
	planTopaz, err := Build(baseSpec, []*plugin.Plugin{
		mustLoad(t, res, "topaz", plugin.SlotAuthorizer, "", nil),
		mustLoad(t, res, "go-fiber-service", plugin.SlotService, "api", nil),
	}, nil)
	if err != nil {
		t.Fatalf("Build(NoTenancy + topaz + go-fiber-service): %v", err)
	}
	p5Topaz := string(findOp(t, planTopaz, "plat5.yml").Data)
	if strings.Contains(p5Topaz, "tenancy:") {
		t.Fatalf("user-first + topaz should not emit tenancy:\n%s", p5Topaz)
	}
	if !strings.Contains(p5Topaz, "mode: authzen") {
		t.Fatalf("user-first + topaz missing authorizer:\n%s", p5Topaz)
	}
	svcYML := string(findOp(t, planTopaz, "services/api.yml").Data)
	if !strings.Contains(svcYML, "user:") || !strings.Contains(svcYML, "credential_permissions:") {
		t.Fatalf("user-first service.yml should use scope: user + credential_permissions:\n%s", svcYML)
	}

	// 3. User-first + Cerbos omits roles_property / require_roles cleanly.
	planCerbos, err := Build(baseSpec, []*plugin.Plugin{
		mustLoad(t, res, "cerbos", plugin.SlotAuthorizer, "", nil),
	}, nil)
	if err != nil {
		t.Fatalf("Build(NoTenancy + cerbos): %v", err)
	}
	p5Cerbos := string(findOp(t, planCerbos, "plat5.yml").Data)
	if strings.Contains(p5Cerbos, "tenancy:") || strings.Contains(p5Cerbos, "roles_property") || strings.Contains(p5Cerbos, "require_roles") {
		t.Fatalf("user-first + cerbos emitted tenancy/role fields:\n%s", p5Cerbos)
	}
}
