// Package blueprint is the pure, side-effect-free project composition engine
// shared by `plat5 init` and `plat5 add`. It renders plugin templates, merges
// YAML fragments, validates plat5.yml, idp.yml, and plat5.local.yml in memory
// using plat5/pkg/config, and returns a Plan of file operations to apply.
package blueprint

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/plat5dev/cli/internal/config"
	"github.com/plat5dev/cli/internal/fsutil"
	"github.com/plat5dev/cli/internal/plugin"
	plat5proj "github.com/plat5dev/plat5/pkg/config/project"
	"gopkg.in/yaml.v3"
)

// DefaultOperatorYML is the baseline portable operator.yml written when the
// operator module is enabled (core service and infra URLs live in env:
// CONTROL_PLANE_URL, IDENTITY_URL, PLAT5_AUDIT_URL, OPERATOR_AUDIT_URL,
// AUTHORIZER_URL, AUTHORIZER_TOKEN) (D-2).
const DefaultOperatorYML = `# Operator gateway config (https://github.com/plat5dev/operator/blob/master/docs/reference/config.md).
# Core service URLs (identity, audit, operator-audit) and authorizer connection
# settings are supplied via environment variables rather than hardcoded here.
services: {}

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
	NoTenancy       bool
	Versions        map[string]string
	Sources         map[string]string
	SelectedRefs    map[string][]string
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
	ServiceFiles       map[string][]byte
	PermissionSep      string
	HasOperator        bool
	HasCustomerConsole bool
}

// LoadExisting reads an existing project directory into an ExistingProject snapshot.
func LoadExisting(dir string) (*ExistingProject, error) {
	readOpt := func(rel string) []byte {
		p, err := fsutil.EnsureWithin(dir, filepath.FromSlash(rel))
		if err != nil {
			return nil
		}
		b, err := os.ReadFile(p)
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
	ep.PermissionSep = permissionSeparatorFromPlat5(ep.Plat5YML)
	if listed, err := plat5proj.ServiceFiles(top, "plat5.yml"); err == nil {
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
		if op, ok := f.Modules[config.ModuleOperator]; !ok || op {
			ep.HasOperator = true
		}
		if f.App.Web != "" {
			ep.HasCustomerConsole = true
		}
	}
	return ep, nil
}

// Build executes the deterministic composition pipeline in memory and validates
// the resulting plat5.yml, idp.yml, plat5.local.yml, and secret hygiene before
// returning a Plan.
func Build(spec Spec, plugins []*plugin.Plugin, existing *ExistingProject) (*Plan, error) {
	isAdd := existing != nil
	if spec.ProjectID == "" {
		spec.ProjectID = "my-app"
	}
	if spec.SecretBrand == "" {
		spec.SecretBrand = config.DefaultSecretBrand
	}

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
	beforePermSep := config.DefaultPermissionSeparator
	if isAdd && existing.PermissionSep != "" {
		permSep = existing.PermissionSep
		beforePermSep = existing.PermissionSep
	}
	customerAuthorizerAdded := false
	for _, p := range plugins {
		if p.Slot == plugin.SlotAuthorizer {
			customerAuthorizerAdded = true
			if p.Manifest.Capabilities.PermissionSeparator != "" {
				sep, err := resolveAuthorizerSeparator(p)
				if err != nil {
					return nil, fmt.Errorf("%s: %w", p.Manifest.Name, err)
				}
				if sep != "" {
					permSep = sep
				}
			}
		}
	}

	if err := checkPluginCompatibility(plugins, hasOperator, existing); err != nil {
		return nil, err
	}

	ordered := orderPlugins(plugins)

	selected := map[string]string{}
	var serviceNames []string
	if isAdd {
		if existingSvcs, err := parseServices(existing.ServiceFiles); err == nil {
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
		baseTmpl := DefaultPlat5YML
		if spec.NoTenancy {
			baseTmpl = DefaultUserFirstPlat5YML
		}
		renderedDefault, err := renderString("plat5.yml", baseTmpl, &TemplateContext{
			ProjectID:           spec.ProjectID,
			SecretBrand:         spec.SecretBrand,
			PermissionSeparator: permSep,
		})
		if err != nil {
			return nil, fmt.Errorf("default plat5.yml: %w", err)
		}
		plat5Bytes = []byte(renderedDefault)
		localBytes, err = baseLocalYML(spec, hasOperator)
		if err != nil {
			return nil, fmt.Errorf("default %s: %w", config.FileName, err)
		}
		if hasOperator {
			operatorBytes = []byte(DefaultOperatorYML)
		}
	}

	if isAdd {
		for _, p := range ordered {
			if p.Slot == plugin.SlotAuthorizer && p.Manifest.Capabilities.AuthorizerStyle != "rbac" {
				warnings = append(warnings, fmt.Sprintf("switching authorizer to %s on an existing project: review existing services/*.yml and app code permissions", p.Manifest.Name))
			}
		}
	}

	type secretEntry struct {
		plugin string
		value  string
	}
	var allSecrets []secretEntry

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
		resolvedPrompts, err := resolvePrompts(p, ctx)
		if err != nil {
			return fmt.Errorf("%s: %w", p.Manifest.Name, err)
		}
		sentinel := secretPromptSentinel(p.Manifest.Name)
		maskedPrompts, hasSecretPrompt := maskSecretPrompts(p, resolvedPrompts, sentinel)
		// Mask non-empty type: secret prompt values with a truthy sentinel across
		// all non-secret rendering (target, render:, fragments.plat5/operator/local/
		// services, non-secret fragments.env, and next:) so [[if .Prompt.<secret>]]
		// truthiness checks work while raw secret bytes are only exposed to
		// fragments.env entries explicitly marked secret: true.
		ctx.Prompt = maskedPrompts
		secretCtx := *ctx
		secretCtx.Prompt = resolvedPrompts

		if hasSecretPrompt {
			allSecrets = append(allSecrets, secretEntry{plugin: p.Manifest.Name, value: sentinel})
		}
		for _, pr := range p.Manifest.Prompts {
			if pr.Type == "secret" {
				if v := resolvedPrompts[pr.Key]; len(v) >= 4 {
					allSecrets = append(allSecrets, secretEntry{plugin: p.Manifest.Name, value: v})
				}
			}
		}

		// 1. Copy/render plugin files into target.
		hasCompose := p.Manifest.Fragments.InfraCompose != "" || p.Manifest.Fragments.Compose != ""
		rawTarget := p.TargetDir()
		reuseExistingCustomerTarget := false
		if hasCompose && ((p.Slot == plugin.SlotOperatorAuthorizer && selected[plugin.SlotAuthorizer] == p.Manifest.Name) ||
			(p.Slot == plugin.SlotOperatorIdP && selected[plugin.SlotIdP] == p.Manifest.Name)) {
			rawTarget = p.Manifest.DefaultTarget()
		} else if hasCompose && isAdd && existingSharesCustomerSlot(existing, p, ctx) {
			rawTarget = p.Manifest.DefaultTarget()
			reuseExistingCustomerTarget = true
		}
		targetDir := ""
		if rawTarget != "" {
			targetDir, err = renderString(p.Manifest.Name+":target", rawTarget, ctx)
			if err != nil {
				return err
			}
			if err := plugin.ValidateSafeRelPath("target", targetDir, plugin.AllowsDotGitHub(p.Manifest.Type), true); err != nil {
				return fmt.Errorf("%s: invalid target %q: %w", p.Manifest.Name, rawTarget, err)
			}
			targetDir, err = validateRelPath(targetDir, true)
			if err != nil {
				return fmt.Errorf("%s: invalid target %q: %w", p.Manifest.Name, rawTarget, err)
			}
		}
		ctx.TargetDir = targetDir
		secretCtx.TargetDir = targetDir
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
		if hasOperator && p.Slot == plugin.SlotOperatorAuthorizer && len(p.Manifest.Fragments.Operator) == 0 {
			if len(operatorBytes) == 0 {
				operatorBytes = []byte(DefaultOperatorYML)
			}
			operatorBytes, err = MergeYAMLNode(operatorBytes, map[string]any{
				"authorizer": map[string]any{"mode": "authzen"},
			})
			if err != nil {
				return err
			}
		}

		// 4. Apply fragments.local.
		if len(p.Manifest.Fragments.Local) > 0 {
			rendered, err := renderAny(p.Manifest.Name+":fragments.local", p.Manifest.Fragments.Local, ctx)
			if err != nil {
				return err
			}
			if patch, ok := rendered.(map[string]any); ok {
				if p.Slot == plugin.SlotOperatorIdP {
					patch = remapLocalIdPToOperator(patch)
				}
				if len(patch) > 0 {
					if err := assertNoSecrets(p, resolvedPrompts, sentinel, hasSecretPrompt, patch); err != nil {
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
			srcPath, err := fsutil.EnsureWithin(p.Dir, filepath.FromSlash(cleanSrc))
			if err != nil {
				return fmt.Errorf("%s: invalid service src %q: %w", p.Manifest.Name, sf.Src, err)
			}
			raw, err := os.ReadFile(srcPath)
			if err != nil {
				return fmt.Errorf("%s: read service file %s: %w", p.Manifest.Name, sf.Src, err)
			}
			destRendered, err := renderString(p.Manifest.Name+":services.dest", sf.Dest, ctx)
			if err != nil {
				return err
			}
			if err := plugin.ValidateSafeRelPath("services.dest", destRendered, false, false); err != nil {
				return fmt.Errorf("%s: invalid service dest %q: %w", p.Manifest.Name, sf.Dest, err)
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

		// 6. Track compose includes (infra vs app) with path validation.
		if p.Manifest.Fragments.InfraCompose != "" {
			if err := plugin.ValidateSafeRelPath("fragments.infra_compose", p.Manifest.Fragments.InfraCompose, false, false); err != nil {
				return fmt.Errorf("%s: %w", p.Manifest.Name, err)
			}
			inc := joinRel(targetDir, p.Manifest.Fragments.InfraCompose)
			if err := plugin.ValidateSafeRelPath("infra compose include", inc, false, false); err != nil {
				return fmt.Errorf("%s: %w", p.Manifest.Name, err)
			}
			infraIncludes = append(infraIncludes, inc)
		}
		if p.Manifest.Fragments.Compose != "" {
			if err := plugin.ValidateSafeRelPath("fragments.compose", p.Manifest.Fragments.Compose, false, false); err != nil {
				return fmt.Errorf("%s: %w", p.Manifest.Name, err)
			}
			inc := joinRel(targetDir, p.Manifest.Fragments.Compose)
			if err := plugin.ValidateSafeRelPath("app compose include", inc, false, false); err != nil {
				return fmt.Errorf("%s: %w", p.Manifest.Name, err)
			}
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
			valCtx := ctx
			if e.Secret {
				valCtx = &secretCtx
			}
			val, err := renderString(p.Manifest.Name+":env."+name, e.Value, valCtx)
			if err != nil {
				return err
			}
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

	// Phase 1: Integrations.
	for _, p := range phase1 {
		if err := applyPlugin(p); err != nil {
			return nil, err
		}
	}

	if customerAuthorizerAdded {
		if permSep != config.DefaultPermissionSeparator {
			var err error
			plat5Bytes, err = MergeYAMLNode(plat5Bytes, map[string]any{"permission_separator": permSep})
			if err != nil {
				return nil, fmt.Errorf("set permission_separator in plat5.yml: %w", err)
			}
		} else if isAdd && beforePermSep != permSep {
			var err error
			plat5Bytes, err = MergeYAMLNode(plat5Bytes, map[string]any{"permission_separator": nil})
			if err != nil {
				return nil, fmt.Errorf("clear permission_separator in plat5.yml: %w", err)
			}
		}
	}

	var authzWarns []string
	var err error
	plat5Bytes, authzWarns, err = reconcileExternalAuthorizer(plat5Bytes, addedAuthorizerWantsRolesProp)
	if err != nil {
		return nil, err
	}
	warnings = append(warnings, authzWarns...)

	refreshPlat5Meta()

	// Phase 2: Templates & Ops.
	for _, p := range phase2 {
		if err := applyPlugin(p); err != nil {
			return nil, err
		}
	}

	svcPaths := make([]string, 0, len(serviceFiles))
	for rel := range serviceFiles {
		svcPaths = append(svcPaths, rel)
	}
	sort.Strings(svcPaths)
	if len(svcPaths) > 0 {
		plat5Bytes, err = AppendYAMLSequence(plat5Bytes, "services", svcPaths)
		if err != nil {
			return nil, fmt.Errorf("update plat5.yml services: %w", err)
		}
	}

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
	if len(localPatch) > 0 {
		localBytes, err = MergeYAMLNode(localBytes, localPatch)
		if err != nil {
			return nil, fmt.Errorf("plat5.local.yml: %w", err)
		}
	}

	// Render .env.example and .env.local BEFORE validation & secret-leak scanning.
	var newEnvExample, newEnvLocal []byte
	if len(envEntries) > 0 {
		gitignoreLines = append(gitignoreLines, config.DefaultEnvFile)
		newEnvExample, err = mergeEnvFile(envExampleBytes, envEntries, false)
		if err != nil {
			return nil, fmt.Errorf(".env.example: %w", err)
		}
		newEnvLocal, err = mergeEnvFile(envLocalBytes, envEntries, true)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", config.DefaultEnvFile, err)
		}
	}

	// Stage 5: In-memory validation of plat5.yml, idp.yml, plat5.local.yml, and secret hygiene.
	if err := validateAssembledPlat5(plat5Bytes, serviceFiles); err != nil {
		return nil, err
	}
	parsedLocal, err := config.Parse(localBytes)
	if err != nil {
		return nil, fmt.Errorf("assembled plat5.local.yml invalid: %w", err)
	}
	if err := validateLocalIDPFiles(parsedLocal, extraFiles); err != nil {
		return nil, err
	}
	if len(parsedLocal.Versions) > 0 || len(parsedLocal.Source) > 0 {
		envMap := buildInMemoryEnv(envLocalBytes, envEntries)
		// When the user explicitly chose --idp none / --operator-idp none without
		// installing an IdP plugin, provide synthetic IdP placeholders strictly so
		// all other plat5.local.yml invariants (ports, origins, alloy-only, etc.)
		// are still validated!
		if spec.NoAuth && selected[plugin.SlotIdP] == "" && parsedLocal.IdPConfig == "" {
			if envMap["AUTH_ISSUER"] == "" {
				envMap["AUTH_ISSUER"] = "https://placeholder.invalid"
				envMap["AUTH_ALLOWED_AUDIENCES"] = "placeholder"
			}
		}
		if spec.NoOperatorAuth && selected[plugin.SlotOperatorIdP] == "" && parsedLocal.OperatorIdPConfig == "" {
			if envMap["OPERATOR_AUTH_ISSUER"] == "" {
				envMap["OPERATOR_AUTH_ISSUER"] = "https://placeholder.invalid"
				envMap["OPERATOR_AUTH_AUDIENCES"] = "placeholder"
			}
		}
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
				for _, variant := range secretVariants(sec.value) {
					if strings.Contains(s, variant) {
						return fmt.Errorf("%s: secret prompt value must not be written into %s (use fragments.env and ${VAR})", sec.plugin, rel)
					}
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
			".env.example":             newEnvExample,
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
			if err := checkBytes(rel, []byte(rel)); err != nil {
				return nil, err
			}
			if err := checkBytes(rel, op.Data); err != nil {
				return nil, err
			}
		}
		for _, hint := range nextHints {
			if err := checkBytes("next", []byte(hint)); err != nil {
				return nil, err
			}
		}
	}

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

	extraPaths := make([]string, 0, len(extraFiles))
	for rel := range extraFiles {
		extraPaths = append(extraPaths, rel)
	}
	sort.Strings(extraPaths)
	for _, rel := range extraPaths {
		plan.Ops = append(plan.Ops, extraFiles[rel])
	}

	if len(envEntries) > 0 {
		addRootOp(".env.example", newEnvExample, prevEnvEx, isAdd && len(existing.EnvExample) > 0, 0o644, "env template")
		addRootOp(config.DefaultEnvFile, newEnvLocal, prevEnvLoc, isAdd && len(existing.EnvLocal) > 0, 0o600, "local secrets (0600)")
	}
	if len(gitignoreLines) > 0 {
		giData := appendLines(gitignoreBytes, gitignoreLines)
		addRootOp(".gitignore", giData, prevGI, isAdd && len(existing.Gitignore) > 0, 0o644, "git ignore rules")
	}

	return plan, nil
}

func collectPluginFiles(p *plugin.Plugin, targetDir string, ctx *TemplateContext, dst map[string]FileOp) error {
	allowGH := plugin.AllowsDotGitHub(p.Manifest.Type)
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
		if d.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("plugin contains symlink %q (symlinks are not permitted)", rel)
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
		if err := plugin.ValidateSafeRelPath("output file", outPath, allowGH, false); err != nil {
			return err
		}
		if prev, collision := dst[outPath]; collision {
			if bytes.Equal(prev.Data, data) {
				return nil
			}
			return fmt.Errorf("file collision at %s", outPath)
		}
		dst[outPath] = FileOp{
			Kind:           OpCreate,
			Path:           outPath,
			Data:           data,
			Mode:           fsutil.SafeFilePerm(info.Mode()),
			Summary:        "from " + p.Manifest.Name,
			AllowDotGitHub: allowGH,
		}
		return nil
	})
}

func secretPromptSentinel(pluginName string) string {
	return "__PLAT5_SECRET_SET_" + pluginName + "__"
}

func maskSecretPrompts(p *plugin.Plugin, resolved map[string]string, sentinel string) (map[string]string, bool) {
	secretKeys := map[string]bool{}
	for _, pr := range p.Manifest.Prompts {
		if pr.Type == "secret" {
			secretKeys[pr.Key] = true
		}
	}
	masked := make(map[string]string, len(resolved))
	hasSecret := false
	for k, v := range resolved {
		if secretKeys[k] && v != "" {
			masked[k] = sentinel
			hasSecret = true
		} else {
			masked[k] = v
		}
	}
	return masked, hasSecret
}

func assertNoSecrets(p *plugin.Plugin, promptVals map[string]string, sentinel string, hasSecret bool, patch map[string]any) error {
	var secrets []string
	if hasSecret && sentinel != "" {
		secrets = append(secrets, sentinel)
	}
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
		for _, variant := range secretVariants(sec) {
			if strings.Contains(s, variant) {
				return fmt.Errorf("%s: secret prompt value must not be written into plat5.local.yml (use fragments.env and ${VAR})", p.Manifest.Name)
			}
		}
	}
	return nil
}

func secretVariants(v string) []string {
	if len(v) < 4 {
		return nil
	}
	raw := []byte(v)
	candidates := []string{
		base64.StdEncoding.EncodeToString(raw),
		base64.URLEncoding.EncodeToString(raw),
		base64.RawStdEncoding.EncodeToString(raw),
		base64.RawURLEncoding.EncodeToString(raw),
		v,
	}
	seen := make(map[string]bool, len(candidates))
	out := make([]string, 0, len(candidates))
	for _, c := range candidates {
		if len(c) >= 4 && !seen[c] {
			seen[c] = true
			out = append(out, c)
		}
	}
	return out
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

func parseServices(serviceFiles map[string][]byte) (map[string]any, error) {
	parsed := map[string]any{}
	for rel, raw := range serviceFiles {
		var m map[string]any
		if err := yaml.Unmarshal(raw, &m); err != nil {
			return nil, fmt.Errorf("%s: %w", rel, err)
		}
		for svcName, body := range m {
			if _, dup := parsed[svcName]; dup {
				return nil, fmt.Errorf("duplicate service %q (in %s)", svcName, rel)
			}
			parsed[svcName] = body
		}
	}
	return parsed, nil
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
	if spec.NoTenancy {
		parts = append(parts, "--tenancy", "none")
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
