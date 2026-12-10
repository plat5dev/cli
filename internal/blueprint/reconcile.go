package blueprint

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/plat5dev/cli/internal/config"
	"github.com/plat5dev/cli/internal/fsutil"
	"github.com/plat5dev/cli/internal/plugin"
	plat5cfg "github.com/plat5dev/plat5/pkg/config"
	plat5auth "github.com/plat5dev/plat5/pkg/config/auth"
	"gopkg.in/yaml.v3"
)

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
		existingHasAuthorizer = hasExternalAuthorizer(existing.Plat5YML)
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

func seedDefaultAuthorizerRoles(plat5Bytes []byte) ([]byte, error) {
	infos, allKinds, _ := buildKindInfos(plat5Bytes)
	if len(allKinds) == 0 {
		return plat5Bytes, nil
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
		"tenancy": map[string]any{
			"roles": map[string]any{
				"admin":     map[string]any{"bindable_at": allAny},
				"member":    map[string]any{"bindable_at": rootAny},
				"developer": map[string]any{"includes": []any{"member"}, "bindable_at": allAny},
				"viewer":    map[string]any{"includes": []any{"member"}, "bindable_at": allAny},
			},
			"creator_role": "admin",
		},
	}
	return MergeYAMLNode(plat5Bytes, patch)
}

func reconcileExternalAuthorizer(plat5Bytes []byte, addedAuthorizerWantsRolesProp bool) ([]byte, []string, error) {
	if !hasExternalAuthorizer(plat5Bytes) {
		return plat5Bytes, nil, nil
	}
	var warnings []string
	if !hasRoles(plat5Bytes) && addedAuthorizerWantsRolesProp && len(readRawKinds(plat5Bytes)) > 0 {
		var err error
		plat5Bytes, err = seedDefaultAuthorizerRoles(plat5Bytes)
		if err != nil {
			return nil, nil, fmt.Errorf("seed default roles for authorizer: %w", err)
		}
		warnings = append(warnings, "seeded default roles (admin, member, developer, viewer) and creator_role: admin under tenancy in plat5.yml for authorizer with roles_property; review roles and policies")
	}
	if hasRoles(plat5Bytes) {
		var top struct {
			Tenancy struct {
				Roles       map[string]map[string]any `yaml:"roles"`
				CustomRoles any                       `yaml:"custom_roles"`
			} `yaml:"tenancy"`
		}
		if yaml.Unmarshal(plat5Bytes, &top) == nil {
			tenancyPatch := map[string]any{}
			rolePatch := map[string]any{}
			for rName, rm := range top.Tenancy.Roles {
				if _, has := rm["permissions"]; has {
					rolePatch[rName] = map[string]any{"permissions": nil}
				}
			}
			if len(rolePatch) > 0 {
				tenancyPatch["roles"] = rolePatch
			}
			if top.Tenancy.CustomRoles != nil {
				tenancyPatch["custom_roles"] = nil
			}
			if len(tenancyPatch) > 0 {
				var err error
				plat5Bytes, err = MergeYAMLNode(plat5Bytes, map[string]any{"tenancy": tenancyPatch})
				if err != nil {
					return nil, nil, fmt.Errorf("strip authorizer-incompatible RBAC fields: %w", err)
				}
			}
		}
		return plat5Bytes, warnings, nil
	}

	var top struct {
		Tenancy struct {
			Kinds map[string]map[string]any `yaml:"kinds"`
		} `yaml:"tenancy"`
		Authorizer map[string]any `yaml:"authorizer"`
	}
	if yaml.Unmarshal(plat5Bytes, &top) == nil {
		patch := map[string]any{}
		kindPatch := map[string]any{}
		for kName, km := range top.Tenancy.Kinds {
			if _, has := km["bind_creator"]; has {
				kindPatch[kName] = map[string]any{"bind_creator": nil}
			}
		}
		if len(kindPatch) > 0 {
			patch["tenancy"] = map[string]any{"kinds": kindPatch}
		}
		authzPatch := map[string]any{}
		if _, has := top.Authorizer["roles_property"]; has {
			authzPatch["roles_property"] = nil
		}
		if _, has := top.Authorizer["require_roles"]; has {
			authzPatch["require_roles"] = nil
		}
		if len(authzPatch) > 0 {
			patch["authorizer"] = authzPatch
		}
		if len(patch) > 0 {
			var err error
			plat5Bytes, err = MergeYAMLNode(plat5Bytes, patch)
			if err != nil {
				return nil, nil, fmt.Errorf("strip authorizer-incompatible fields: %w", err)
			}
		}
	}
	return plat5Bytes, warnings, nil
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
	if len(svcs) > 0 {
		top["services"] = svcs
	} else {
		delete(top, "services")
	}
	_, errs, err := plat5cfg.ParseAndCheck(top)
	if err != nil {
		return err
	}
	if len(errs) > 0 {
		msgs := make([]string, len(errs))
		for i, e := range errs {
			msgs[i] = e.Error()
		}
		return fmt.Errorf("assembled plat5.yml failed validation:\n  %s", strings.Join(msgs, "\n  "))
	}
	return nil
}

