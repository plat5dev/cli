// Package blueprint is the pure, side-effect-free project composition engine
// shared by `plat5 init` and `plat5 add`. It renders plugin templates, merges
// YAML fragments, regenerates identity/audit routes, validates plat5.yml and
// plat5.local.yml in memory, and returns a Plan of file operations to apply.
package blueprint

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"text/template"

	"github.com/plat5dev/cli/internal/config"
	"github.com/plat5dev/cli/internal/plat5yml"
	"github.com/plat5dev/cli/internal/plugin"
	"github.com/plat5dev/cli/internal/routegen"
	"github.com/plat5dev/cli/internal/schema"
	"gopkg.in/yaml.v3"
)

// DefaultOperatorYML is the baseline operator.yml written when the operator module is enabled.
const DefaultOperatorYML = `# Operator gateway config (https://github.com/plat5dev/operator/blob/master/docs/reference/config.md).
control_plane:
  url: http://control-plane:5003

services:
  identity:
    url: http://identity:3000
  audit:
    url: http://audit:3002
  operator-audit:
    url: http://operator-audit:5005

authorizer:
  mode: disabled
`

// Spec describes a project to build or extend.
type Spec struct {
	ProjectID       string
	SecretBrand     string
	NoAuth          bool
	NoObservability bool
	NoOperator      bool
	NoOperatorAuth  bool
	Versions        map[string]string
	Sources         map[string]string
	// SelectedRefs records original CLI references by slot for reproducing the command.
	SelectedRefs map[string][]string
}

// ExistingProject holds the current files of an existing project for Day-2 `plat5 add`.
type ExistingProject struct {
	Dir                string
	Plat5YML           []byte
	LocalYML           []byte
	OperatorYML        []byte
	AppComposeYML      []byte
	InfraComposeYML    []byte
	EnvExample         []byte
	EnvLocal           []byte
	Gitignore          []byte
	ServiceFiles       map[string][]byte // e.g. "services/api.yml" -> bytes
	PermissionSep      string
	RouteExcludes      []string
	HasOperator        bool
	HasCustomerConsole bool
}

// LoadExisting reads an existing project directory into an ExistingProject snapshot.
func LoadExisting(dir string) (*ExistingProject, error) {
	readOpt := func(rel string) []byte {
		b, err := os.ReadFile(filepath.Join(dir, rel))
		if err != nil {
			return nil
		}
		return b
	}
	ep := &ExistingProject{
		Dir:             dir,
		Plat5YML:        readOpt("plat5.yml"),
		LocalYML:        readOpt(config.FileName),
		OperatorYML:     readOpt("operator.yml"),
		AppComposeYML:   readOpt("docker-compose.yml"),
		InfraComposeYML: readOpt("docker-compose.infra.yml"),
		EnvExample:      readOpt(".env.example"),
		EnvLocal:        readOpt(config.DefaultEnvFile),
		Gitignore:       readOpt(".gitignore"),
		ServiceFiles:    map[string][]byte{},
		PermissionSep:   config.DefaultPermissionSeparator,
	}
	if len(ep.Plat5YML) == 0 {
		return nil, fmt.Errorf("%s: no plat5.yml found", dir)
	}
	var top map[string]any
	if err := yaml.Unmarshal(ep.Plat5YML, &top); err != nil {
		return nil, fmt.Errorf("plat5.yml: %w", err)
	}
	if listed, err := plat5yml.ServiceFiles(top, "plat5.yml"); err == nil {
		for _, rel := range listed {
			if data := readOpt(rel); data != nil {
				ep.ServiceFiles[filepath.ToSlash(filepath.Clean(rel))] = data
			}
		}
	}
	if len(ep.LocalYML) > 0 {
		f, err := config.Parse(ep.LocalYML)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", config.FileName, err)
		}
		if f.Routes.PermissionSeparator != "" {
			ep.PermissionSep = f.Routes.PermissionSeparator
		}
		ep.RouteExcludes = append([]string(nil), f.Routes.Exclude...)
		if op, ok := f.Modules[config.ModuleOperator]; !ok || op {
			ep.HasOperator = true
		}
		if f.App.Web != "" {
			ep.HasCustomerConsole = true
		}
	}
	return ep, nil
}

// OpKind describes what a FileOp does.
type OpKind string

const (
	OpCreate OpKind = "create"
	OpUpdate OpKind = "update"
)

// FileOp is one file write planned by Build.
type FileOp struct {
	Kind    OpKind
	Path    string // project-relative slash path
	Data    []byte
	Mode    os.FileMode
	Summary string
}

// Plan is the validated output of Build.
type Plan struct {
	Ops          []FileOp
	Next         []string
	Warnings     []string
	ReproduceCmd string
}

// FormatDryRun renders a human-readable summary of the plan.
func (p *Plan) FormatDryRun() string {
	var b strings.Builder
	for _, op := range p.Ops {
		sym := "+"
		if op.Kind == OpUpdate {
			sym = "~"
		}
		if op.Summary != "" {
			fmt.Fprintf(&b, "  %s %-36s (%s)\n", sym, op.Path, op.Summary)
		} else {
			fmt.Fprintf(&b, "  %s %s\n", sym, op.Path)
		}
	}
	for _, w := range p.Warnings {
		fmt.Fprintf(&b, "  ! %s\n", w)
	}
	return b.String()
}

// Apply writes every FileOp in the plan under dir.
func (p *Plan) Apply(dir string, force bool) ([]string, error) {
	absRoot, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	for _, op := range p.Ops {
		if _, err := validateRelPath(op.Path, false); err != nil {
			return nil, fmt.Errorf("plan path %q: %w", op.Path, err)
		}
		target := filepath.Join(absRoot, filepath.FromSlash(op.Path))
		if !isWithinDir(absRoot, target) {
			return nil, fmt.Errorf("plan path %q escapes project directory", op.Path)
		}
		if !force && op.Kind == OpCreate {
			if _, err := os.Stat(target); err == nil {
				return nil, fmt.Errorf("%s already exists (--force to overwrite)", op.Path)
			}
		}
	}
	var written []string
	for _, op := range p.Ops {
		target := filepath.Join(absRoot, filepath.FromSlash(op.Path))
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return written, err
		}
		mode := op.Mode
		if mode == 0 {
			mode = 0o644
		}
		if err := os.WriteFile(target, op.Data, mode); err != nil {
			return written, err
		}
		written = append(written, op.Path)
	}
	return written, nil
}

