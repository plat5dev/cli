package blueprint

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/plat5dev/cli/internal/config"
	"github.com/plat5dev/cli/internal/plugin"
	"github.com/plat5dev/cli/internal/registry"
)

func siblingResolver(t *testing.T) *registry.Resolver {
	t.Helper()
	root := filepath.Join("..", "..", "..")
	if _, err := os.Stat(filepath.Join(root, "registry", "registry.yml")); err != nil {
		t.Skip("no sibling registry checkout")
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	return &registry.Resolver{SourcesDir: root, CLIVersion: "0.20.0"}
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
		const wantAuth = "MTIzNDU6Z2xjX3N1cGVyc2VjcmV0" // base64("12345:glc_supersecret")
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

		// Verify plat5.local.yml actually resolves cleanly with config.Resolve!
		f, err := config.Parse(localYML)
		if err != nil {
			t.Fatalf("config.Parse: %v\n%s", err, localYML)
		}
		resolved, err := config.Resolve(f, filepath.Join(dir, config.FileName), config.Overrides{})
		if err != nil {
			t.Fatalf("config.Resolve: %v\n%s", err, localYML)
		}
		if resolved.IdP.Issuer != "https://acme.us.auth0.com/" || resolved.OperatorIdP.Issuer != "https://acme.okta.com/oauth2/default" {
			t.Fatalf("resolved IdPs: cust=%+v op=%+v", resolved.IdP, resolved.OperatorIdP)
		}
		if resolved.ObservabilityMode != config.ObservabilityAlloyOnly || resolved.InfraCompose == "" {
			t.Fatalf("obs=%q infra=%q", resolved.ObservabilityMode, resolved.InfraCompose)
		}

		// Verify GitHub Actions ${{ ... }} survived intact!
		wf, err := os.ReadFile(filepath.Join(dir, ".github", "workflows", "plat5-config.yml"))
		if err != nil || !strings.Contains(string(wf), "${{ github.sha }}") {
			t.Fatalf("workflow corrupted: %v\n%s", err, wf)
		}

		// Verify Cerbos assembled with authorizer.roles_property + roles without permissions + role-storage identity routes.
		p5, _ := os.ReadFile(filepath.Join(dir, "plat5.yml"))
		p5s := string(p5)
		if !strings.Contains(p5s, "roles_property: cerbos.roles") || !strings.Contains(p5s, "creator_role: admin") {
			t.Fatalf("expected cerbos authorizer + roles plat5.yml:\n%s", p5s)
		}
		if strings.Contains(p5s, "custom_roles:") {
			t.Fatalf("cerbos plat5.yml should strip custom_roles:\n%s", p5s)
		}
		idYML, _ := os.ReadFile(filepath.Join(dir, "services", "identity.yml"))
		ids := string(idYML)
		if !strings.Contains(ids, "/bindings") || !strings.Contains(ids, "/groups") || strings.Contains(ids, "/permissions") {
			t.Fatalf("expected authorizer + roles identity routes (bindings+groups, no /permissions):\n%s", ids)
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
		apiSvc, _ := os.ReadFile(filepath.Join(dir, "services", "api.yml"))
		if !strings.Contains(string(apiSvc), "organization_read") || strings.Contains(string(apiSvc), "organization:read") {
			t.Fatalf("api.yml should use underscore separator:\n%s", apiSvc)
		}
		idSvc, _ := os.ReadFile(filepath.Join(dir, "services", "identity.yml"))
		if !strings.Contains(string(idSvc), "organization_read") {
			t.Fatalf("identity.yml should use underscore separator:\n%s", idSvc)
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

	// Simulate user hand-editing plat5.yml with a custom comment!
	p5Path := filepath.Join(dir, "plat5.yml")
	orig, _ := os.ReadFile(p5Path)
	withComment := "# MY IMPORTANT CUSTOM COMMENT\n" + string(orig)
	if err := os.WriteFile(p5Path, []byte(withComment), 0o644); err != nil {
		t.Fatal(err)
	}

	// Day-2 add: github-actions + env-overlays must preserve user's custom comment in plat5.yml!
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

	// Day-2 add: adding a duplicate service name ("api") must fail cleanly before writing!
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

	// 1. Target escaping project root must fail.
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
	if _, err := Build(baseSpec, []*plugin.Plugin{evilTarget}, nil); err == nil || !strings.Contains(err.Error(), "escapes root") {
		t.Fatalf("expected target path traversal error, got %v", err)
	}

	// 2. Service fragment dest escaping project root must fail.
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
	if _, err := Build(baseSpec, []*plugin.Plugin{evilSvc}, nil); err == nil || !strings.Contains(err.Error(), "escapes root") {
		t.Fatalf("expected service dest traversal error, got %v", err)
	}

	// 3. Secret value leaked into a rendered plugin file (e.g. docker-compose.yml) must fail.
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

	// 1. custom-otlp wires otel.headers when header_name is provided, omits when empty.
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

	// 2. custom-authzen wires authorizer.mode in plat5.yml, authorizer.token in plat5.local.yml only when token is set,
	// AND propagates separator="_" to plat5.yml & identity.yml.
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
	loc2 := string(findOp(t, plan2, config.FileName).Data)
	idYML := string(findOp(t, plan2, "services/identity.yml").Data)
	if !strings.Contains(p5, "mode: authzen") {
		t.Fatalf("custom-authzen should set mode: authzen in plat5.yml:\n%s", p5)
	}
	if !strings.Contains(loc2, "token: ${PLAT5_AUTHORIZER_TOKEN}") && !strings.Contains(loc2, `token: "${PLAT5_AUTHORIZER_TOKEN}"`) {
		t.Fatalf("custom-authzen with token should set authorizer.token in plat5.local.yml:\n%s", loc2)
	}
	if !strings.Contains(p5, "organization_read") || !strings.Contains(idYML, "organization_read") {
		t.Fatalf("custom-authzen separator '_' should propagate to plat5.yml and identity.yml:\n%s\n---\n%s", p5, idYML)
	}

	azNoTok := mustLoad(t, res, "custom-authzen", plugin.SlotAuthorizer, "", map[string]string{
		"url":       "https://pdp.example.com",
		"separator": ":",
	})
	plan3, err := Build(baseSpec, []*plugin.Plugin{azNoTok}, nil)
	if err != nil {
		t.Fatalf("custom-authzen without token: %v", err)
	}
	if strings.Contains(string(findOp(t, plan3, config.FileName).Data), "PLAT5_AUTHORIZER_TOKEN") {
		t.Fatalf("custom-authzen without token must not emit token in plat5.local.yml:\n%s", findOp(t, plan3, config.FileName).Data)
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

func TestOperatorAuthorizerOmitsCustomerRoutesAndDualSlotCustomAuthzen(t *testing.T) {
	res := siblingResolver(t)
	baseSpec := Spec{
		ProjectID: "op-authz",
		Versions:  map[string]string{"plat5": "v0.20.0", "auth": "v0.4.2", "operator": "v0.10.0"},
	}

	// 1. --operator-authorizer topaz must NOT clobber customer-plane routes.permission_separator.
	opTopaz := mustLoad(t, res, "topaz", plugin.SlotOperatorAuthorizer, "", nil)
	plan, err := Build(baseSpec, []*plugin.Plugin{opTopaz}, nil)
	if err != nil {
		t.Fatalf("operator-authorizer topaz: %v", err)
	}
	localYML := string(findOp(t, plan, config.FileName).Data)
	if strings.Contains(localYML, "permission_separator") || strings.Contains(localYML, "routes:") {
		t.Fatalf("operator-authorizer topaz leaked routes into plat5.local.yml:\n%s", localYML)
	}
	if strings.Contains(localYML, "authorizer:") {
		t.Fatalf("operator-authorizer topaz leaked customer authorizer into plat5.local.yml:\n%s", localYML)
	}
	opYML := string(findOp(t, plan, "operator.yml").Data)
	if !strings.Contains(opYML, "http://topaz:9393") {
		t.Fatalf("operator.yml missing topaz url:\n%s", opYML)
	}

	// 2. Dual-slot custom-authzen uses separate env vars (PLAT5_AUTHORIZER_TOKEN vs OPERATOR_AUTHORIZER_TOKEN).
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
	if !strings.Contains(envLocal, "PLAT5_AUTHORIZER_TOKEN=cust-secret-token-1111") {
		t.Fatalf("missing PLAT5_AUTHORIZER_TOKEN in .env.local:\n%s", envLocal)
	}
	if !strings.Contains(envLocal, "OPERATOR_AUTHORIZER_TOKEN=oper-secret-token-2222") {
		t.Fatalf("missing OPERATOR_AUTHORIZER_TOKEN in .env.local:\n%s", envLocal)
	}
	localYML2 := string(findOp(t, plan2, config.FileName).Data)
	if !strings.Contains(localYML2, "token: ${PLAT5_AUTHORIZER_TOKEN}") {
		t.Fatalf("plat5.local.yml missing customer token ref:\n%s", localYML2)
	}
	if strings.Contains(localYML2, "permission_separator: \"_\"") || strings.Contains(localYML2, "permission_separator: _") {
		t.Fatalf("operator-authorizer separator clobbered customer routes:\n%s", localYML2)
	}
	opYML2 := string(findOp(t, plan2, "operator.yml").Data)
	if !strings.Contains(opYML2, "token_env: OPERATOR_AUTHORIZER_TOKEN") {
		t.Fatalf("operator.yml missing OPERATOR_AUTHORIZER_TOKEN:\n%s", opYML2)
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
	if strings.Contains(p5Topaz, "roles_property") || strings.Contains(p5Topaz, "creator_role") || strings.Contains(p5Topaz, "bind_creator") {
		t.Fatalf("cerbos -> topaz left stale role fields in plat5.yml:\n%s", p5Topaz)
	}
	if !strings.Contains(string(findOp(t, toTopaz, config.FileName).Data), `permission_separator: "_"`) &&
		!strings.Contains(string(findOp(t, toTopaz, config.FileName).Data), `permission_separator: _`) {
		t.Fatalf("cerbos -> topaz missing underscore separator in plat5.local.yml:\n%s", string(findOp(t, toTopaz, config.FileName).Data))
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
	if !strings.Contains(p5Cerbos, "roles_property: cerbos.roles") || !strings.Contains(p5Cerbos, "creator_role: admin") || !strings.Contains(p5Cerbos, "roles:") {
		t.Fatalf("topaz -> cerbos did not seed default roles:\n%s", p5Cerbos)
	}
	if strings.Contains(p5Cerbos, "permissions:") {
		t.Fatalf("topaz -> cerbos seeded forbidden permissions on roles:\n%s", p5Cerbos)
	}
	localCerbos := string(findOp(t, toCerbos, config.FileName).Data)
	if strings.Contains(localCerbos, "permission_separator") {
		t.Fatalf("topaz -> cerbos should clear stale underscore permission_separator:\n%s", localCerbos)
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

	// 3. Even a full-external plugin without explicit roles_property: null must strip stale roles_property.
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
					"roles":        nil,
					"creator_role": nil,
					"custom_roles": nil,
					"authorizer":   map[string]any{"mode": "authzen"},
				},
				Local: map[string]any{
					"authorizer": map[string]any{"url": "https://pdp.example.com"},
				},
			},
		},
	}
	toExt, err := Build(baseSpec, []*plugin.Plugin{customNoRolesProp}, epCerbos)
	if err != nil {
		t.Fatalf("cerbos -> custom external failed: %v", err)
	}
	if p5 := string(findOp(t, toExt, "plat5.yml").Data); strings.Contains(p5, "roles_property") {
		t.Fatalf("expected roles_property to be stripped in !HasRoles branch:\n%s", p5)
	}
}

func TestBuildKindInfosTopologicalSort(t *testing.T) {
	yml := []byte(`kinds:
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

	// On init, unset SlotAuthorizer defaults to plat5-rbac (style rbac).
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

	// Explicit authorizer style matching.
	if err := checkPluginCompatibility([]*plugin.Plugin{mkAuthz("topaz", "rebac"), mkSvc("s5", "", "rebac")}, true, nil); err != nil {
		t.Fatalf("topaz should satisfy rebac: %v", err)
	}
	if err := checkPluginCompatibility([]*plugin.Plugin{mkAuthz("topaz", "rebac"), mkSvc("s6", "", "abac")}, true, nil); err == nil {
		t.Fatal("topaz should reject requires.authorizer_style=abac")
	}

	// Day-2 add against existing external-authorizer project rejects rbac requirement.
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

func TestOperatorAuthorizerFallbackTokenEnvAndCustomOTLPEmptyHeaderValue(t *testing.T) {
	res := siblingResolver(t)
	baseSpec := Spec{
		ProjectID: "small-fixes",
		Versions:  map[string]string{"plat5": "v0.20.0", "auth": "v0.4.2", "operator": "v0.10.0"},
	}

	// 1. Fallback operator-authorizer with fragments.local.authorizer.token extracts token_env.
	fallbackAuthz := &plugin.Plugin{
		Dir:  t.TempDir(),
		Slot: plugin.SlotOperatorAuthorizer,
		Manifest: plugin.Manifest{
			Schema:      1,
			Name:        "local-only-pdp",
			Type:        plugin.TypeAuthorizer,
			Description: "PDP without fragments.operator",
			Fragments: plugin.Fragments{
				Local: map[string]any{
					"authorizer": map[string]any{
						"url":     "https://pdp.internal",
						"timeout": "3s",
						"token":   "${MY_PDP_TOKEN}",
					},
				},
			},
		},
	}
	plan, err := Build(baseSpec, []*plugin.Plugin{fallbackAuthz}, nil)
	if err != nil {
		t.Fatalf("fallback operator-authorizer: %v", err)
	}
	opYML := string(findOp(t, plan, "operator.yml").Data)
	if !strings.Contains(opYML, "token_env: MY_PDP_TOKEN") {
		t.Fatalf("expected fallback to derive token_env from fragments.local.authorizer.token:\n%s", opYML)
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

	// Self-contained test (runs in CI even without sibling ../registry checkout).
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
							"authorizer":   map[string]any{"mode": "authzen", "roles_property": "cerbos.roles"},
						},
						Operator: map[string]any{
							"authorizer": map[string]any{"mode": "authzen", "url": "http://cerbos:3592", "timeout": "2s"},
						},
						Local: map[string]any{
							"authorizer": map[string]any{"url": "http://cerbos:3592", "timeout": "2s"},
						},
						InfraCompose: "docker-compose.yml",
					},
				},
				Prompts: map[string]string{},
			}
		}

		// Day 1: init with cerbos in customer authorizer slot.
		dir := t.TempDir()
		initPlan, err := Build(baseSpec, []*plugin.Plugin{mkCerbos(plugin.SlotAuthorizer)}, nil)
		if err != nil {
			t.Fatalf("Day-1 Build: %v", err)
		}
		if _, err := initPlan.Apply(dir, false); err != nil {
			t.Fatalf("Day-1 Apply: %v", err)
		}
		// Simulate user customizing a Cerbos policy file.
		policyPath := filepath.Join(dir, "authorizer", "policies", "resource.yaml")
		if err := os.WriteFile(policyPath, []byte("# user customized policy\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		// Day 2: add cerbos to operator-authorizer slot.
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
		if !strings.Contains(string(opBytes), "url: http://cerbos:3592") {
			t.Fatalf("operator.yml missing cerbos url:\n%s", opBytes)
		}
		gotPolicy, _ := os.ReadFile(policyPath)
		if string(gotPolicy) != "# user customized policy\n" {
			t.Fatalf("user customized policy was overwritten: %q", string(gotPolicy))
		}
	})

	// Real sibling registry plugins: cerbos+cerbos, keycloak+keycloak, and topaz+cerbos (different plugins must NOT share).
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
		if !strings.Contains(string(locKC), "operator-console") {
			t.Fatalf("plat5.local.yml missing operator.idp wiring:\n%s", locKC)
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
	plat5YML := `kinds:
  organization:
    path: /orgs/{organization}
    list_permission: organization:read
roles:
  admin:
    permissions: ["*"]
    bindable_at: [organization]
creator_role: admin
services:
  - services/identity.yml
`
	identityYML := `identity:
  url: http://identity:3000
  scopes:
    organization:
      routes:
        - path: /
          methods: [GET]
          permissions: [organization:read]
`
	mkExample := func(t *testing.T, localYML string) string {
		t.Helper()
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "plat5.yml"), []byte(plat5YML), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(dir, "services"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "services", "identity.yml"), []byte(identityYML), 0o644); err != nil {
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
