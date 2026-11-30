package blueprint

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/plat5dev/cli/internal/compose"
	"github.com/plat5dev/cli/internal/config"
	"github.com/plat5dev/cli/internal/plugin"
	"github.com/plat5dev/cli/internal/stack"
)

// TestGeneratedProjectsComposeConfig validates that covering generated projects
// produce 100% valid Docker Compose configurations across Plat5 core,
// project infra (docker-compose.infra.yml), and project apps (docker-compose.yml).
func TestGeneratedProjectsComposeConfig(t *testing.T) {
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker not installed")
	}
	if err := exec.Command("docker", "compose", "version").Run(); err != nil {
		t.Skip("docker compose not available")
	}
	res := siblingResolver(t)
	baseSpec := Spec{
		ProjectID: "compose-check",
		Versions:  map[string]string{"plat5": "v0.19.0", "auth": "v0.4.2", "operator": "v0.9.0"},
	}

	cases := []struct {
		name  string
		specs []struct{ ref, slot, as string }
	}{
		{
			name: "enterprise-cerbos-keycloak-go-fiber-consoles",
			specs: []struct{ ref, slot, as string }{
				{"enterprise", plugin.SlotPreset, ""},
				{"keycloak", plugin.SlotIdP, ""},
				{"cerbos", plugin.SlotAuthorizer, ""},
				{"cerbos", plugin.SlotOperatorAuthorizer, ""},
				{"okta", plugin.SlotOperatorIdP, ""},
				{"go-fiber-tasks-api", plugin.SlotService, "api"},
				{"go-fiber-service", plugin.SlotService, "orders"},
				{"solid-customer-console", plugin.SlotCustomerConsole, ""},
				{"solid-operator-console", plugin.SlotOperatorConsole, ""},
				{"grafana-cloud", plugin.SlotObservability, ""},
			},
		},
		{
			name: "saas-topaz-bun-effect-local-lgtm",
			specs: []struct{ ref, slot, as string }{
				{"saas", plugin.SlotPreset, ""},
				{"topaz", plugin.SlotAuthorizer, ""},
				{"bun-effect-tasks-api", plugin.SlotService, "api"},
				{"solid-customer-console", plugin.SlotCustomerConsole, ""},
				{"local-lgtm", plugin.SlotObservability, ""},
			},
		},
		{
			name: "saas-node-fastify-go-topaz",
			specs: []struct{ ref, slot, as string }{
				{"saas", plugin.SlotPreset, ""},
				{"node-fastify-tasks-api", plugin.SlotService, "api"},
				{"custom-otlp", plugin.SlotObservability, ""},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			var plugins []*plugin.Plugin
			for _, s := range tc.specs {
				p := mustLoad(t, res, s.ref, s.slot, s.as, nil)
				p.Prompts = samplePrompts(p)
				plugins = append(plugins, p)
			}
			plan, err := Build(baseSpec, plugins, nil)
			if err != nil {
				t.Fatalf("Build: %v", err)
			}
			dir := t.TempDir()
			if _, err := plan.Apply(dir, false); err != nil {
				t.Fatalf("Apply: %v", err)
			}
			localPath := filepath.Join(dir, config.FileName)
			data, err := os.ReadFile(localPath)
			if err != nil {
				t.Fatal(err)
			}
			f, err := config.Parse(data)
			if err != nil {
				t.Fatal(err)
			}
			resolved, err := config.Resolve(f, localPath, config.Overrides{})
			if err != nil {
				t.Fatal(err)
			}
			stk, err := stack.New(resolved, nil)
			if err != nil {
				t.Fatal(err)
			}
			if err := stk.Prepare(); err != nil {
				t.Fatal(err)
			}
			checkRunnerConfig(t, "stack", stk.Runner())
			if ir := stk.InfraRunner(); ir != nil {
				checkRunnerConfig(t, "infra", *ir)
			}
			if ar := stk.AppRunner(); ar != nil {
				checkRunnerConfig(t, "app", *ar)
			}
		})
	}
}

func checkRunnerConfig(t *testing.T, label string, r compose.Runner) {
	t.Helper()
	args := []string{"compose", "-p", r.ProjectName, "--project-directory", r.Dir}
	for _, f := range r.Files {
		args = append(args, "-f", f)
	}
	args = append(args, "config", "--quiet")
	cmd := exec.Command("docker", args...)
	cmd.Dir = r.Dir
	cmd.Env = append(os.Environ(), r.Env...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%s docker compose config failed: %v\n%s", label, err, out)
	}
}
