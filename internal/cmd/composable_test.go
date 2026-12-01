package cmd

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestComposableCLIBlackBox compiles the real `plat5` binary and runs end-to-end
// black-box tests for `registry`, `init --dry-run`, `init` + `Reproduce` round-trip,
// `validate`, and Day-2 `add --dry-run` / `add`.
func TestComposableCLIBlackBox(t *testing.T) {
	root := filepath.Join("..", "..", "..")
	absRoot, err := filepath.Abs(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(absRoot, "registry", "registry.yml")); err != nil {
		t.Skip("no sibling registry checkout")
	}

	bin := filepath.Join(t.TempDir(), "plat5")
	build := exec.Command("go", "build", "-o", bin, "../../cmd/plat5")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}

	xdgCfg := t.TempDir()
	xdgCache := t.TempDir()
	xdgState := t.TempDir()
	runCLI := func(dir string, args ...string) (string, error) {
		cmd := exec.Command(bin, args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"XDG_CONFIG_HOME="+xdgCfg,
			"XDG_CACHE_HOME="+xdgCache,
			"XDG_STATE_HOME="+xdgState,
		)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	// 1. `plat5 registry validate` (includes sample assembly validation!)
	out, err := runCLI(absRoot, "registry", "validate", filepath.Join(absRoot, "registry"))
	if err != nil || !strings.Contains(out, "sample assemblies passed") {
		t.Fatalf("registry validate: %v\n%s", err, out)
	}

	// 2. `plat5 registry add / list / search / remove`
	if out, err := runCLI(absRoot, "registry", "add", "local-test", filepath.Join(absRoot, "registry")); err != nil {
		t.Fatalf("registry add: %v\n%s", err, out)
	}
	if out, err := runCLI(absRoot, "registry", "list"); err != nil || !strings.Contains(out, "local-test") {
		t.Fatalf("registry list: %v\n%s", err, out)
	}
	if out, err := runCLI(absRoot, "registry", "remove", "local-test"); err != nil {
		t.Fatalf("registry remove: %v\n%s", err, out)
	}
	if out, err := runCLI(absRoot, "registry", "search", "--type", "authorizer", "--sources", absRoot); err != nil || !strings.Contains(out, "cerbos") {
		t.Fatalf("registry search: %v\n%s", err, out)
	}

	// 3. `plat5 init --example tasks-saas --dry-run` writes zero files, and real `--example` validates cleanly.
	dryDir := filepath.Join(t.TempDir(), "dry-proj")
	out, err = runCLI(absRoot, "init", dryDir, "--sources", absRoot, "--example", "tasks-saas", "--dry-run", "-y")
	if err != nil || !strings.Contains(out, "plat5.yml") {
		t.Fatalf("init --example --dry-run: %v\n%s", err, out)
	}
	if _, err := os.Stat(dryDir); !os.IsNotExist(err) {
		t.Fatalf("init --dry-run created directory %s", dryDir)
	}
	exDir := filepath.Join(t.TempDir(), "ex-tasks")
	if out, err := runCLI(absRoot, "init", exDir, "--sources", absRoot, "--example", "tasks-saas", "-y"); err != nil {
		t.Fatalf("init --example tasks-saas: %v\n%s", err, out)
	}
	if vOut, err := runCLI(exDir, "validate"); err != nil {
		t.Fatalf("validate example tasks-saas: %v\n%s", err, vOut)
	}

	// 4. Real `plat5 init` + `plat5 validate` + `Reproduce this setup:` round-trip!
	projA := filepath.Join(t.TempDir(), "proj-a")
	out, err = runCLI(absRoot, "init", projA, "--sources", absRoot,
		"--idp", "auth0", "--set", "auth0.domain=acme.us.auth0.com", "--set", "auth0.audience=https://api.acme.com",
		"--authorizer", "cerbos",
		"--service", "go-fiber-service:api",
		"--customer-console", "solid-customer-console",
		"--ci", "github-actions",
		"-y",
	)
	if err != nil {
		t.Fatalf("init proj-a: %v\n%s", err, out)
	}
	if vOut, err := runCLI(projA, "validate"); err != nil {
		t.Fatalf("validate proj-a: %v\n%s", err, vOut)
	}

	// Extract printed Reproduce command and replay it into proj-b!
	var reproLine string
	lines := strings.Split(out, "\n")
	for i, l := range lines {
		if strings.Contains(l, "Reproduce this setup:") && i+1 < len(lines) {
			reproLine = strings.TrimSpace(lines[i+1])
			break
		}
	}
	if reproLine == "" {
		t.Fatalf("missing Reproduce line in init output:\n%s", out)
	}
	reproFields := strings.Fields(reproLine)
	// Replace "plat5 init proj-a ..." with "init <projB> --sources <absRoot> --set ... -y"
	projB := filepath.Join(t.TempDir(), "proj-b")
	replayArgs := append([]string{"init", projB}, reproFields[3:]...)
	replayArgs = append(replayArgs, "--sources", absRoot, "--set", "auth0.domain=acme.us.auth0.com", "--set", "auth0.audience=https://api.acme.com", "-y")
	if rOut, err := runCLI(absRoot, replayArgs...); err != nil {
		t.Fatalf("reproduce replay (%v): %v\n%s", replayArgs, err, rOut)
	}
	p5A, _ := os.ReadFile(filepath.Join(projA, "plat5.yml"))
	p5B, _ := os.ReadFile(filepath.Join(projB, "plat5.yml"))
	if string(p5A) != string(p5B) {
		t.Fatalf("reproduced plat5.yml differs!\n--- A ---\n%s\n--- B ---\n%s", p5A, p5B)
	}

	// 5. Day-2 `plat5 add --dry-run` (no disk writes) → real `plat5 add` → `plat5 validate`!
	if dOut, err := runCLI(projA, "add", "env-overlays", "--sources", absRoot, "--dry-run", "-y"); err != nil || !strings.Contains(dOut, "plat5.prod.yml") {
		t.Fatalf("add --dry-run: %v\n%s", err, dOut)
	}
	if _, err := os.Stat(filepath.Join(projA, "plat5.prod.yml")); !os.IsNotExist(err) {
		t.Fatal("add --dry-run wrote plat5.prod.yml")
	}
	if aOut, err := runCLI(projA, "add", "env-overlays", "--sources", absRoot, "-y"); err != nil {
		t.Fatalf("add env-overlays: %v\n%s", err, aOut)
	}
	if vOut, err := runCLI(projA, "validate", "-f", "plat5.yml", "-f", "plat5.prod.yml"); err != nil {
		t.Fatalf("validate overlay: %v\n%s", err, vOut)
	}
}
