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