// Build executes the deterministic composition pipeline in memory and validates
// the resulting plat5.yml and plat5.local.yml before returning a Plan.
func Build(spec Spec, plugins []*plugin.Plugin, existing *ExistingProject) (*Plan, error) {
	isAdd := existing != nil
	if spec.ProjectID == "" {
		spec.ProjectID = "my-app"
	}
	if spec.SecretBrand == "" {
		spec.SecretBrand = config.DefaultSecretBrand
	}

	// Determine active operator, consoles, and permission separator.
	hasOperator := !spec.NoOperator
	if isAdd {
		hasOperator = existing.HasOperator
	}
	hasCustomerConsole := isAdd && existing.HasCustomerConsole
	for _, p := range plugins {
		if p.Slot == plugin.SlotCustomerConsole {
			hasCustomerConsole = true
		}
	}
	permSep := config.DefaultPermissionSeparator
	if isAdd && existing.PermissionSep != "" {
		permSep = existing.PermissionSep
	}
	for _, p := range plugins {
		if p.Slot == plugin.SlotAuthorizer && p.Manifest.Capabilities.PermissionSeparator != "" {
			sep, err := resolveAuthorizerSeparator(p)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", p.Manifest.Name, err)
			}
			if sep != "" {
				permSep = sep
			}
		}
	}

	// Check conflicts, operator, and authorizer requirements early.
	if err := checkPluginCompatibility(plugins, hasOperator, existing); err != nil {
		return nil, err
	}

	// Sort plugins into deterministic stage order.
	ordered := orderPlugins(plugins)

	// Build Selected map and Services list for template context.
	selected := map[string]string{}
	var serviceNames []string
	if isAdd {
		if existingSvcs, err := parseNonCoreServices(existing.ServiceFiles); err == nil {
			for name := range existingSvcs {
				serviceNames = append(serviceNames, name)
			}
			sort.Strings(serviceNames)
		}
	}
	for _, p := range ordered {
		if p.Slot == plugin.SlotService {
			if !contains(serviceNames, p.ServiceName) {
				serviceNames = append(serviceNames, p.ServiceName)
			}
		} else if p.Slot != plugin.SlotCI && p.Slot != plugin.SlotDeploy {
			selected[p.Slot] = p.Manifest.Name
		}
	}

	// Working state for root files.
	var (
		plat5Bytes        []byte
		localBytes        []byte
		operatorBytes     []byte
		appComposeBytes   []byte
		infraComposeBytes []byte
		envExampleBytes   []byte
		envLocalBytes     []byte
		gitignoreBytes    []byte
		serviceFiles      = map[string][]byte{}
		appIncludes       []string
		infraIncludes     []string
		envEntries        []plugin.EnvEntry
		gitignoreLines    []string
		extraFiles        = map[string]FileOp{}
		nextHints         []string
		warnings          []string
		customerWeb       string
		operatorWeb       string
		operatorConsoleC  string
	)

	if isAdd {
		plat5Bytes = append([]byte(nil), existing.Plat5YML...)
		localBytes = append([]byte(nil), existing.LocalYML...)
		operatorBytes = append([]byte(nil), existing.OperatorYML...)
		appComposeBytes = append([]byte(nil), existing.AppComposeYML...)
		infraComposeBytes = append([]byte(nil), existing.InfraComposeYML...)
		envExampleBytes = append([]byte(nil), existing.EnvExample...)
		envLocalBytes = append([]byte(nil), existing.EnvLocal...)
		gitignoreBytes = append([]byte(nil), existing.Gitignore...)
		for k, v := range existing.ServiceFiles {
			serviceFiles[k] = append([]byte(nil), v...)
		}
	} else {
		renderedDefault, err := renderString("plat5.yml", DefaultPlat5YML, &TemplateContext{
			ProjectID:           spec.ProjectID,
			SecretBrand:         spec.SecretBrand,
			PermissionSeparator: permSep,
		})
		if err != nil {
			return nil, fmt.Errorf("default plat5.yml: %w", err)
		}
		plat5Bytes = []byte(renderedDefault)
		localBytes = baseLocalYML(spec, hasOperator)
		if hasOperator {
			operatorBytes = []byte(DefaultOperatorYML)
		}
	}

	// Check if switching authorizer on an existing project (warn about manual app code updates).
	if isAdd {
		for _, p := range ordered {
			if p.Slot == plugin.SlotAuthorizer && p.Manifest.Capabilities.AuthorizerStyle != "rbac" {
				warnings = append(warnings, fmt.Sprintf("switching authorizer to %s on an existing project: review existing services/*.yml and app code permissions", p.Manifest.Name))
			}
		}
	}

	// Snapshot existing route-generation inputs on Day-2 add so we only regenerate
	// services/identity.yml and services/audit.yml when their inputs actually change.
	var (
		beforeKinds         []routegen.Kind
		beforeExternalAuthz bool
		beforeHasRoles      bool
		beforePermSep       string
		beforeClaimed       []string
	)
	if isAdd {
		beforePermSep = existing.PermissionSep
		beforeExternalAuthz = routegen.HasExternalAuthorizer(existing.Plat5YML)
		beforeHasRoles = routegen.HasRoles(existing.Plat5YML)
		if bk, err := routegen.ReadKinds(existing.Plat5YML); err == nil {
			beforeKinds = bk
			if beforeSvcs, err := parseNonCoreServices(existing.ServiceFiles); err == nil {
				beforeClaimed = routegen.ClaimedRoutesFromServices(bk, beforeSvcs)
				sort.Strings(beforeClaimed)
			}
		}
	}

	// Track secret prompt values across all plugins so we can verify no secret
	// leaks into any non-.env.local output file.
	type secretEntry struct {
		plugin string
		value  string
	}
	var allSecrets []secretEntry

	// Split ordered plugins into Phase 1 (integrations that configure plat5.yml and
	// local infra) and Phase 2 (starter templates and CI/deploy ops that adapt to the
	// finalized plat5.yml kinds tree and authorizer mode).
	var phase1, phase2 []*plugin.Plugin
	for _, p := range ordered {
		if isIntegrationSlot(p.Slot) {
			phase1 = append(phase1, p)
		} else {
			phase2 = append(phase2, p)
		}
	}

	var (
		assembledKinds                []KindInfo
		kindNames                     []string
		rootKind                      KindInfo
		hasAuthorizer                 = false
		managesRoles                  = true
		addedAuthorizerWantsRolesProp = false
	)
	refreshPlat5Meta := func() {
		assembledKinds, kindNames, rootKind = buildKindInfos(plat5Bytes)
		hasAuthorizer, managesRoles = authzFlagsFromPlat5(plat5Bytes)
	}
	refreshPlat5Meta()

	applyPlugin := func(p *plugin.Plugin) error {
		ctx := templateContext(spec, p, permSep, selected, serviceNames, hasOperator, hasCustomerConsole, assembledKinds, kindNames, rootKind, hasAuthorizer, managesRoles)

		// Resolve prompt defaults.
		resolvedPrompts, err := resolvePrompts(p, ctx)
		if err != nil {
			return fmt.Errorf("%s: %w", p.Manifest.Name, err)
		}
		ctx.Prompt = resolvedPrompts
		for _, pr := range p.Manifest.Prompts {
			if pr.Type == "secret" {
				if v := resolvedPrompts[pr.Key]; len(v) >= 4 {
					allSecrets = append(allSecrets, secretEntry{plugin: p.Manifest.Name, value: v})
				}
			}
		}

		// 1. Copy/render plugin files into target. Reuse the customer slot's default
		// target only when the exact same plugin fills both customer and operator slots
		// so they share one compose service; otherwise scope by slot to avoid collisions.
		rawTarget := p.TargetDir()
		reuseExistingCustomerTarget := false
		if (p.Slot == plugin.SlotOperatorAuthorizer && selected[plugin.SlotAuthorizer] == p.Manifest.Name) ||
			(p.Slot == plugin.SlotOperatorIdP && selected[plugin.SlotIdP] == p.Manifest.Name) {
			rawTarget = p.Manifest.DefaultTarget()
		} else if isAdd && existingSharesCustomerSlot(existing, p, ctx) {
			rawTarget = p.Manifest.DefaultTarget()
			reuseExistingCustomerTarget = true
		}
		targetDir := ""
		if rawTarget != "" {
			targetDir, err = renderString(p.Manifest.Name+":target", rawTarget, ctx)
			if err != nil {
				return err
			}
			targetDir, err = validateRelPath(targetDir, true)
			if err != nil {
				return fmt.Errorf("%s: invalid target %q: %w", p.Manifest.Name, rawTarget, err)
			}
		}
		if targetDir != "" && !reuseExistingCustomerTarget {
			if err := collectPluginFiles(p, targetDir, ctx, extraFiles); err != nil {
				return fmt.Errorf("%s: %w", p.Manifest.Name, err)
			}
		}

		// 2. Apply fragments.plat5 (unless plugin is in operator-only slot).
		if len(p.Manifest.Fragments.Plat5) > 0 && p.Slot != plugin.SlotOperatorAuthorizer && p.Slot != plugin.SlotOperatorIdP {
			rendered, err := renderAny(p.Manifest.Name+":fragments.plat5", p.Manifest.Fragments.Plat5, ctx)
			if err != nil {
				return err
			}
			if patch, ok := rendered.(map[string]any); ok {
				if p.Slot == plugin.SlotAuthorizer {
					if authzPatch, ok := patch["authorizer"].(map[string]any); ok {
						if rp, ok := authzPatch["roles_property"].(string); ok && strings.TrimSpace(rp) != "" {
							addedAuthorizerWantsRolesProp = true
						}
					}
				}
				plat5Bytes, err = MergeYAMLNode(plat5Bytes, patch)
				if err != nil {
					return fmt.Errorf("%s: merge plat5.yml: %w", p.Manifest.Name, err)
				}
			}
		}

		// 3. Apply fragments.operator (when operator is enabled).
		if hasOperator && len(p.Manifest.Fragments.Operator) > 0 && p.Slot != plugin.SlotAuthorizer {
			rendered, err := renderAny(p.Manifest.Name+":fragments.operator", p.Manifest.Fragments.Operator, ctx)
			if err != nil {
				return err
			}
			if patch, ok := rendered.(map[string]any); ok {
				if len(operatorBytes) == 0 {
					operatorBytes = []byte(DefaultOperatorYML)
				}
				operatorBytes, err = MergeYAMLNode(operatorBytes, patch)
				if err != nil {
					return fmt.Errorf("%s: merge operator.yml: %w", p.Manifest.Name, err)
				}
			}
		}
		// Special case: if an authorizer plugin fills operator-authorizer AND has no operator fragment,
		// derive operator.yml's authorizer block from fragments.local.authorizer (or legacy fragments.plat5.authorizer).
		if hasOperator && p.Slot == plugin.SlotOperatorAuthorizer && len(p.Manifest.Fragments.Operator) == 0 {
			rawAuthz, ok := p.Manifest.Fragments.Local["authorizer"]
			if !ok {
				rawAuthz, ok = p.Manifest.Fragments.Plat5["authorizer"]
			}
			if ok {
				rendered, err := renderAny(p.Manifest.Name+":operator.authorizer", rawAuthz, ctx)
				if err != nil {
					return err
				}
				if authzMap, ok := rendered.(map[string]any); ok {
					opAuthz := map[string]any{"mode": "authzen"}
					for _, k := range []string{"url", "timeout", "token_env"} {
						if v, ok := authzMap[k]; ok {
							opAuthz[k] = v
						}
					}
					if _, hasTokenEnv := opAuthz["token_env"]; !hasTokenEnv {
						if rawTok, ok := authzMap["token"].(string); ok {
							if envName := extractSingleEnvVar(rawTok); envName != "" {
								opAuthz["token_env"] = envName
							}
						}
					}
					if len(operatorBytes) == 0 {
						operatorBytes = []byte(DefaultOperatorYML)
					}
					operatorBytes, err = MergeYAMLNode(operatorBytes, map[string]any{"authorizer": opAuthz})
					if err != nil {
						return err
					}
				}
			}
		}

		// 4. Apply fragments.local (with operator-idp slot remapping idp → operator.idp
		// and operator-authorizer omitting customer-plane authorizer: and routes: wiring).
		if len(p.Manifest.Fragments.Local) > 0 {
			rendered, err := renderAny(p.Manifest.Name+":fragments.local", p.Manifest.Fragments.Local, ctx)
			if err != nil {
				return err
			}
			if patch, ok := rendered.(map[string]any); ok {
				if p.Slot == plugin.SlotOperatorIdP {
					patch = remapLocalIdPToOperator(patch)
				}
				if p.Slot == plugin.SlotOperatorAuthorizer {
					patch = omitMapKey(omitMapKey(patch, "authorizer"), "routes")
				}
				if len(patch) > 0 {
					// Ensure secret prompt values are never written into plat5.local.yml.
					if err := assertNoSecrets(p, resolvedPrompts, patch); err != nil {
						return err
					}
					localBytes, err = MergeYAMLNode(localBytes, patch)
					if err != nil {
						return fmt.Errorf("%s: merge plat5.local.yml: %w", p.Manifest.Name, err)
					}
				}
			}
		}

		// 5. Render and register service files (fragments.services).
		for _, sf := range p.Manifest.Fragments.Services {
			cleanSrc, err := validateRelPath(sf.Src, false)
			if err != nil {
				return fmt.Errorf("%s: invalid service src %q: %w", p.Manifest.Name, sf.Src, err)
			}
			srcPath := filepath.Join(p.Dir, filepath.FromSlash(cleanSrc))
			raw, err := os.ReadFile(srcPath)
			if err != nil {
				return fmt.Errorf("%s: read service file %s: %w", p.Manifest.Name, sf.Src, err)
			}
			destRendered, err := renderString(p.Manifest.Name+":services.dest", sf.Dest, ctx)
			if err != nil {
				return err
			}
			destRel, err := validateRelPath(destRendered, false)
			if err != nil {
				return fmt.Errorf("%s: invalid service dest %q: %w", p.Manifest.Name, sf.Dest, err)
			}
			if p.IsRendered(sf.Src) {
				rendered, err := renderString(p.Manifest.Name+":"+sf.Src, string(raw), ctx)
				if err != nil {
					return err
				}
				raw = []byte(rendered)
			}
			if _, exists := serviceFiles[destRel]; exists {
				return fmt.Errorf("%s: service file %s already exists (use --as <name> for a unique service name)", p.Manifest.Name, destRel)
			}
			serviceFiles[destRel] = raw
		}

		// 6. Track compose includes (infra vs app).
		if p.Manifest.Fragments.InfraCompose != "" {
			inc := joinRel(targetDir, p.Manifest.Fragments.InfraCompose)
			infraIncludes = append(infraIncludes, inc)
		}
		if p.Manifest.Fragments.Compose != "" {
			inc := joinRel(targetDir, p.Manifest.Fragments.Compose)
			appIncludes = append(appIncludes, inc)
		}
		if p.Slot == plugin.SlotCustomerConsole && p.Manifest.App.Web != "" {
			customerWeb = strings.TrimRight(p.Manifest.App.Web, "/")
		}
		if p.Slot == plugin.SlotOperatorConsole && p.Manifest.App.Web != "" {
			operatorWeb = strings.TrimRight(p.Manifest.App.Web, "/")
			if p.Manifest.Fragments.Compose != "" {
				operatorConsoleC = joinRel(targetDir, p.Manifest.Fragments.Compose)
			}
		}

		// 7. Collect env entries, gitignore lines, and next hints.
		for _, e := range p.Manifest.Fragments.Env {
			name, err := renderString(p.Manifest.Name+":env.name", e.Name, ctx)
			if err != nil {
				return err
			}
			name = strings.TrimSpace(name)
			if name == "" {
				continue
			}
			if !plugin.IsValidEnvName(name) {
				return fmt.Errorf("%s: fragments.env: invalid env name %q", p.Manifest.Name, name)
			}
			val, err := renderString(p.Manifest.Name+":env."+name, e.Value, ctx)
			if err != nil {
				return err
			}
			// Omit optional templated env entries whose prompt resolved to empty.
			if strings.Contains(e.Value, "[[") && strings.TrimSpace(val) == "" {
				continue
			}
			if e.Secret && len(val) >= 4 {
				allSecrets = append(allSecrets, secretEntry{plugin: p.Manifest.Name, value: val})
			}
			envEntries = append(envEntries, plugin.EnvEntry{
				Name:    name,
				Value:   val,
				Secret:  e.Secret,
				Comment: e.Comment,
			})
		}
		gitignoreLines = append(gitignoreLines, p.Manifest.Fragments.Gitignore...)
		for _, n := range p.Manifest.Next {
			rendered, err := renderString(p.Manifest.Name+":next", n, ctx)
			if err != nil {
				return err
			}
			nextHints = append(nextHints, rendered)
		}
		return nil
	}

	// Phase 1: Integrations (authorizer, idp, operator-idp, operator-authorizer, observability).
	for _, p := range phase1 {
		if err := applyPlugin(p); err != nil {
			return nil, err
		}
	}

	// Reconcile fields incompatible with an external authorizer:
	// - When an external authorizer with authorizer.roles_property (e.g. Cerbos)
	//   is added to a project that has no roles: (e.g. switching from Topaz),
	//   seed default roles and creator_role so plat5.yml stays valid.
	// - authorizer without roles: strip kinds.<k>.bind_creator and authorizer.roles_property.
	// - authorizer with roles: strip roles.<r>.permissions and custom_roles
	//   so the external PDP is the single source of truth for role→action rules.
	if routegen.HasExternalAuthorizer(plat5Bytes) {
		if !routegen.HasRoles(plat5Bytes) && addedAuthorizerWantsRolesProp {
			var err error
			plat5Bytes, err = seedDefaultAuthorizerRoles(plat5Bytes)
			if err != nil {
				return nil, fmt.Errorf("seed default roles for authorizer: %w", err)
			}
			warnings = append(warnings, "seeded default roles (admin, member, developer, viewer) and creator_role: admin in plat5.yml for authorizer with roles_property; review roles and policies")
		}
		if routegen.HasRoles(plat5Bytes) {
			var top struct {
				Roles       map[string]map[string]any `yaml:"roles"`
				CustomRoles any                       `yaml:"custom_roles"`
			}
			if yaml.Unmarshal(plat5Bytes, &top) == nil {
				patch := map[string]any{}
				rolePatch := map[string]any{}
				for rName, rm := range top.Roles {
					if _, has := rm["permissions"]; has {
						rolePatch[rName] = map[string]any{"permissions": nil}
					}
				}
				if len(rolePatch) > 0 {
					patch["roles"] = rolePatch
				}
				if top.CustomRoles != nil {
					patch["custom_roles"] = nil
				}
				if len(patch) > 0 {
					var err error
					plat5Bytes, err = MergeYAMLNode(plat5Bytes, patch)
					if err != nil {
						return nil, fmt.Errorf("strip authorizer-incompatible RBAC fields: %w", err)
					}
				}
			}
		} else {
			var top struct {
				Kinds      map[string]map[string]any `yaml:"kinds"`
				Authorizer map[string]any            `yaml:"authorizer"`
			}
			if yaml.Unmarshal(plat5Bytes, &top) == nil {
				patch := map[string]any{}
				kindPatch := map[string]any{}
				for kName, km := range top.Kinds {
					if _, has := km["bind_creator"]; has {
						kindPatch[kName] = map[string]any{"bind_creator": nil}
					}
				}
				if len(kindPatch) > 0 {
					patch["kinds"] = kindPatch
				}
				if _, has := top.Authorizer["roles_property"]; has {
					patch["authorizer"] = map[string]any{"roles_property": nil}
				}
				if len(patch) > 0 {
					var err error
					plat5Bytes, err = MergeYAMLNode(plat5Bytes, patch)
					if err != nil {
						return nil, fmt.Errorf("strip authorizer-incompatible fields: %w", err)
					}
				}
			}
		}
	}

	// Refresh Kinds & authz flags from the finalized plat5.yml before rendering templates.
	refreshPlat5Meta()

	// Phase 2: Templates & Ops (service, customer-console, operator-console, ci, deploy).
	for _, p := range phase2 {
		if err := applyPlugin(p); err != nil {
			return nil, err
		}
	}

	// Stage 4d: Run routegen.Generate for identity & audit using assembled kinds + claimed routes.
	// On Day-2 add, preserve existing services/identity.yml and services/audit.yml untouched
	// unless kinds, external-authorizer/roles settings, permission_separator, or claimed routes changed.
	kinds, err := routegen.ReadKinds(plat5Bytes)
	if err != nil {
		return nil, fmt.Errorf("plat5.yml kinds: %w", err)
	}
	parsedServices, err := parseNonCoreServices(serviceFiles)
	if err != nil {
		return nil, err
	}
	claimed := routegen.ClaimedRoutesFromServices(kinds, parsedServices)
	sort.Strings(claimed)
	afterExternalAuthz := routegen.HasExternalAuthorizer(plat5Bytes)
	afterHasRoles := routegen.HasRoles(plat5Bytes)

	regenNeeded := !isAdd ||
		len(serviceFiles["services/identity.yml"]) == 0 ||
		len(serviceFiles["services/audit.yml"]) == 0 ||
		!reflect.DeepEqual(beforeKinds, kinds) ||
		beforeExternalAuthz != afterExternalAuthz ||
		beforeHasRoles != afterHasRoles ||
		beforePermSep != permSep ||
		!reflect.DeepEqual(beforeClaimed, claimed)

	if regenNeeded {
		excludes := append([]string(nil), claimed...)
		if isAdd && len(existing.RouteExcludes) > 0 {
			excludes = append(excludes, existing.RouteExcludes...)
		}
		idFile, auditFile := routegen.Generate(kinds, routegen.Options{
			PermissionSeparator: permSep,
			Exclude:             excludes,
			ExternalAuthorizer:  afterExternalAuthz,
			HasRoles:            afterHasRoles,
		})
		for _, gen := range []routegen.File{idFile, auditFile} {
			rel := "services/" + gen.Service + ".yml"
			var kept map[string]any
			if isAdd {
				if prevBytes := existing.ServiceFiles[rel]; len(prevBytes) > 0 {
					kept, err = routegen.KeepFromBytes(prevBytes, gen.Service)
					if err != nil {
						return nil, fmt.Errorf("keep %s: %w", rel, err)
					}
				}
			}
			rendered, err := routegen.Render(gen, kept)
			if err != nil {
				return nil, fmt.Errorf("render %s: %w", rel, err)
			}
			serviceFiles[rel] = rendered
		}
	}

	// Ensure plat5.yml lists every service file in deterministic order.
	svcPaths := make([]string, 0, len(serviceFiles))
	for rel := range serviceFiles {
		svcPaths = append(svcPaths, rel)
	}
	sort.Slice(svcPaths, func(i, j int) bool {
		// identity first, audit second, rest alphabetically.
		ri, rj := serviceOrderRank(svcPaths[i]), serviceOrderRank(svcPaths[j])
		if ri != rj {
			return ri < rj
		}
		return svcPaths[i] < svcPaths[j]
	})
	plat5Bytes, err = AppendYAMLSequence(plat5Bytes, "services", svcPaths)
	if err != nil {
		return nil, fmt.Errorf("update plat5.yml services: %w", err)
	}

	// Wire compose includes and console settings into plat5.local.yml.
	localPatch := map[string]any{}
	if len(infraIncludes) > 0 {
		infraComposeBytes, err = AppendYAMLSequence(infraComposeBytes, "include", infraIncludes)
		if err != nil {
			return nil, fmt.Errorf("docker-compose.infra.yml: %w", err)
		}
		localPatch["infra"] = map[string]any{"compose": "./docker-compose.infra.yml"}
	}
	if len(appIncludes) > 0 {
		appComposeBytes, err = AppendYAMLSequence(appComposeBytes, "include", appIncludes)
		if err != nil {
			return nil, fmt.Errorf("docker-compose.yml: %w", err)
		}
		appMap := map[string]any{"compose": "./docker-compose.yml"}
		if customerWeb != "" {
			appMap["web"] = customerWeb
		}
		localPatch["app"] = appMap
	}
	if hasOperator {
		opMap := map[string]any{"config": "./operator.yml"}
		if spec.NoOperatorAuth {
			opMap["auth"] = false
		}
		if operatorConsoleC != "" {
			opMap["console"] = map[string]any{
				"compose": "./" + operatorConsoleC,
				"web":     operatorWeb,
			}
		}
		localPatch["operator"] = opMap
	}
	if permSep != config.DefaultPermissionSeparator {
		localPatch["routes"] = map[string]any{"permission_separator": permSep}
	} else if isAdd && beforePermSep != permSep {
		localPatch["routes"] = map[string]any{"permission_separator": nil}
	}
	if len(localPatch) > 0 {
		localBytes, err = MergeYAMLNode(localBytes, localPatch)
		if err != nil {
			return nil, fmt.Errorf("plat5.local.yml: %w", err)
		}
	}

	// Stage 5: In-memory validation of plat5.yml + all services/*.yml, plat5.local.yml,
	// and global secret hygiene across every non-.env.local output file!
	if err := validateAssembledPlat5(plat5Bytes, serviceFiles); err != nil {
		return nil, err
	}
	parsedLocal, err := config.Parse(localBytes)
	if err != nil {
		return nil, fmt.Errorf("assembled plat5.local.yml invalid: %w", err)
	}
	if !spec.NoAuth && !spec.NoOperatorAuth && (len(parsedLocal.Versions) > 0 || len(parsedLocal.Source) > 0) {
		envMap := buildInMemoryEnv(envLocalBytes, envEntries)
		if _, err := config.ResolveWithEnv(parsedLocal, filepath.Join("/project", config.FileName), config.Overrides{}, envMap); err != nil {
			return nil, fmt.Errorf("assembled plat5.local.yml invalid: %w", err)
		}
	}
	if len(allSecrets) > 0 {
		checkBytes := func(rel string, data []byte) error {
			if len(data) == 0 {
				return nil
			}
			s := string(data)
			for _, sec := range allSecrets {
				if strings.Contains(s, sec.value) {
					return fmt.Errorf("%s: secret prompt value must not be written into %s (use fragments.env and ${VAR})", sec.plugin, rel)
				}
			}
			return nil
		}
		for rel, data := range map[string][]byte{
			"plat5.yml":                plat5Bytes,
			config.FileName:            localBytes,
			"operator.yml":             operatorBytes,
			"docker-compose.yml":       appComposeBytes,
			"docker-compose.infra.yml": infraComposeBytes,
		} {
			if err := checkBytes(rel, data); err != nil {
				return nil, err
			}
		}
		for rel, data := range serviceFiles {
			if err := checkBytes(rel, data); err != nil {
				return nil, err
			}
		}
		for rel, op := range extraFiles {
			if err := checkBytes(rel, op.Data); err != nil {
				return nil, err
			}
		}
	}

	// Build final Plan ops.
	plan := &Plan{
		Next:         uniqStrings(nextHints),
		Warnings:     uniqStrings(warnings),
		ReproduceCmd: formatReproduceCmd(spec),
	}
	addRootOp := func(rel string, data, prev []byte, existed bool, mode os.FileMode, summary string) {
		if len(data) == 0 {
			return
		}
		if existed && bytes.Equal(data, prev) {
			return
		}
		kind := OpCreate
		if existed {
			kind = OpUpdate
		}
		plan.Ops = append(plan.Ops, FileOp{Kind: kind, Path: rel, Data: data, Mode: mode, Summary: summary})
	}

	var prevPlat5, prevLocal, prevOp, prevInfra, prevApp, prevEnvEx, prevEnvLoc, prevGI []byte
	if isAdd {
		prevPlat5 = existing.Plat5YML
		prevLocal = existing.LocalYML
		prevOp = existing.OperatorYML
		prevInfra = existing.InfraComposeYML
		prevApp = existing.AppComposeYML
		prevEnvEx = existing.EnvExample
		prevEnvLoc = existing.EnvLocal
		prevGI = existing.Gitignore
	}

	addRootOp("plat5.yml", plat5Bytes, prevPlat5, isAdd && len(existing.Plat5YML) > 0, 0o644, "deployment config")
	for _, rel := range svcPaths {
		var prevSvc []byte
		existed := false
		if isAdd {
			prevSvc, existed = existing.ServiceFiles[rel]
		}
		addRootOp(rel, serviceFiles[rel], prevSvc, existed, 0o644, "service routes")
	}
	addRootOp(config.FileName, localBytes, prevLocal, isAdd && len(existing.LocalYML) > 0, 0o644, "local stack config")
	if hasOperator && len(operatorBytes) > 0 {
		addRootOp("operator.yml", operatorBytes, prevOp, isAdd && len(existing.OperatorYML) > 0, 0o644, "operator gateway config")
	}
	if len(infraComposeBytes) > 0 {
		addRootOp("docker-compose.infra.yml", infraComposeBytes, prevInfra, isAdd && len(existing.InfraComposeYML) > 0, 0o644, "project infra compose")
	}
	if len(appComposeBytes) > 0 {
		addRootOp("docker-compose.yml", appComposeBytes, prevApp, isAdd && len(existing.AppComposeYML) > 0, 0o644, "project apps compose")
	}

	// Plugin files (sorted deterministically).
	extraPaths := make([]string, 0, len(extraFiles))
	for rel := range extraFiles {
		extraPaths = append(extraPaths, rel)
	}
	sort.Strings(extraPaths)
	for _, rel := range extraPaths {
		plan.Ops = append(plan.Ops, extraFiles[rel])
	}

	// Hygiene: .env.example, .env.local (0600), .gitignore.
	if len(envEntries) > 0 {
		gitignoreLines = append(gitignoreLines, config.DefaultEnvFile)
		exData := mergeEnvFile(envExampleBytes, envEntries, false)
		locData := mergeEnvFile(envLocalBytes, envEntries, true)
		addRootOp(".env.example", exData, prevEnvEx, isAdd && len(existing.EnvExample) > 0, 0o644, "env template")
		addRootOp(config.DefaultEnvFile, locData, prevEnvLoc, isAdd && len(existing.EnvLocal) > 0, 0o600, "local secrets (0600)")
	}
	if len(gitignoreLines) > 0 {
		giData := appendLines(gitignoreBytes, gitignoreLines)
		addRootOp(".gitignore", giData, prevGI, isAdd && len(existing.Gitignore) > 0, 0o644, "git ignore rules")
	}

	return plan, nil
}