func remapLocalIdPToOperator(patch map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range patch {
		switch k {
		case "modules":
			if mods, ok := v.(map[string]any); ok {
				if authOn, ok := mods["auth"].(bool); ok {
					opBlock, _ := out["operator"].(map[string]any)
					if opBlock == nil {
						opBlock = map[string]any{}
					}
					opBlock["auth"] = authOn
					out["operator"] = opBlock
				}
			}
		case "idp_config":
			out["operator_idp_config"] = v
			// Only disable local operator auth when setting a non-nil external IdP config.
			if v != nil {
				opBlock, _ := out["operator"].(map[string]any)
				if opBlock == nil {
					opBlock = map[string]any{}
				}
				opBlock["auth"] = false
				out["operator"] = opBlock
			}
		default:
			out[k] = v
		}
	}
	return out
}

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
		if srcPath, err := fsutil.EnsureWithin(p.Dir, filepath.FromSlash(compFile)); err == nil {
			if raw, err := os.ReadFile(srcPath); err == nil {
				if p.IsRendered(compFile) {
					if rendered, rerr := renderString(p.Manifest.Name+":"+compFile, string(raw), ctx); rerr == nil {
						raw = []byte(rendered)
					}
				}
				pluginSvcs = composeServiceNames(raw)
			}
		}
	}

	if existing.Dir != "" {
		if custComposePath, err := fsutil.EnsureWithin(existing.Dir, filepath.FromSlash(custComposeRel)); err == nil {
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
	}

	if yamlSequenceContainsPath(existing.InfraComposeYML, "include", custComposeRel) ||
		yamlSequenceContainsPath(existing.AppComposeYML, "include", custComposeRel) {
		if host := existingCustomerSlotHost(existing, p.Slot); host != "" {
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

func existingCustomerSlotHost(existing *ExistingProject, opSlot string) string {
	var rawURL string
	switch opSlot {
	case plugin.SlotOperatorAuthorizer:
		env := buildInMemoryEnv(existing.EnvLocal, nil)
		rawURL = env["AUTHORIZER_URL"]
	case plugin.SlotOperatorIdP:
		var f config.File
		if yaml.Unmarshal(existing.LocalYML, &f) == nil && strings.TrimSpace(f.IdPConfig) != "" && existing.Dir != "" {
			if idpPath, err := fsutil.EnsureWithin(existing.Dir, filepath.FromSlash(f.IdPConfig)); err == nil {
				if idpCfg, err := plat5auth.LoadIDPConfigFile(idpPath); err == nil && len(idpCfg.Issuers) > 0 {
					rawURL = idpCfg.Issuers[0].JWKSURI
					if rawURL == "" {
						rawURL = idpCfg.Issuers[0].Issuer
					}
				}
			}
		}
	}
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return ""
	}
	return u.Hostname()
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
