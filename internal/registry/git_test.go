package registry

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/plat5dev/cli/internal/plugin"
)

func TestIsGitSourceAndSplit(t *testing.T) {
	cases := []struct {
		raw        string
		wantGit    bool
		wantURL    string
		wantSubdir string
		wantRef    string
	}{
		{
			raw:     "git@gitlab.com:acme/plat5-registry.git",
			wantGit: true,
			wantURL: "git@gitlab.com:acme/plat5-registry.git",
		},
		{
			raw:        "git@gitlab.com:acme/plugins.git//services/billing@v1.2.0",
			wantGit:    true,
			wantURL:    "git@gitlab.com:acme/plugins.git",
			wantSubdir: "services/billing",
			wantRef:    "v1.2.0",
		},
		{
			raw:        "ssh://git@gitlab.internal:2222/acme/plugins.git//idp/sso@main",
			wantGit:    true,
			wantURL:    "ssh://git@gitlab.internal:2222/acme/plugins.git",
			wantSubdir: "idp/sso",
			wantRef:    "main",
		},
		{
			raw:     "ssh://git@github.com/acme/repo.git",
			wantGit: true,
			wantURL: "ssh://git@github.com/acme/repo.git",
		},
		{
			raw:        "https://gitlab.com/acme/plugins.git//services/orders@v2.0.0",
			wantGit:    true,
			wantURL:    "https://gitlab.com/acme/plugins.git",
			wantSubdir: "services/orders",
			wantRef:    "v2.0.0",
		},
		{
			raw:        "git+https://code.corp.local/acme/plugins//ci/custom@release-1",
			wantGit:    true,
			wantURL:    "https://code.corp.local/acme/plugins",
			wantSubdir: "ci/custom",
			wantRef:    "release-1",
		},
		{
			raw:     "https://example.com/plugin.tar.gz",
			wantGit: false,
		},
		{
			raw:     "plat5dev/registry",
			wantGit: false,
		},
		{
			raw:     "./local-plugin",
			wantGit: false,
		},
	}

	for _, tc := range cases {
		if got := IsGitSource(tc.raw); got != tc.wantGit {
			t.Errorf("IsGitSource(%q) = %v, want %v", tc.raw, got, tc.wantGit)
			continue
		}
		if !tc.wantGit {
			continue
		}
		gotURL, gotSub, gotRef := splitGitSource(tc.raw)
		if gotURL != tc.wantURL || gotSub != tc.wantSubdir || gotRef != tc.wantRef {
			t.Errorf("splitGitSource(%q) = (%q, %q, %q), want (%q, %q, %q)",
				tc.raw, gotURL, gotSub, gotRef, tc.wantURL, tc.wantSubdir, tc.wantRef)
		}
	}
}

func TestGitTransportRegistryAndDirectPlugin(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())

	// Create a real local bare Git repository containing a registry.yml and inline plugin.
	workDir := t.TempDir()
	bareDir := filepath.Join(t.TempDir(), "acme-registry.git")
	mustGit(t, "", "init", "--bare", bareDir)
	mustGit(t, "", "init", workDir)
	mustGit(t, workDir, "config", "user.email", "dev@acme.test")
	mustGit(t, workDir, "config", "user.name", "Acme Dev")

	regYML := `schema: 1
name: acme
entries:
  - id: corp-sso
    type: idp
    description: Internal Corporate SSO
    versions:
      - version: 1.0.0
        cli: ">=0.18.0"
        path: idp/corp-sso
`
	plugYML := `schema: 1
name: corp-sso
type: idp
description: Internal Corporate SSO
`
	if err := os.MkdirAll(filepath.Join(workDir, "idp", "corp-sso"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workDir, IndexFileName), []byte(regYML), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workDir, "idp", "corp-sso", plugin.ManifestName), []byte(plugYML), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, workDir, "add", "-A")
	mustGit(t, workDir, "commit", "-m", "initial")
	mustGit(t, workDir, "tag", "v1.0.0")
	mustGit(t, workDir, "remote", "add", "origin", bareDir)
	mustGit(t, workDir, "push", "origin", "HEAD", "--tags")

	gitURL := "file://" + bareDir

	// 1. Direct Git plugin resolution with //subdir@tag.
	res := &Resolver{CLIVersion: "0.18.0"}
	direct, err := res.Resolve(gitURL + "//idp/corp-sso@v1.0.0")
	if err != nil {
		t.Fatalf("Resolve(direct git subdir@tag): %v", err)
	}
	if direct.Manifest.Name != "corp-sso" || direct.Manifest.Type != plugin.TypeIdP {
		t.Fatalf("unexpected direct git plugin: %+v", direct.Manifest)
	}
	direct.Close()

	// 2. Register the Git repo as a 3rd-party registry, resolve inline path: plugin, and update.
	cfg := Config{Registries: []RegistryRef{{Name: "acme", Source: gitURL}}}
	if err := SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	fromReg, err := res.Resolve("acme/corp-sso")
	if err != nil {
		t.Fatalf("Resolve(acme/corp-sso from git registry): %v", err)
	}
	if fromReg.Manifest.Name != "corp-sso" {
		t.Fatalf("unexpected plugin from git registry: %+v", fromReg.Manifest)
	}
	fromReg.Close()

	if err := res.Update("acme"); err != nil {
		t.Fatalf("Update(acme): %v", err)
	}

	// 3. Offline fallback: remove the remote bare repo and expire cache TTL; cached clone still serves inline plugins!
	if err := os.RemoveAll(bareDir); err != nil {
		t.Fatal(err)
	}
	cacheBase, _ := CacheDir()
	_ = os.Remove(filepath.Join(cacheBase, "acme", ".fetched"))

	offline, err := res.Resolve("acme/corp-sso")
	if err != nil {
		t.Fatalf("offline fallback for cached git registry failed: %v", err)
	}
	offline.Close()
}

func mustGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}