func validateAssembledPlat5(plat5Bytes []byte, serviceFiles map[string][]byte) error {
	var top map[string]any
	if err := yaml.Unmarshal(plat5Bytes, &top); err != nil {
		return fmt.Errorf("assembled plat5.yml: %w", err)
	}
	svcs := map[string]any{}
	for rel, raw := range serviceFiles {
		var m map[string]any
		if err := yaml.Unmarshal(raw, &m); err != nil {
			return fmt.Errorf("assembled %s: %w", rel, err)
		}
		if len(m) != 1 {
			return fmt.Errorf("assembled %s: must hold exactly one service", rel)
		}
		for name, body := range m {
			if _, dup := svcs[name]; dup {
				return fmt.Errorf("duplicate service %q across service files", name)
			}
			svcs[name] = body
		}
	}
	top["services"] = svcs
	errs, err := schema.ValidateConfig(top)
	if err != nil {
		return err
	}
	if len(errs) > 0 {
		msgs := make([]string, len(errs))
		for i, e := range errs {
			msgs[i] = e.Error()
		}
		return fmt.Errorf("assembled plat5.yml failed schema validation:\n  %s", strings.Join(msgs, "\n  "))
	}
	return nil
}

func baseLocalYML(spec Spec, hasOperator bool) []byte {
	var b strings.Builder
	fmt.Fprintf(&b, "# How plat5 start runs this project on your machine.\n")
	fmt.Fprintf(&b, "project_id: %s\n", spec.ProjectID)
	fmt.Fprintf(&b, "cli: \">=%s\"\n", config.SchemaVersion)
	if len(spec.Versions) > 0 {
		b.WriteString("versions:\n")
		for _, k := range config.Sources {
			if v := spec.Versions[k]; v != "" {
				fmt.Fprintf(&b, "  %s: %s\n", k, v)
			}
		}
	}
	if len(spec.Sources) > 0 {
		b.WriteString("source:\n")
		for _, k := range config.Sources {
			if v := spec.Sources[k]; v != "" {
				fmt.Fprintf(&b, "  %s: %q\n", k, v)
			}
		}
	}
	b.WriteString("modules:\n")
	fmt.Fprintf(&b, "  auth: %t\n", !spec.NoAuth)
	fmt.Fprintf(&b, "  operator: %t\n", hasOperator)
	obsMode := config.ObservabilityLocal
	if spec.NoObservability {
		obsMode = config.ObservabilityOff
	}
	fmt.Fprintf(&b, "observability:\n  mode: %s\n", obsMode)
	return []byte(b.String())
}

