package cmd

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/plat5dev/cli/internal/config"
	"github.com/plat5dev/cli/internal/plugin"
	"github.com/plat5dev/cli/internal/state"
)

func siblingRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "registry", "registry.yml")); err != nil {
		t.Skip("no sibling registry checkout")
	}
	return root
}

func runNewInit(t *testing.T, args ...string) (string, error) {
	t.Helper()
	cmd := newInitCmd()
	cmd.SetArgs(args)
	var err error
	out := captureStdout(t, func() {
		err = cmd.Execute()
	})
	return out, err
}

func TestParsePairs(t *testing.T) {
	out := map[string]string{}
	if err := parsePairs("--version", []string{"plat5=v0.19.0"}, config.Sources, out); err != nil || out["plat5"] != "v0.19.0" {
		t.Fatalf("%v %v", out, err)
	}
	if err := parsePairs("--version", []string{"operator=v0.9.0"}, config.Sources, out); err != nil || out["operator"] != "v0.9.0" {
		t.Fatalf("%v %v", out, err)
	}
	if err := parsePairs("--version", []string{"billing=v1"}, config.Sources, out); err == nil {
		t.Fatal("unknown key")
	}
	if err := parsePairs("--version", []string{"plat5"}, config.Sources, out); err == nil {
		t.Fatal("missing value")
	}
}

func TestInitNoneSlotSemantics(t *testing.T) {
	root := siblingRoot(t)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())

	t.Run("all-none-planes", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "bare-none")
		out, err := runNewInit(t,
			dir,
			"--registry", filepath.Join(root, "registry"),
			"--version", "plat5=v0.19.0",
			"--preset", "minimal",
			"--auth", "none",
			"--operator", "none",
			"--observability", "none",
			"-y",
		)
		if err != nil {
			t.Fatalf("init failed: %v\n%s", err, out)
		}
		if _, err := os.Stat(filepath.Join(dir, "operator.yml")); !os.IsNotExist(err) {
			t.Fatal("--operator none should not write operator.yml")
		}
		raw, err := os.ReadFile(filepath.Join(dir, config.FileName))
		if err != nil {
			t.Fatal(err)
		}
		f, err := config.Parse(raw)
		if err != nil {
			t.Fatalf("parse local yml: %v\n%s", err, raw)
		}
		if f.Modules[config.ModuleAuth] || f.Modules[config.ModuleObservability] || f.Modules[config.ModuleOperator] {
			t.Fatalf("expected all three modules false, got %+v\n%s", f.Modules, raw)
		}
		if f.Versions[config.VersionAuth] != "" || f.Versions[config.VersionOperator] != "" {
			t.Fatalf("unused auth/operator versions should not be fetched: %+v", f.Versions)
		}
		for _, want := range []string{"--auth none", "--operator none", "--observability none"} {
			if !strings.Contains(out, want) {
				t.Errorf("reproduce output missing %q:\n%s", want, out)
			}
		}
		// Resolve should fail cleanly telling user to configure idp:
		if _, err := config.Resolve(f, filepath.Join(dir, config.FileName), config.Overrides{}); err == nil || !strings.Contains(err.Error(), "modules.auth is off") {
			t.Fatalf("expected modules.auth is off error on Resolve, got %v", err)
		}
	})

	t.Run("operator-enabled-with-operator-auth-none", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "op-no-auth")
		out, err := runNewInit(t,
			dir,
			"--registry", filepath.Join(root, "registry"),
			"--version", "plat5=v0.19.0",
			"--version", "auth=v0.4.2",
			"--version", "operator=v0.9.0",
			"--preset", "minimal",
			"--operator-auth", "none",
			"-y",
		)
		if err != nil {
			t.Fatalf("init failed: %v\n%s", err, out)
		}
		if _, err := os.Stat(filepath.Join(dir, "operator.yml")); err != nil {
			t.Fatalf("--operator-auth none should still write operator.yml: %v", err)
		}
		raw, err := os.ReadFile(filepath.Join(dir, config.FileName))
		if err != nil {
			t.Fatal(err)
		}
		f, err := config.Parse(raw)
		if err != nil {
			t.Fatalf("parse local yml: %v\n%s", err, raw)
		}
		if !f.Modules[config.ModuleOperator] {
			t.Fatalf("expected modules.operator=true:\n%s", raw)
		}
		if f.Operator.Auth == nil || *f.Operator.Auth {
			t.Fatalf("expected operator.auth=false:\n%s", raw)
		}
		if !strings.Contains(out, "--operator-auth none") || strings.Contains(out, "--operator none") {
			t.Errorf("unexpected reproduce output:\n%s", out)
		}
		// Resolve should fail cleanly telling user to configure operator.idp:
		if _, err := config.Resolve(f, filepath.Join(dir, config.FileName), config.Overrides{}); err == nil || !strings.Contains(err.Error(), "operator.auth is off") {
			t.Fatalf("expected operator.auth is off error on Resolve, got %v", err)
		}
	})

	t.Run("operator-none-conflicts-with-operator-auth", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "conflict")
		_, err := runNewInit(t,
			dir,
			"--registry", filepath.Join(root, "registry"),
			"--operator", "none",
			"--operator-auth", "okta",
			"-y",
		)
		if err == nil || !strings.Contains(err.Error(), "--operator none cannot be combined with --operator-auth") {
			t.Fatalf("expected conflict error, got %v", err)
		}
	})

	t.Run("customer-console-none-preserved-in-reproduce", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "custom-ui")
		out, err := runNewInit(t,
			dir,
			"--sources", root,
			"--version", "plat5=v0.19.0",
			"--version", "auth=v0.4.2",
			"--preset", "minimal",
			"--service", "bun-effect-service:api",
			"--customer-console", "none",
			"--operator", "none",
			"--observability", "none",
			"-y",
		)
		if err != nil {
			t.Fatalf("init failed: %v\n%s", err, out)
		}
		if !strings.Contains(out, "--customer-console none") {
			t.Errorf("Reproduce output dropped --customer-console none:\n%s", out)
		}
	})
}

