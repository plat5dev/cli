package registry

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/plat5dev/cli/internal/plugin"
)

func TestVersionSelection(t *testing.T) {
	versions := []Version{
		{Version: "2.0.0", CLI: ">=0.25.0", Path: "v2"},
		{Version: "1.2.0", CLI: ">=0.18.0", Path: "v12"},
		{Version: "1.0.0", CLI: ">=0.17.0", Path: "v1"},
	}
	if v := selectCompatibleVersion(versions, "0.20.0"); v == nil || v.Version != "1.2.0" {
		t.Fatalf("0.20.0: got %+v, want 1.2.0", v)
	}
	if v := selectCompatibleVersion(versions, "0.25.0"); v == nil || v.Version != "2.0.0" {
		t.Fatalf("0.25.0: got %+v, want 2.0.0", v)
	}
	if v := selectCompatibleVersion(versions, "dev"); v == nil || v.Version != "2.0.0" {
		t.Fatalf("dev: got %+v, want 2.0.0", v)
	}
	if v := selectCompatibleVersion(versions, "0.16.0"); v != nil {
		t.Fatalf("0.16.0: got %+v, want nil", v)
	}
}

func TestValidateAndResolveSiblingRegistry(t *testing.T) {
	root := filepath.Join("..", "..", "..")
	regDir := filepath.Join(root, "registry")
	if _, err := os.Stat(filepath.Join(regDir, IndexFileName)); err != nil {
		t.Skip("no sibling registry checkout")
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())

	problems, err := ValidateDir(regDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(problems) > 0 {
		t.Fatalf("registry validation problems:\n%s", strings.Join(problems, "\n"))
	}

	res := &Resolver{SourcesDir: root, CLIVersion: "0.20.0"}
	for _, tc := range []struct {
		ref      string
		wantType string
	}{
		{"auth0", plugin.TypeIdP},
		{"cerbos", plugin.TypeAuthorizer},
		{"go-fiber-service", plugin.TypeService},
		{"bun-effect-service", plugin.TypeService},
		{"node-fastify-service", plugin.TypeService},
		{"solid-customer-console", plugin.TypeCustomerConsole},
		{"solid-operator-console", plugin.TypeOperatorConsole},
		{"grafana-cloud", plugin.TypeObservability},
		{"github-actions", plugin.TypeCI},
	} {
		p, err := res.Resolve(tc.ref)
		if err != nil {
			t.Errorf("Resolve(%q): %v", tc.ref, err)
			continue
		}
		if p.Manifest.Type != tc.wantType {
			t.Errorf("Resolve(%q): type=%q, want %q", tc.ref, p.Manifest.Type, tc.wantType)
		}
		p.Close()
	}

	// Standalone examples resolve via ResolveExample and are rejected by Resolve (plat5 add).
	for _, exID := range []string{"tasks-saas", "topaz-documents", "enterprise-sso"} {
		if _, err := res.Resolve(exID); err == nil || !strings.Contains(err.Error(), "--example") {
			t.Errorf("Resolve(%q) should suggest --example, got %v", exID, err)
		}
		ex, err := res.ResolveExample(exID)
		if err != nil {
			t.Errorf("ResolveExample(%q): %v", exID, err)
			continue
		}
		ex.Close()
	}

	results, err := res.Search("cerbos", plugin.TypeAuthorizer)
	if err != nil || len(results) != 1 || results[0].Entry.ID != "cerbos" {
		t.Fatalf("Search: %+v %v", results, err)
	}
}

func TestParseIndexValidatesEntryType(t *testing.T) {
	bad := []byte(`schema: 1
name: test
entries:
  - id: foo
    type: bogus-type
    description: Bad entry
    versions:
      - version: 1.0.0
        path: foo
`)
	if _, err := ParseIndex(bad); err == nil || !strings.Contains(err.Error(), "unknown type") {
		t.Fatalf("expected unknown type error, got %v", err)
	}

	good := []byte(`schema: 1
name: test
entries:
  - id: demo
    type: example
    description: Valid example entry
    versions:
      - version: 1.0.0
        path: examples/demo
`)
	if _, err := ParseIndex(good); err != nil {
		t.Fatalf("expected valid example type to pass, got %v", err)
	}
}