func checkPluginCompatibility(plugins []*plugin.Plugin, hasOperator bool, existing *ExistingProject) error {
	singleSlot := map[string]string{}
	byID := map[string]*plugin.Plugin{}
	var authorizerPlugin *plugin.Plugin
	for _, p := range plugins {
		byID[p.Manifest.Name] = p
		if p.Manifest.Requires.Operator && !hasOperator {
			return fmt.Errorf("%s requires the operator module to be enabled", p.Manifest.Name)
		}
		if p.Slot != plugin.SlotService && p.Slot != plugin.SlotCI && p.Slot != plugin.SlotDeploy {
			if prev, exists := singleSlot[p.Slot]; exists {
				return fmt.Errorf("slot %s cannot have both %s and %s", p.Slot, prev, p.Manifest.Name)
			}
			singleSlot[p.Slot] = p.Manifest.Name
		}
		if p.Slot == plugin.SlotAuthorizer {
			authorizerPlugin = p
		}
	}
	existingHasAuthorizer := false
	if existing != nil && len(existing.Plat5YML) > 0 {
		var top map[string]any
		if err := yaml.Unmarshal(existing.Plat5YML, &top); err == nil {
			if authz, ok := top["authorizer"]; ok && authz != nil {
				existingHasAuthorizer = true
			}
		}
	}
	for _, p := range plugins {
		req := strings.TrimSpace(p.Manifest.Requires.Authorizer)
		reqStyle := strings.TrimSpace(p.Manifest.Requires.AuthorizerStyle)
		if req != "" {
			if existing == nil {
				got := singleSlot[plugin.SlotAuthorizer]
				if got == "" {
					got = "plat5-rbac"
				}
				if got != req {
					return fmt.Errorf("%s requires authorizer %q (pass --authorizer %s)", p.Manifest.Name, req, req)
				}
			} else if got := singleSlot[plugin.SlotAuthorizer]; got != "" {
				if got != req {
					return fmt.Errorf("%s requires authorizer %q (got %q)", p.Manifest.Name, req, got)
				}
			} else if req != "plat5-rbac" && !existingHasAuthorizer {
				return fmt.Errorf("%s requires authorizer %q (run plat5 add %s first)", p.Manifest.Name, req, req)
			} else if req == "plat5-rbac" && existingHasAuthorizer {
				return fmt.Errorf("%s requires authorizer %q, but project uses an external authorizer", p.Manifest.Name, req)
			}
		}
		if reqStyle != "" && reqStyle != "any" {
			if existing == nil {
				gotStyle := "rbac"
				if authorizerPlugin != nil {
					gotStyle = strings.TrimSpace(authorizerPlugin.Manifest.Capabilities.AuthorizerStyle)
				}
				if gotStyle != reqStyle {
					return fmt.Errorf("%s requires authorizer style %q (got %q)", p.Manifest.Name, reqStyle, gotStyle)
				}
			} else if authorizerPlugin != nil {
				gotStyle := strings.TrimSpace(authorizerPlugin.Manifest.Capabilities.AuthorizerStyle)
				if gotStyle != reqStyle {
					return fmt.Errorf("%s requires authorizer style %q (got %q)", p.Manifest.Name, reqStyle, gotStyle)
				}
			} else if !existingHasAuthorizer && reqStyle != "rbac" {
				return fmt.Errorf("%s requires authorizer style %q (project uses built-in rbac)", p.Manifest.Name, reqStyle)
			} else if existingHasAuthorizer && reqStyle == "rbac" {
				return fmt.Errorf("%s requires authorizer style %q, but project uses an external authorizer", p.Manifest.Name, reqStyle)
			}
		}
		for _, c := range p.Manifest.Conflicts {
			if c.ID != "" {
				if _, hit := byID[c.ID]; hit {
					return fmt.Errorf("%s conflicts with %s", p.Manifest.Name, c.ID)
				}
			}
			if c.Type != "" {
				for _, other := range plugins {
					if other == p {
						continue
					}
					if other.Manifest.Type == c.Type && (c.AuthorizerStyle == "" || other.Manifest.Capabilities.AuthorizerStyle == c.AuthorizerStyle) {
						return fmt.Errorf("%s conflicts with %s", p.Manifest.Name, other.Manifest.Name)
					}
				}
			}
		}
	}
	return nil
}

