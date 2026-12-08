package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/plat5dev/cli/internal/registry"
)

func TestValidateRegistrySampleAssembliesSibling(t *testing.T) {
	root := filepath.Join("..", "..", "..")
	regDir := filepath.Join(root, "registry")
	if _, err := os.Stat(filepath.Join(regDir, registry.IndexFileName)); err != nil {
		t.Skip("no sibling registry checkout")
	}

	// 1. Offline validation with empty sourcesDir (no sibling templates repo):
	// must validate all inline plugins + operator-idp + operator-authorizer + Day-2 4-kind switch-back
	// without making any network calls.
	emptySources := t.TempDir()
	problems, err := registry.ValidateDirWithSources(regDir, emptySources)
	if err != nil {
		t.Fatalf("ValidateDirWithSources(empty): %v", err)
	}
	if len(problems) > 0 {
		t.Fatalf("ValidateDirWithSources(empty) problems:\n%s", strings.Join(problems, "\n"))
	}
	inlineCount, inlineProblems := validateRegistrySampleAssemblies(regDir, emptySources)
	if len(inlineProblems) > 0 {
		t.Fatalf("validateRegistrySampleAssemblies(empty) problems:\n%s", strings.Join(inlineProblems, "\n"))
	}
	// Expect at least: 14 inline + 5 operator-idp + 4 operator-authorizer + 1 day-2 4-kind switch-back = 24.
	if inlineCount < 24 {
		t.Fatalf("inlineCount = %d, want >= 24 (including operator slots & 4-kind switch-back)", inlineCount)
	}

	// 2. Offline validation with sibling sourcesDir (../templates present):
	// must additionally assemble all external templates and validate standalone examples offline.
	if _, err := os.Stat(filepath.Join(root, "templates")); err == nil {
		fullProblems, err := registry.ValidateDirWithSources(regDir, root)
		if err != nil {
			t.Fatalf("ValidateDirWithSources(root): %v", err)
		}
		if len(fullProblems) > 0 {
			t.Fatalf("ValidateDirWithSources(root) problems:\n%s", strings.Join(fullProblems, "\n"))
		}
		fullCount, asmProblems := validateRegistrySampleAssemblies(regDir, root)
		if len(asmProblems) > 0 {
			t.Fatalf("validateRegistrySampleAssemblies(root) problems:\n%s", strings.Join(asmProblems, "\n"))
		}
		if fullCount <= inlineCount {
			t.Fatalf("expected sibling templates to increase assembly count: full=%d inline=%d", fullCount, inlineCount)
		}
	}
}

