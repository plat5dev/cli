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

	t.Run("enterprise + auth0 + cerbos + go-fiber + okta-op + grafana-cloud + ci + overlays", func(t *testing.T) {
		plugins := []*plugin.Plugin{
			mustLoad(t, res, "enterprise", plugin.SlotPreset, "", nil),
			mustLoad(t, res, "auth0", plugin.SlotIdP, "", map[string]string{
				"domain": "acme.us.auth0.com", "audience": "https://api.acme.com", "client_id": "spa123",
			}),
			mustLoad(t, res, "cerbos", plugin.SlotAuthorizer, "", nil),
			mustLoad(t, res, "go-fiber-tasks-api", plugin.SlotService, "api", nil),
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

		// Verify secret hygiene: glc_supersecret MUST be in .env.local (0600) and NEVER in plat5.local.yml or .env.example.
		localYML, _ := os.ReadFile(filepath.Join(dir, config.FileName))
		if strings.Contains(string(localYML), "glc_supersecret") {
			t.Fatal("secret leaked into plat5.local.yml!")
		}
		envEx, _ := os.ReadFile(filepath.Join(dir, ".env.example"))
		if strings.Contains(string(envEx), "glc_supersecret") {
			t.Fatal("secret leaked into .env.example!")
		}
		envLoc, err := os.ReadFile(filepath.Join(dir, ".env.local"))
		if err != nil || !strings.Contains(string(envLoc), "GRAFANA_CLOUD_TOKEN=glc_supersecret") {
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

		// Verify Cerbos assembled in hybrid mode: authorizer.roles_property + roles without permissions + hybrid identity routes.
		p5, _ := os.ReadFile(filepath.Join(dir, "plat5.yml"))
		p5s := string(p5)
		if !strings.Contains(p5s, "roles_property: cerbos.roles") || !strings.Contains(p5s, "creator_role: admin") {
			t.Fatalf("expected hybrid cerbos plat5.yml:\n%s", p5s)
		}
		if strings.Contains(p5s, "custom_roles:") {
			t.Fatalf("hybrid cerbos plat5.yml should strip custom_roles:\n%s", p5s)
		}
		idYML, _ := os.ReadFile(filepath.Join(dir, "services", "identity.yml"))
		ids := string(idYML)
		if !strings.Contains(ids, "/bindings") || !strings.Contains(ids, "/groups") || strings.Contains(ids, "/permissions") {
			t.Fatalf("expected hybrid identity routes (bindings+groups, no /permissions):\n%s", ids)
		}
	})

	t.Run("saas + topaz + bun-effect adapts permission_separator to underscore", func(t *testing.T) {
		plugins := []*plugin.Plugin{
			mustLoad(t, res, "saas", plugin.SlotPreset, "", nil),
			mustLoad(t, res, "topaz", plugin.SlotAuthorizer, "", nil),
			mustLoad(t, res, "bun-effect-tasks-api", plugin.SlotService, "api", nil),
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
		if !strings.Contains(string(apiSvc), "project_read") || strings.Contains(string(apiSvc), "project:read") {
			t.Fatalf("api.yml should use underscore separator:\n%s", apiSvc)
		}
		idSvc, _ := os.ReadFile(filepath.Join(dir, "services", "identity.yml"))
		if !strings.Contains(string(idSvc), "organization_read") {
			t.Fatalf("identity.yml should use underscore separator:\n%s", idSvc)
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
		mustLoad(t, res, "go-fiber-tasks-api", plugin.SlotService, "api", nil),
	}, existing); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("expected duplicate service failure, got %v", err)
	}
}

func TestSecurityPathTraversalAndGlobalSecretScan(t *testing.T) {
	res := siblingResolver(t)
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
	if _, err := Build(baseSpec, []*plugin.Plugin{mustLoad(t, res, "minimal", plugin.SlotPreset, "", nil), evilTarget}, nil); err == nil || !strings.Contains(err.Error(), "escapes root") {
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
	if _, err := Build(baseSpec, []*plugin.Plugin{mustLoad(t, res, "minimal", plugin.SlotPreset, "", nil), evilSvc}, nil); err == nil || !strings.Contains(err.Error(), "escapes root") {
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
	if _, err := Build(baseSpec, []*plugin.Plugin{mustLoad(t, res, "minimal", plugin.SlotPreset, "", nil), leakPlugin}, nil); err == nil || !strings.Contains(err.Error(), "secret prompt value must not be written into leak.yml") {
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
	plan, err := Build(baseSpec, []*plugin.Plugin{mustLoad(t, res, "saas", plugin.SlotPreset, "", nil), otlpWithHdr}, nil)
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
	plan2, err := Build(baseSpec, []*plugin.Plugin{mustLoad(t, res, "saas", plugin.SlotPreset, "", nil), azWithTok}, nil)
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
	plan3, err := Build(baseSpec, []*plugin.Plugin{mustLoad(t, res, "saas", plugin.SlotPreset, "", nil), azNoTok}, nil)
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
	plan4, err := Build(baseSpec, []*plugin.Plugin{mustLoad(t, res, "saas", plugin.SlotPreset, "", nil), gh}, nil)
	if err != nil {
		t.Fatalf("github-actions: %v", err)
	}
	wf := string(findOp(t, plan4, ".github/workflows/plat5-config.yml").Data)
	if !strings.Contains(wf, "https://cp.acme.com") {
		t.Fatalf("github-actions workflow should include control_plane_url:\n%s", wf)
	}

	// 4. go-topaz-documents-api requires the topaz authorizer plugin and composes with it cleanly.
	_, err = Build(baseSpec, []*plugin.Plugin{
		mustLoad(t, res, "saas", plugin.SlotPreset, "", nil),
		mustLoad(t, res, "go-topaz-documents-api", plugin.SlotService, "api", nil),
	}, nil)
	if err == nil || !strings.Contains(err.Error(), `requires authorizer "topaz"`) {
		t.Fatalf("expected requires authorizer topaz error, got %v", err)
	}
	if _, err := Build(baseSpec, []*plugin.Plugin{
		mustLoad(t, res, "saas", plugin.SlotPreset, "", nil),
		mustLoad(t, res, "topaz", plugin.SlotAuthorizer, "", nil),
		mustLoad(t, res, "go-topaz-documents-api", plugin.SlotService, "api", nil),
	}, nil); err != nil {
		t.Fatalf("go-topaz-documents-api with topaz authorizer: %v", err)
	}

	// 5. Bare service starters mount cleanly at /<ServiceName> alongside a tasks API,
	// whereas adding a second tasks API fails offline route collision validation.
	plan5, err := Build(baseSpec, []*plugin.Plugin{
		mustLoad(t, res, "saas", plugin.SlotPreset, "", nil),
		mustLoad(t, res, "go-fiber-tasks-api", plugin.SlotService, "api", nil),
		mustLoad(t, res, "go-fiber-service", plugin.SlotService, "orders", nil),
		mustLoad(t, res, "bun-effect-service", plugin.SlotService, "billing", nil),
	}, nil)
	if err != nil {
		t.Fatalf("tasks api + bare services: %v", err)
	}
	if ordersYML := string(findOp(t, plan5, "services/orders.yml").Data); !strings.Contains(ordersYML, "path: /orders") {
		t.Fatalf("orders service should mount /orders:\n%s", ordersYML)
	}
	if _, err := Build(baseSpec, []*plugin.Plugin{
		mustLoad(t, res, "saas", plugin.SlotPreset, "", nil),
		mustLoad(t, res, "go-fiber-tasks-api", plugin.SlotService, "api", nil),
		mustLoad(t, res, "bun-effect-tasks-api", plugin.SlotService, "tasks2", nil),
	}, nil); err == nil || !strings.Contains(err.Error(), "collides with") {
		t.Fatalf("expected route collision between two tasks APIs, got %v", err)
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