// seedDefaultAuthorizerRoles seeds role definitions (without permissions) and creator_role: admin
// for a project switching from an authorizer without roles to one that declares
// authorizer.roles_property (such as Cerbos).
func seedDefaultAuthorizerRoles(plat5Bytes []byte) ([]byte, error) {
	infos, allKinds, _ := buildKindInfos(plat5Bytes)
	if len(allKinds) == 0 {
		return nil, fmt.Errorf("plat5.yml has no kinds to bind roles at")
	}
	var rootKinds []string
	for _, inf := range infos {
		if inf.IsRoot {
			rootKinds = append(rootKinds, inf.Name)
		}
	}
	if len(rootKinds) == 0 {
		rootKinds = allKinds[:1]
	}
	allAny := make([]any, len(allKinds))
	for i, k := range allKinds {
		allAny[i] = k
	}
	rootAny := make([]any, len(rootKinds))
	for i, k := range rootKinds {
		rootAny[i] = k
	}
	patch := map[string]any{
		"roles": map[string]any{
			"admin": map[string]any{
				"bindable_at": allAny,
			},
			"member": map[string]any{
				"bindable_at": rootAny,
			},
			"developer": map[string]any{
				"includes":    []any{"member"},
				"bindable_at": allAny,
			},
			"viewer": map[string]any{
				"includes":    []any{"member"},
				"bindable_at": allAny,
			},
		},
		"creator_role": "admin",
	}
	return MergeYAMLNode(plat5Bytes, patch)
}

