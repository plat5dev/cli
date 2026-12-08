package plugin

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/plat5dev/cli/internal/config"
)

func TestParseManifestAndValidation(t *testing.T) {
	raw := `schema: 1
name: stripe-billing
type: service
service_name: billing
description: Stripe billing slice
cli: ">=0.18.0"
prompts:
  - key: stripe_key
    type: secret
    title: Stripe Secret Key
fragments:
  services:
    - src: services/service.yml
      dest: "services/[[.ServiceName]].yml"
  compose: docker-compose.yml
  env:
    - name: STRIPE_SECRET_KEY
      value: "[[.Prompt.stripe_key]]"
      secret: true
`
	m, err := ParseManifest([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	if m.DefaultServiceName() != "billing" || m.DefaultTarget() != "[[.ServiceName]]" {
		t.Fatalf("defaults: %q %q", m.DefaultServiceName(), m.DefaultTarget())
	}
	if len(m.Fragments.Services) != 1 || m.Fragments.Services[0].Src != "services/service.yml" || m.Fragments.Services[0].Dest != "services/[[.ServiceName]].yml" {
		t.Fatalf("services: %+v", m.Fragments.Services)
	}
	if !AllowsSlot(TypeIdP, SlotOperatorIdP) || !AllowsSlot(TypeAuthorizer, SlotOperatorAuthorizer) || AllowsSlot(TypeService, SlotIdP) {
		t.Fatal("slot rules mismatch")
	}

	// Unknown field is rejected.
	if _, err := ParseManifest([]byte("schema: 1\nname: x\ntype: idp\ndescription: x\nbogus: 1\n")); err == nil {
		t.Fatal("unknown field must fail")
	}
}

func TestServiceFragmentStrictUnmarshalYAML(t *testing.T) {
	base := "schema: 1\nname: svc\ntype: service\ndescription: test service\nfragments:\n  services:\n"

	// Valid forms: plain string, mapping with src only, mapping with src+dest.
	validCases := []struct {
		name     string
		entry    string
		wantSrc  string
		wantDest string
	}{
		{"plain string", "    - services/api.yml\n", "services/api.yml", "services/api.yml"},
		{"src only", "    - src: services/api.yml\n", "services/api.yml", "services/api.yml"},
		{"src and dest", "    - src: services/service.yml\n      dest: services/[[.ServiceName]].yml\n", "services/service.yml", "services/[[.ServiceName]].yml"},
	}
	for _, tc := range validCases {
		t.Run(tc.name, func(t *testing.T) {
			m, err := ParseManifest([]byte(base + tc.entry))
			if err != nil {
				t.Fatalf("ParseManifest: %v", err)
			}
			if len(m.Fragments.Services) != 1 || m.Fragments.Services[0].Src != tc.wantSrc || m.Fragments.Services[0].Dest != tc.wantDest {
				t.Fatalf("got %+v, want {%q %q}", m.Fragments.Services, tc.wantSrc, tc.wantDest)
			}
		})
	}

	// Invalid forms: unknown fields, duplicate keys, non-string scalars, non-string field values, sequence.
	invalidCases := []struct {
		name    string
		entry   string
		wantErr string
	}{
		{"unknown field", "    - src: services/api.yml\n      bogus: true\n", "field bogus not found"},
		{"typo field target", "    - src: services/api.yml\n      target: services/out.yml\n", "field target not found"},
		{"duplicate key", "    - src: services/a.yml\n      src: services/b.yml\n", "duplicate key"},
		{"bool scalar", "    - true\n", "service fragment must be a path string or {src, dest} mapping"},
		{"int scalar", "    - 123\n", "service fragment must be a path string or {src, dest} mapping"},
		{"non-string src", "    - src: 123\n", "src must be a string"},
		{"non-string dest", "    - src: services/a.yml\n      dest: [a]\n", "dest must be a string"},
		{"sequence entry", "    - [services/a.yml]\n", "service fragment must be a path string or {src, dest} mapping"},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseManifest([]byte(base + tc.entry)); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}

func TestLoadSiblingRegistryAndTemplates(t *testing.T) {
	regDir := filepath.Join("..", "..", "..", "registry")
	if _, err := os.Stat(filepath.Join(regDir, "registry.yml")); err != nil {
		t.Skip("no sibling registry checkout")
	}
	err := filepath.WalkDir(regDir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || d.Name() != ManifestName {
			return err
		}
		if _, err := LoadDir(filepath.Dir(path)); err != nil {
			t.Errorf("%s: %v", path, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestLoadDirEnforcesCLIConstraintUpperBound(t *testing.T) {
	dir := t.TempDir()
	manifest := `schema: 1
name: bounded-plug
type: ci
description: Bounded plugin
cli: ">=0.20.0 <0.21.0"
`
	if err := os.WriteFile(filepath.Join(dir, ManifestName), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	oldVer := config.CLIVersion
	t.Cleanup(func() { config.CLIVersion = oldVer })

	config.CLIVersion = "0.20.5"
	if _, err := LoadDir(dir); err != nil {
		t.Fatalf("0.20.5 should satisfy >=0.20.0 <0.21.0: %v", err)
	}

	config.CLIVersion = "0.21.0"
	if _, err := LoadDir(dir); err == nil || !strings.Contains(err.Error(), ">=0.20.0 <0.21.0") {
		t.Fatalf("0.21.0 must be rejected by >=0.20.0 <0.21.0, got %v", err)
	}
}

func TestValidateSafeRelPathAndIsExcludedGitVariants(t *testing.T) {
	alwaysRejected := []string{
		".git/config",
		".GIT/hooks/pre-commit",
		".Git/config",
		".git./hooks/x",
		".git /hooks/x",
		".git::$INDEX_ALLOCATION/hooks/pre-commit",
		"nested/.GIT/hooks/post-merge",
		"git~1/hooks/pre-commit",
		".git~1/config",
		"gi7d4f~1/hooks/pre-commit",
		"GI0A1B~2/config",
		"github~1/workflows/pwn.yml",
		".GitHub/workflows/pwn.yml",
		".github./workflows/pwn.yml",
		".github::$INDEX_ALLOCATION/workflows/x.yml",
	}
	svcPlugin := &Plugin{Manifest: Manifest{Name: "svc", Type: TypeService}}
	ciPlugin := &Plugin{Manifest: Manifest{Name: "ci", Type: TypeCI}}

	for _, rel := range alwaysRejected {
		if err := ValidateSafeRelPath("path", rel, false, false); err == nil {
			t.Errorf("ValidateSafeRelPath(%q, allowGH=false) succeeded, want error", rel)
		}
		if err := ValidateSafeRelPath("path", rel, true, false); err == nil {
			t.Errorf("ValidateSafeRelPath(%q, allowGH=true) succeeded, want error", rel)
		}
		if !svcPlugin.IsExcluded(rel) {
			t.Errorf("svcPlugin.IsExcluded(%q) = false, want true", rel)
		}
		if !ciPlugin.IsExcluded(rel) {
			t.Errorf("ciPlugin.IsExcluded(%q) = false, want true", rel)
		}
	}

	// Colons (NTFS Alternate Data Streams) are rejected in any portable path segment.
	for _, adsPath := range []string{"foo:bar", "sub/file.txt::$DATA", "dir:stream/a.yml"} {
		if err := ValidateSafeRelPath("path", adsPath, true, false); err == nil {
			t.Errorf("ValidateSafeRelPath(%q) succeeded, want colon/ADS error", adsPath)
		}
	}

	// Canonical .github/workflows/ci.yml is rejected unless allowDotGitHub is true.
	const ghWorkflow = ".github/workflows/ci.yml"
	if err := ValidateSafeRelPath("path", ghWorkflow, false, false); err == nil {
		t.Fatalf("ValidateSafeRelPath(%q, allowGH=false) succeeded, want error", ghWorkflow)
	}
	if err := ValidateSafeRelPath("path", ghWorkflow, true, false); err != nil {
		t.Fatalf("ValidateSafeRelPath(%q, allowGH=true) failed: %v", ghWorkflow, err)
	}
	if !svcPlugin.IsExcluded(ghWorkflow) {
		t.Fatalf("svcPlugin.IsExcluded(%q) = false, want true", ghWorkflow)
	}
	if ciPlugin.IsExcluded(ghWorkflow) {
		t.Fatalf("ciPlugin.IsExcluded(%q) = true, want false", ghWorkflow)
	}

	// Benign git-prefixed filenames like .gitignore and github-actions remain allowed.
	for _, okPath := range []string{".gitignore", "github-actions/README.md"} {
		if err := ValidateSafeRelPath("path", okPath, false, false); err != nil {
			t.Errorf("ValidateSafeRelPath(%q) failed: %v", okPath, err)
		}
		if svcPlugin.IsExcluded(okPath) {
			t.Errorf("svcPlugin.IsExcluded(%q) = true, want false", okPath)
		}
	}
}