func TestInitSourcesAndOwnerGuard(t *testing.T) {
	root := siblingRoot(t)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())

	missing := filepath.Join(t.TempDir(), "nope")
	if _, err := runNewInit(t, filepath.Join(t.TempDir(), "x"), "--sources", missing, "-y"); err == nil || !strings.Contains(err.Error(), "--sources "+missing+": no directory at") {
		t.Fatalf("want --sources error, got %v", err)
	}

	// Owner guard test.
	a, b := ownerProjects(t)
	if err := state.Save(state.State{ProjectID: "scratch", Owner: a}); err != nil {
		t.Fatal(err)
	}
	fresh := filepath.Join(filepath.Dir(filepath.Dir(b)), "c", "work")
	_, err := runNewInit(t, fresh, "--project-id", "scratch", "--registry", filepath.Join(root, "registry"), "--version", "plat5=v0.19.0", "--auth", "none", "--operator", "none", "-y")
	if err == nil || !strings.Contains(err.Error(), `project id "scratch" belongs to the project in `+a) {
		t.Fatalf("expected owner guard error, got %v", err)
	}
	if _, err := os.Stat(fresh); !os.IsNotExist(err) {
		t.Errorf("init created %s despite owner guard", fresh)
	}
}

func TestApplyPromptFlagsSlotDisambiguation(t *testing.T) {
	p1 := &plugin.Plugin{
		Manifest: plugin.Manifest{Name: "okta"},
		Slot:     plugin.SlotAuth,
		Prompts:  map[string]string{},
	}
	p2 := &plugin.Plugin{
		Manifest: plugin.Manifest{Name: "okta"},
		Slot:     plugin.SlotOperatorAuth,
		Prompts:  map[string]string{},
	}

	// Ambiguous plugin name errors cleanly with slot hints.
	if err := applyPromptFlags([]*plugin.Plugin{p1, p2}, []string{"okta.domain=a.okta.com"}); err == nil || !strings.Contains(err.Error(), "auth.domain") || !strings.Contains(err.Error(), "operator-auth.domain") {
		t.Fatalf("expected ambiguity error, got %v", err)
	}

	// Slot-qualified keys disambiguate cleanly.
	if err := applyPromptFlags([]*plugin.Plugin{p1, p2}, []string{"auth.domain=cust.okta.com", "operator-auth.domain=corp.okta.com"}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if p1.Prompts["domain"] != "cust.okta.com" || p2.Prompts["domain"] != "corp.okta.com" {
		t.Fatalf("got p1=%v p2=%v", p1.Prompts, p2.Prompts)
	}
}

func TestPromptValidationAndWhen(t *testing.T) {
	if err := plugin.ValidatePromptValue("http_url", "https://pdp.example.com"); err != nil {
		t.Fatal(err)
	}
	if err := plugin.ValidatePromptValue("http_url", "not-a-url"); err == nil {
		t.Fatal("expected http_url failure")
	}
	if err := plugin.ValidatePromptValue("hostname", "acme.us.auth0.com"); err != nil {
		t.Fatal(err)
	}
	if err := plugin.ValidatePromptValue("hostname", "https://acme.us.auth0.com"); err == nil {
		t.Fatal("expected hostname failure on scheme")
	}
	if err := plugin.ValidatePromptValue("email", "ops@example.com"); err != nil {
		t.Fatal(err)
	}
	if err := plugin.ValidatePromptValue("email", "not-email"); err == nil {
		t.Fatal("expected email failure")
	}

	if plugin.EvalWhen("header_name != ", map[string]string{"header_name": ""}) {
		t.Fatal("expected false when header_name is empty")
	}
	if !plugin.EvalWhen("header_name != ", map[string]string{"header_name": "Authorization"}) {
		t.Fatal("expected true when header_name is set")
	}
}

func captureStdout(t *testing.T, f func()) string {
	t.Helper()
	r, w, _ := os.Pipe()
	old := os.Stdout
	os.Stdout = w
	f()
	w.Close()
	os.Stdout = old
	data, _ := io.ReadAll(r)
	return string(data)
}

// samePath compares paths through symlinks (macOS's temp dir is under /private).
func samePath(a, b string) bool {
	ra, errA := filepath.EvalSymlinks(a)
	rb, errB := filepath.EvalSymlinks(b)
	return errA == nil && errB == nil && ra == rb
}