// extractSingleEnvVar extracts VAR from a "${VAR}" reference, or "" otherwise.
func extractSingleEnvVar(raw string) string {
	s := strings.TrimSpace(raw)
	if !strings.HasPrefix(s, "${") || !strings.HasSuffix(s, "}") {
		return ""
	}
	inner := strings.TrimSpace(s[2 : len(s)-1])
	if !plugin.IsValidEnvName(inner) {
		return ""
	}
	return inner
}

func isIntegrationSlot(slot string) bool {
	switch slot {
	case plugin.SlotAuthorizer, plugin.SlotIdP, plugin.SlotOperatorIdP, plugin.SlotOperatorAuthorizer, plugin.SlotObservability:
		return true
	default:
		return false
	}
}

func orderPlugins(in []*plugin.Plugin) []*plugin.Plugin {
	rank := map[string]int{
		plugin.SlotAuthorizer:         1,
		plugin.SlotIdP:                2,
		plugin.SlotOperatorIdP:        3,
		plugin.SlotOperatorAuthorizer: 4,
		plugin.SlotObservability:      5,
		plugin.SlotService:            6,
		plugin.SlotCustomerConsole:    7,
		plugin.SlotOperatorConsole:    8,
		plugin.SlotCI:                 9,
		plugin.SlotDeploy:             10,
	}
	out := append([]*plugin.Plugin(nil), in...)
	sort.SliceStable(out, func(i, j int) bool {
		return rank[out[i].Slot] < rank[out[j].Slot]
	})
	return out
}

// TemplateContext is the typed context exposed to [[ ]] templates.
type TemplateContext struct {
	ProjectID           string
	ServiceName         string
	SecretBrand         string
	PermissionSeparator string
	Prompt              map[string]string
	Slot                string
	Selected            map[string]string
	Services            []string
	HasOperator         bool
	HasCustomerConsole  bool
	Kinds               []KindInfo
	KindNames           []string
	RootKind            KindInfo
	HasAuthorizer       bool
	ManagesRoles        bool
}

// Perm joins permission segments using the active PermissionSeparator.
func (c *TemplateContext) Perm(parts ...string) string {
	return strings.Join(parts, c.PermissionSeparator)
}

func templateContext(spec Spec, p *plugin.Plugin, permSep string, selected map[string]string, services []string, hasOperator, hasCustomerConsole bool, kinds []KindInfo, kindNames []string, rootKind KindInfo, hasAuthorizer, managesRoles bool) *TemplateContext {
	return &TemplateContext{
		ProjectID:           spec.ProjectID,
		ServiceName:         p.ServiceName,
		SecretBrand:         spec.SecretBrand,
		PermissionSeparator: permSep,
		Prompt:              map[string]string{},
		Slot:                p.Slot,
		Selected:            selected,
		Services:            services,
		HasOperator:         hasOperator,
		HasCustomerConsole:  hasCustomerConsole,
		Kinds:               kinds,
		KindNames:           kindNames,
		RootKind:            rootKind,
		HasAuthorizer:       hasAuthorizer,
		ManagesRoles:        managesRoles,
	}
}