func TestValidateRegistryCatchesFourKindCapAndBrokenOperatorSlot(t *testing.T) {
	dir := t.TempDir()
	regYML := `schema: 1
name: synthetic
description: Synthetic registry for negative validation tests
entries:
  - id: plat5-rbac
    type: authorizer
    description: Broken RBAC capped at 3 kinds
    versions:
      - version: 1.0.0
        cli: ">=0.21.0"
        path: authorizer/plat5-rbac
  - id: bad-op-authz
    type: authorizer
    description: Authorizer leaking legacy url into operator.yml
    versions:
      - version: 1.0.0
        cli: ">=0.21.0"
        path: authorizer/bad-op-authz
  - id: bad-op-idp
    type: idp
    description: IdP with broken operator-idp fragment
    versions:
      - version: 1.0.0
        cli: ">=0.21.0"
        path: idp/bad-op-idp
  - id: custom-rbac
    type: authorizer
    description: Custom RBAC authorizer identified by capability rather than ID
    versions:
      - version: 1.0.0
        cli: ">=0.21.0"
        path: authorizer/custom-rbac
`
	if err := os.WriteFile(filepath.Join(dir, registry.IndexFileName), []byte(regYML), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Broken plat5-rbac capped at <= 3 kinds.
	rbacDir := filepath.Join(dir, "authorizer", "plat5-rbac")
	if err := os.MkdirAll(rbacDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cappedRBAC := `schema: 1
name: plat5-rbac
type: authorizer
description: Broken RBAC capped at 3 kinds
cli: ">=0.21.0"
capabilities:
  authorizer_style: rbac
fragments:
  plat5:
    authorizer: null
    permission_separator: null
    '[[if and (not .ManagesRoles) (le (len .KindNames) 3)]]roles[[end]]':
      admin:
        permissions: ["*"]
        bindable_at: '[[list .KindNames]]'
    '[[if and (not .ManagesRoles) (le (len .KindNames) 3)]]creator_role[[end]]': admin
  operator:
    authorizer:
      mode: disabled
`
	if err := os.WriteFile(filepath.Join(rbacDir, "plat5.plugin.yml"), []byte(cappedRBAC), 0o644); err != nil {
		t.Fatal(err)
	}

	// 2. Authorizer writing forbidden legacy authorizer.url into operator.yml.
	badAuthzDir := filepath.Join(dir, "authorizer", "bad-op-authz")
	if err := os.MkdirAll(badAuthzDir, 0o755); err != nil {
		t.Fatal(err)
	}
	badAuthz := `schema: 1
name: bad-op-authz
type: authorizer
description: Authorizer leaking legacy url into operator.yml
cli: ">=0.21.0"
fragments:
  plat5:
    roles: null
    creator_role: null
    custom_roles: null
    authorizer:
      mode: authzen
  operator:
    authorizer:
      mode: authzen
      url: http://legacy:9000
`
	if err := os.WriteFile(filepath.Join(badAuthzDir, "plat5.plugin.yml"), []byte(badAuthz), 0o644); err != nil {
		t.Fatal(err)
	}

	// 3. IdP whose operator-idp assembly emits an invalid idp.yml (missing issuer).
	badIdPDir := filepath.Join(dir, "idp", "bad-op-idp")
	if err := os.MkdirAll(badIdPDir, 0o755); err != nil {
		t.Fatal(err)
	}
	badIdP := `schema: 1
name: bad-op-idp
type: idp
description: IdP with broken operator-idp fragment
cli: ">=0.21.0"
render:
  - idp.yml
fragments:
  local:
    modules:
      auth: false
    idp_config: "./[[.TargetDir]]/idp.yml"
`
	if err := os.WriteFile(filepath.Join(badIdPDir, "plat5.plugin.yml"), []byte(badIdP), 0o644); err != nil {
		t.Fatal(err)
	}
	badIdPYML := `issuers:
  - name: bad
    issuer: '[[if eq .Slot "operator-idp"]]not-a-valid-url[[else]]https://idp.example.com[[end]]'
    jwks_uri: https://idp.example.com/.well-known/jwks.json
    audiences: [api]
`
	if err := os.WriteFile(filepath.Join(badIdPDir, "idp.yml"), []byte(badIdPYML), 0o644); err != nil {
		t.Fatal(err)
	}

	// 4. Custom RBAC authorizer with authorizer_style: rbac (and name != plat5-rbac)
	// must be validated as operator authorizer.mode: disabled without errors.
	customRBACDir := filepath.Join(dir, "authorizer", "custom-rbac")
	if err := os.MkdirAll(customRBACDir, 0o755); err != nil {
		t.Fatal(err)
	}
	customRBAC := `schema: 1
name: custom-rbac
type: authorizer
description: Custom RBAC authorizer
cli: ">=0.21.0"
capabilities:
  authorizer_style: rbac
fragments:
  plat5:
    authorizer: null
  operator:
    authorizer:
      mode: disabled
`
	if err := os.WriteFile(filepath.Join(customRBACDir, "plat5.plugin.yml"), []byte(customRBAC), 0o644); err != nil {
		t.Fatal(err)
	}

	_, problems := validateRegistrySampleAssemblies(dir, "")
	joined := strings.Join(problems, "\n")
	for _, want := range []string{
		"day-2 4-kind switch-back plat5-rbac",
		"sample assembly bad-op-authz (operator-authorizer)",
		"sample assembly bad-op-idp (operator-idp)",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("expected problem containing %q, got:\n%s", want, joined)
		}
	}
	if strings.Contains(joined, "custom-rbac") {
		t.Errorf("custom authorizer with authorizer_style: rbac should pass validation, got:\n%s", joined)
	}
}