func resolvePrompts(p *plugin.Plugin, ctx *TemplateContext) (map[string]string, error) {
	out := map[string]string{}
	ctx.Prompt = out
	for _, pr := range p.Manifest.Prompts {
		if !plugin.EvalWhen(pr.When, out) {
			out[pr.Key] = ""
			continue
		}
		val := strings.TrimSpace(p.Prompts[pr.Key])
		if val == "" && pr.Default != "" {
			rendered, err := renderString(p.Manifest.Name+":prompt."+pr.Key, pr.Default, ctx)
			if err != nil {
				return nil, err
			}
			val = rendered
		}
		if val == "" && pr.IsRequired() {
			return nil, fmt.Errorf("missing required prompt %s.%s (%s); pass --set %s.%s=<value>", p.Manifest.Name, pr.Key, pr.Title, p.Manifest.Name, pr.Key)
		}
		if err := plugin.ValidatePromptValue(pr.Validate, val); err != nil {
			return nil, fmt.Errorf("prompt %s.%s: %w", p.Manifest.Name, pr.Key, err)
		}
		out[pr.Key] = val
	}
	return out, nil
}

// existingSharesCustomerSlot reports whether an existing project already has
// the same plugin installed in the corresponding customer-plane slot (authorizer
// for operator-authorizer, idp for operator-idp), so Day-2 `plat5 add` reuses
// the customer slot's target directory and compose service instead of creating a
// colliding operator-authorizer/ or operator-idp/ container.
func existingSharesCustomerSlot(existing *ExistingProject, p *plugin.Plugin, ctx *TemplateContext) bool {
	if existing == nil {
		return false
	}
	if p.Slot != plugin.SlotOperatorAuthorizer && p.Slot != plugin.SlotOperatorIdP {
		return false
	}
	rawDef := p.Manifest.DefaultTarget()
	if rawDef == "" {
		return false
	}
	defTarget, err := renderString(p.Manifest.Name+":default_target", rawDef, ctx)
	if err != nil {
		return false
	}
	defTarget, err = validateRelPath(defTarget, true)
	if err != nil {
		return false
	}

	compFile := p.Manifest.Fragments.InfraCompose
	if compFile == "" {
		compFile = p.Manifest.Fragments.Compose
	}
	if compFile == "" {
		return false
	}
	custComposeRel := joinRel(defTarget, compFile)

	pluginSvcs := map[string]bool{}
	if p.Dir != "" {
		if raw, err := os.ReadFile(filepath.Join(p.Dir, filepath.FromSlash(compFile))); err == nil {
			if p.IsRendered(compFile) {
				if rendered, rerr := renderString(p.Manifest.Name+":"+compFile, string(raw), ctx); rerr == nil {
					raw = []byte(rendered)
				}
			}
			pluginSvcs = composeServiceNames(raw)
		}
	}

	if existing.Dir != "" {
		custComposePath := filepath.Join(existing.Dir, filepath.FromSlash(custComposeRel))
		if data, err := os.ReadFile(custComposePath); err == nil {
			existingSvcs := composeServiceNames(data)
			if len(pluginSvcs) > 0 && len(existingSvcs) > 0 {
				for svc := range pluginSvcs {
					if existingSvcs[svc] {
						return true
					}
				}
				return false
			}
			if existingSvcs[p.Manifest.Name] {
				return true
			}
		}
	}

	if yamlSequenceContainsPath(existing.InfraComposeYML, "include", custComposeRel) ||
		yamlSequenceContainsPath(existing.AppComposeYML, "include", custComposeRel) {
		if host := existingCustomerSlotHost(existing.LocalYML, p.Slot); host != "" {
			if host == p.Manifest.Name || pluginSvcs[host] {
				return true
			}
		}
	}
	return false
}

func composeServiceNames(data []byte) map[string]bool {
	var doc struct {
		Services map[string]any `yaml:"services"`
	}
	if err := yaml.Unmarshal(data, &doc); err != nil || len(doc.Services) == 0 {
		return nil
	}
	out := make(map[string]bool, len(doc.Services))
	for name := range doc.Services {
		out[name] = true
	}
	return out
}

func yamlSequenceContainsPath(data []byte, key, want string) bool {
	if len(data) == 0 {
		return false
	}
	var top map[string]any
	if err := yaml.Unmarshal(data, &top); err != nil {
		return false
	}
	raw, ok := top[key].([]any)
	if !ok {
		return false
	}
	want = filepath.ToSlash(filepath.Clean(want))
	for _, item := range raw {
		if s, ok := item.(string); ok {
			if filepath.ToSlash(filepath.Clean(s)) == want {
				return true
			}
		}
	}
	return false
}

func existingCustomerSlotHost(localYML []byte, opSlot string) string {
	if len(localYML) == 0 {
		return ""
	}
	var f config.File
	if err := yaml.Unmarshal(localYML, &f); err != nil {
		return ""
	}
	var rawURL string
	switch opSlot {
	case plugin.SlotOperatorAuthorizer:
		rawURL = f.Authorizer.URL
	case plugin.SlotOperatorIdP:
		rawURL = f.IdP.JWKSURI
		if rawURL == "" {
			rawURL = f.IdP.Issuer
		}
	}
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return ""
	}
	return u.Hostname()
}

func collectPluginFiles(p *plugin.Plugin, targetDir string, ctx *TemplateContext, dst map[string]FileOp) error {
	return filepath.WalkDir(p.Dir, func(src string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(p.Dir, src)
		if err != nil || rel == "." {
			return err
		}
		if p.IsExcluded(rel) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() || !d.Type().IsRegular() {
			return nil
		}
		data, err := os.ReadFile(src)
		if err != nil {
			return err
		}
		if p.IsRendered(rel) {
			rendered, err := renderString(p.Manifest.Name+":"+rel, string(data), ctx)
			if err != nil {
				return err
			}
			data = []byte(rendered)
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		outPath := joinRel(targetDir, rel)
		if prev, collision := dst[outPath]; collision {
			if bytes.Equal(prev.Data, data) {
				return nil
			}
			return fmt.Errorf("file collision at %s", outPath)
		}
		dst[outPath] = FileOp{
			Kind:    OpCreate,
			Path:    outPath,
			Data:    data,
			Mode:    info.Mode().Perm(),
			Summary: "from " + p.Manifest.Name,
		}
		return nil
	})
}

func remapLocalIdPToOperator(patch map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range patch {
		if k == "modules" || k == "idp" {
			continue
		}
		out[k] = v
	}
	if rawIdP, ok := patch["idp"].(map[string]any); ok {
		opIdP := map[string]any{}
		for _, k := range []string{"issuer", "jwks_uri", "audiences", "client_id"} {
			if v, ok := rawIdP[k]; ok {
				opIdP[k] = v
			}
		}
		if sc, ok := rawIdP["subject_claim"]; ok {
			opIdP["operator_id_claim"] = sc
		}
		opBlock, _ := out["operator"].(map[string]any)
		if opBlock == nil {
			opBlock = map[string]any{}
		}
		opBlock["idp"] = opIdP
		out["operator"] = opBlock
	}
	return out
}

func assertNoSecrets(p *plugin.Plugin, promptVals map[string]string, patch map[string]any) error {
	var secrets []string
	for _, pr := range p.Manifest.Prompts {
		if pr.Type == "secret" {
			if v := promptVals[pr.Key]; len(v) >= 4 {
				secrets = append(secrets, v)
			}
		}
	}
	if len(secrets) == 0 {
		return nil
	}
	raw, _ := yaml.Marshal(patch)
	s := string(raw)
	for _, sec := range secrets {
		if strings.Contains(s, sec) {
			return fmt.Errorf("%s: secret prompt value must not be written into plat5.local.yml (use fragments.env and ${VAR})", p.Manifest.Name)
		}
	}
	return nil
}

func renderString(name, src string, ctx *TemplateContext) (string, error) {
	if !strings.Contains(src, "[[") {
		return src, nil
	}
	funcs := template.FuncMap{
		"lower":      strings.ToLower,
		"upper":      strings.ToUpper,
		"trimSuffix": strings.TrimSuffix,
		"trimPrefix": strings.TrimPrefix,
		"join":       strings.Join,
		"perm":       ctx.Perm,
		"base64":     func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) },
	}
	t, err := template.New(name).Delims("[[", "]]").Funcs(funcs).Option("missingkey=zero").Parse(src)
	if err != nil {
		return "", fmt.Errorf("template %s: %w", name, err)
	}
	var buf bytes.Buffer
	if err := t.Execute(&buf, ctx); err != nil {
		return "", fmt.Errorf("template %s: %w", name, err)
	}
	return buf.String(), nil
}

func renderAny(name string, v any, ctx *TemplateContext) (any, error) {
	switch t := v.(type) {
	case string:
		return renderString(name, t, ctx)
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, val := range t {
			rk, err := renderString(name+".key", k, ctx)
			if err != nil {
				return nil, err
			}
			// A templated map key that evaluates to empty string (e.g. optional
			// header or conditional field like `[[if .Prompt.token]]token_env[[end]]`)
			// is omitted cleanly.
			if strings.Contains(k, "[[") && strings.TrimSpace(rk) == "" {
				continue
			}
			rv, err := renderAny(name+"."+rk, val, ctx)
			if err != nil {
				return nil, err
			}
			out[rk] = rv
		}
		return out, nil
	case []any:
		out := make([]any, len(t))
		for i, item := range t {
			rv, err := renderAny(name, item, ctx)
			if err != nil {
				return nil, err
			}
			out[i] = rv
		}
		return out, nil
	default:
		return v, nil
	}
}

func mergeEnvFile(existing []byte, entries []plugin.EnvEntry, includeValues bool) []byte {
	var b strings.Builder
	have := map[string]bool{}
	if len(existing) > 0 {
		text := string(existing)
		b.WriteString(text)
		if !strings.HasSuffix(text, "\n") {
			b.WriteByte('\n')
		}
		for _, line := range strings.Split(text, "\n") {
			line = strings.TrimSpace(line)
			if k, _, ok := strings.Cut(line, "="); ok {
				have[strings.TrimSpace(strings.TrimPrefix(k, "export "))] = true
			}
		}
	}
	for _, e := range entries {
		if have[e.Name] {
			continue
		}
		have[e.Name] = true
		if e.Comment != "" {
			fmt.Fprintf(&b, "# %s\n", e.Comment)
		}
		if includeValues {
			fmt.Fprintf(&b, "%s=%s\n", e.Name, e.Value)
		} else if !e.Secret && e.Value != "" {
			fmt.Fprintf(&b, "%s=%s\n", e.Name, e.Value)
		} else {
			fmt.Fprintf(&b, "%s=\n", e.Name)
		}
	}
	return []byte(b.String())
}

func appendLines(existing []byte, lines []string) []byte {
	var b strings.Builder
	have := map[string]bool{}
	if len(existing) > 0 {
		text := string(existing)
		b.WriteString(text)
		if !strings.HasSuffix(text, "\n") {
			b.WriteByte('\n')
		}
		for _, l := range strings.Split(text, "\n") {
			have[strings.TrimSpace(l)] = true
		}
	}
	for _, l := range lines {
		l = strings.TrimSpace(l)
		if l == "" || have[l] {
			continue
		}
		have[l] = true
		b.WriteString(l + "\n")
	}
	return []byte(b.String())
}

func joinRel(base, rel string) string {
	rel = filepath.ToSlash(filepath.Clean(rel))
	if base == "" || base == "." {
		return rel
	}
	return filepath.ToSlash(filepath.Clean(base + "/" + rel))
}

func validateRelPath(raw string, allowDot bool) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", fmt.Errorf("path must not be empty")
	}
	if filepath.IsAbs(raw) || strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "\\") {
		return "", fmt.Errorf("path must be relative")
	}
	clean := filepath.ToSlash(filepath.Clean(filepath.FromSlash(raw)))
	if clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("path escapes root directory")
	}
	if clean == "." && !allowDot {
		return "", fmt.Errorf("path must name a file or subdirectory")
	}
	return clean, nil
}

func isWithinDir(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func resolveAuthorizerSeparator(p *plugin.Plugin) (string, error) {
	raw := strings.TrimSpace(p.Manifest.Capabilities.PermissionSeparator)
	if raw == "" {
		return "", nil
	}
	if strings.Contains(raw, "[[") {
		prompts := map[string]string{}
		for _, pr := range p.Manifest.Prompts {
			v := strings.TrimSpace(p.Prompts[pr.Key])
			if v == "" && pr.Default != "" && !strings.Contains(pr.Default, "[[") {
				v = strings.TrimSpace(pr.Default)
			}
			prompts[pr.Key] = v
		}
		rendered, err := renderString(p.Manifest.Name+":capabilities.permission_separator", raw, &TemplateContext{Prompt: prompts})
		if err != nil {
			return "", err
		}
		raw = strings.TrimSpace(rendered)
	}
	if raw == "" {
		return "", nil
	}
	if err := config.ValidatePermissionSeparator(raw); err != nil {
		return "", err
	}
	return raw, nil
}

func parseNonCoreServices(serviceFiles map[string][]byte) (map[string]any, error) {
	parsed := map[string]any{}
	for rel, raw := range serviceFiles {
		var m map[string]any
		if err := yaml.Unmarshal(raw, &m); err != nil {
			return nil, fmt.Errorf("%s: %w", rel, err)
		}
		for svcName, body := range m {
			if svcName != routegen.Identity && svcName != routegen.Audit {
				if _, dup := parsed[svcName]; dup {
					return nil, fmt.Errorf("duplicate service %q (in %s)", svcName, rel)
				}
				parsed[svcName] = body
			}
		}
	}
	return parsed, nil
}

func omitMapKey(in map[string]any, drop string) map[string]any {
	out := make(map[string]any, len(in))
	for k, v := range in {
		if k != drop {
			out[k] = v
		}
	}
	return out
}

func buildInMemoryEnv(existing []byte, entries []plugin.EnvEntry) map[string]string {
	out := map[string]string{}
	for _, line := range strings.Split(string(existing), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if len(v) >= 2 && ((v[0] == '"' && v[len(v)-1] == '"') || (v[0] == '\'' && v[len(v)-1] == '\'')) {
			v = v[1 : len(v)-1]
		}
		if k != "" {
			out[k] = v
		}
	}
	for _, e := range entries {
		if _, exists := out[e.Name]; !exists {
			out[e.Name] = e.Value
		}
	}
	return out
}

func serviceOrderRank(rel string) int {
	switch rel {
	case "services/identity.yml":
		return 0
	case "services/audit.yml":
		return 1
	default:
		return 2
	}
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func uniqStrings(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

func formatReproduceCmd(spec Spec) string {
	parts := []string{"plat5", "init", spec.ProjectID}
	slotFlags := []struct{ slot, flag string }{
		{plugin.SlotIdP, "--idp"},
		{plugin.SlotAuthorizer, "--authorizer"},
		{plugin.SlotService, "--service"},
		{plugin.SlotCustomerConsole, "--customer-console"},
		{plugin.SlotOperatorConsole, "--operator-console"},
		{plugin.SlotOperatorIdP, "--operator-idp"},
		{plugin.SlotOperatorAuthorizer, "--operator-authorizer"},
		{plugin.SlotObservability, "--observability"},
		{plugin.SlotCI, "--ci"},
		{plugin.SlotDeploy, "--deploy"},
	}
	hasSlot := func(slot string) bool {
		return len(spec.SelectedRefs[slot]) > 0
	}
	for _, sf := range slotFlags {
		if spec.NoOperator && (sf.slot == plugin.SlotOperatorConsole || sf.slot == plugin.SlotOperatorIdP || sf.slot == plugin.SlotOperatorAuthorizer) {
			continue
		}
		for _, ref := range spec.SelectedRefs[sf.slot] {
			if ref != "" {
				parts = append(parts, sf.flag, ref)
			}
		}
	}
	if spec.NoAuth && !hasSlot(plugin.SlotIdP) {
		parts = append(parts, "--idp", "none")
	}
	if spec.NoOperator {
		parts = append(parts, "--operator", "none")
	} else if spec.NoOperatorAuth && !hasSlot(plugin.SlotOperatorIdP) {
		parts = append(parts, "--operator-idp", "none")
	}
	if spec.NoObservability && !hasSlot(plugin.SlotObservability) {
		parts = append(parts, "--observability", "none")
	}
	return strings.Join(parts, " ")
}
