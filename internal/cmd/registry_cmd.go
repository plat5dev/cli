package cmd

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"

	"github.com/plat5dev/cli/internal/blueprint"
	"github.com/plat5dev/cli/internal/config"
	"github.com/plat5dev/cli/internal/fsutil"
	"github.com/plat5dev/cli/internal/plugin"
	"github.com/plat5dev/cli/internal/prompt"
	"github.com/plat5dev/cli/internal/registry"
	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"
)

var validRegistryTypes = []string{
	plugin.TypeIdP,
	plugin.TypeAuthorizer,
	plugin.TypeObservability,
	plugin.TypeCI,
	plugin.TypeDeploy,
	plugin.TypeService,
	plugin.TypeCustomerConsole,
	plugin.TypeOperatorConsole,
	plugin.TypeExample,
}

func newRegistryCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "registry",
		Short: "Manage plugin registries (first-party and third-party)",
		Long: `Manage plugin registries used by plat5 init and plat5 add.

The official registry (plat5dev/registry) is configured by default. Add private
or community registries with plat5 registry add; they use the exact same format.`,
	}

	cmd.AddCommand(
		newRegistryListCmd(),
		newRegistryAddCmd(),
		newRegistryRemoveCmd(),
		newRegistryUpdateCmd(),
		newRegistrySearchCmd(),
		newRegistryValidateCmd(),
	)
	return cmd
}

func newRegistryListCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List configured plugin registries",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := registry.LoadConfig()
			if err != nil {
				return err
			}
			for _, r := range cfg.Registries {
				tag := ""
				if r.Default {
					tag = " (default)"
				}
				fmt.Printf("  %-14s %s%s\n", r.Name, r.Source, tag)
			}
			return nil
		},
	}
}

func newRegistryAddCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "add <name> <source>",
		Short: "Add a third-party or local plugin registry",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := strings.TrimSpace(args[0])
			source := strings.TrimSpace(args[1])
			if name == "" || strings.ContainsAny(name, "/\\ \t") {
				return fmt.Errorf("invalid registry name %q", name)
			}
			cfg, err := registry.LoadConfig()
			if err != nil {
				return err
			}
			updated := false
			for i := range cfg.Registries {
				if cfg.Registries[i].Name == name {
					cfg.Registries[i].Source = source
					updated = true
					break
				}
			}
			if !updated {
				cfg.Registries = append(cfg.Registries, registry.RegistryRef{
					Name:   name,
					Source: source,
				})
			}
			if err := registry.SaveConfig(cfg); err != nil {
				return err
			}
			fmt.Printf("Added registry %q (%s).\n", name, source)
			return nil
		},
	}
}

func newRegistryRemoveCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "remove <name>",
		Short: "Remove a configured plugin registry",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := strings.TrimSpace(args[0])
			if name == registry.DefaultRegistryName {
				return fmt.Errorf("cannot remove the default %q registry", registry.DefaultRegistryName)
			}
			cfg, err := registry.LoadConfig()
			if err != nil {
				return err
			}
			var kept []registry.RegistryRef
			removed := false
			for _, r := range cfg.Registries {
				if r.Name == name {
					removed = true
					continue
				}
				kept = append(kept, r)
			}
			if !removed {
				return fmt.Errorf("registry %q not found", name)
			}
			cfg.Registries = kept
			if err := registry.SaveConfig(cfg); err != nil {
				return err
			}
			fmt.Printf("Removed registry %q.\n", name)
			return nil
		},
	}
}

func newRegistryUpdateCmd() *cobra.Command {
	var sourcesDir string
	cmd := &cobra.Command{
		Use:   "update [name]",
		Short: "Refresh cached registry index(es)",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			absSources, err := validateSourcesDir(sourcesDir)
			if err != nil {
				return err
			}
			name := ""
			if len(args) == 1 {
				name = args[0]
			}
			res := &registry.Resolver{SourcesDir: absSources}
			if err := res.Update(name); err != nil {
				return err
			}
			if name == "" {
				fmt.Println("Updated all registries.")
			} else {
				fmt.Printf("Updated registry %q.\n", name)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&sourcesDir, "sources", "", "Resolve first-party repos from local checkouts in this directory")
	return cmd
}

func newRegistrySearchCmd() *cobra.Command {
	var (
		filterType string
		sourcesDir string
		regSrc     string
	)
	cmd := &cobra.Command{
		Use:   "search [query]",
		Short: "Search available plugins across configured registries",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if filterType != "" && !contains(validRegistryTypes, filterType) {
				return fmt.Errorf("--type %q: unknown type (want one of: %s)", filterType, strings.Join(validRegistryTypes, ", "))
			}
			absSources, err := validateSourcesDir(sourcesDir)
			if err != nil {
				return err
			}
			query := ""
			if len(args) == 1 {
				query = args[0]
			}
			res := &registry.Resolver{
				SourcesDir:       absSources,
				RegistryOverride: regSrc,
			}
			results, err := res.Search(query, filterType)
			if err != nil {
				return err
			}
			if len(results) == 0 {
				fmt.Println("No matching plugins.")
				return nil
			}
			fmt.Printf("  %-24s %-18s %-10s %s\n", "NAME", "TYPE", "REGISTRY", "DESCRIPTION")
			for _, r := range results {
				name := r.Entry.ID
				if r.Registry != registry.DefaultRegistryName {
					name = r.Registry + "/" + r.Entry.ID
				}
				desc := r.Entry.Description
				if !r.Compatible {
					desc += " (requires newer CLI)"
				}
				fmt.Printf("  %-24s %-18s %-10s %s\n", name, r.Entry.Type, r.Registry, desc)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&filterType, "type", "", "Filter by entry type (idp, authorizer, observability, ci, deploy, service, customer-console, operator-console, example)")
	cmd.Flags().StringVar(&sourcesDir, "sources", "", "Resolve first-party repos from local checkouts in this directory")
	cmd.Flags().StringVar(&regSrc, "registry", "", "Override the default registry source")
	return cmd
}

func newRegistryValidateCmd() *cobra.Command {
	var sourcesDir string
	cmd := &cobra.Command{
		Use:   "validate [directory]",
		Short: "Validate registry.yml, inline plat5.plugin.yml manifests, and sample assemblies offline",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			dir := "."
			if len(args) == 1 {
				dir = args[0]
			}
			abs, err := filepath.Abs(prompt.ExpandPath(dir))
			if err != nil {
				return err
			}
			effectiveSources, err := validateSourcesDir(sourcesDir)
			if err != nil {
				return err
			}
			if effectiveSources == "" {
				// Opportunistically validate sibling local checkouts (e.g. ../templates)
				// strictly offline without making any network calls.
				effectiveSources = filepath.Dir(abs)
			}
			problems, err := registry.ValidateDirWithSources(abs, effectiveSources)
			if err != nil {
				return err
			}
			assembled, assemblyProblems := validateRegistrySampleAssemblies(abs, effectiveSources)
			problems = append(problems, assemblyProblems...)
			if len(problems) > 0 {
				for _, p := range problems {
					fmt.Println("✗", p)
				}
				return errors.New("registry validation failed")
			}
			fmt.Printf("✓ %s is valid (%d sample assemblies passed plat5.yml validation).\n",
				filepath.Join(abs, registry.IndexFileName), assembled)
			return nil
		},
	}
	cmd.Flags().StringVar(&sourcesDir, "sources", "", "Resolve first-party repos (e.g. templates) offline from local checkouts in this directory")
	return cmd
}

// validateRegistrySampleAssemblies test-assembles every inline plugin (and any
// locally available sibling source: templates/examples) offline through
// blueprint.Build — covering default slots, operator-idp / operator-authorizer
// slots, and Day-2 4-kind switch-back to plat5-rbac.
func validateRegistrySampleAssemblies(dir, sourcesDir string) (int, []string) {
	data, err := os.ReadFile(filepath.Join(dir, registry.IndexFileName))
	if err != nil {
		return 0, nil
	}
	idx, err := registry.ParseIndex(data)
	if err != nil {
		return 0, nil
	}

	spec := blueprint.Spec{
		ProjectID: "validate-check",
		Versions:  map[string]string{"plat5": "v0.23.0", "auth": "v0.7.0", "operator": "v0.13.0"},
	}
	var problems []string
	count := 0
	for _, e := range idx.Entries {
		if len(e.Versions) == 0 {
			continue
		}
		target, found := resolveEntryDirOffline(dir, sourcesDir, e.Versions[0])
		if !found {
			continue
		}
		if e.Type == plugin.TypeExample {
			if err := blueprint.ValidateExampleDir(target); err != nil {
				problems = append(problems, fmt.Sprintf("example %s: %v", e.ID, err))
			}
			count++
			continue
		}
		p, err := plugin.LoadDir(target)
		if err != nil {
			continue
		}
		fillDummyPrompts(p)
		plan, err := blueprint.Build(spec, []*plugin.Plugin{p}, nil)
		if err != nil {
			problems = append(problems, fmt.Sprintf("sample assembly %s (%s): %v", e.ID, e.Type, err))
		} else if markerErr := checkPlanNoUnrenderedMarkers(plan); markerErr != nil {
			problems = append(problems, fmt.Sprintf("sample assembly %s (%s): %v", e.ID, e.Type, markerErr))
		}
		count++

		// Validate operator-plane slots for dual-plane plugin types (idp -> operator-idp,
		// authorizer -> operator-authorizer).
		switch e.Type {
		case plugin.TypeIdP:
			opP, err := plugin.LoadDir(target)
			if err == nil {
				opP.Slot = plugin.SlotOperatorIdP
				fillDummyPrompts(opP)
				opPlan, err := blueprint.Build(spec, []*plugin.Plugin{opP}, nil)
				if err != nil {
					problems = append(problems, fmt.Sprintf("sample assembly %s (%s): %v", e.ID, plugin.SlotOperatorIdP, err))
				} else if markerErr := checkPlanNoUnrenderedMarkers(opPlan); markerErr != nil {
					problems = append(problems, fmt.Sprintf("sample assembly %s (%s): %v", e.ID, plugin.SlotOperatorIdP, markerErr))
				}
				count++
			}
		case plugin.TypeAuthorizer:
			opP, err := plugin.LoadDir(target)
			if err == nil {
				opP.Slot = plugin.SlotOperatorAuthorizer
				fillDummyPrompts(opP)
				opPlan, err := blueprint.Build(spec, []*plugin.Plugin{opP}, nil)
				if err != nil {
					problems = append(problems, fmt.Sprintf("sample assembly %s (%s): %v", e.ID, plugin.SlotOperatorAuthorizer, err))
				} else {
					if markerErr := checkPlanNoUnrenderedMarkers(opPlan); markerErr != nil {
						problems = append(problems, fmt.Sprintf("sample assembly %s (%s): %v", e.ID, plugin.SlotOperatorAuthorizer, markerErr))
					}
					if opErr := validateAssembledOperatorYML(opPlan, opP); opErr != nil {
						problems = append(problems, fmt.Sprintf("sample assembly %s (%s): %v", e.ID, plugin.SlotOperatorAuthorizer, opErr))
					}
				}
				count++
			}
			// Day-2 4-kind switch-back check for plat5-rbac: switching from an external
			// authorizer (no roles / creator_role) on a 4-kind hierarchy must restore
			// valid roles.admin.bindable_at across all 4 kinds and creator_role: admin.
			if e.ID == "plat5-rbac" {
				if sbErr := validateFourKindRBACSwitchBack(spec, target); sbErr != nil {
					problems = append(problems, fmt.Sprintf("day-2 4-kind switch-back %s: %v", e.ID, sbErr))
				}
				count++
			}
		}
	}
	return count, problems
}

func resolveEntryDirOffline(dir, sourcesDir string, v registry.Version) (string, bool) {
	if v.Path != "" {
		p, err := fsutil.EnsureWithin(dir, filepath.FromSlash(v.Path))
		if err != nil {
			return "", false
		}
		return p, true
	}
	if v.Source != "" {
		p, found, err := registry.ResolveLocalSourceDir(sourcesDir, v.Source)
		if !found || err != nil {
			return "", false
		}
		return p, true
	}
	return "", false
}

func validateFourKindRBACSwitchBack(spec blueprint.Spec, target string) error {
	p, err := plugin.LoadDir(target)
	if err != nil {
		return err
	}
	p.Slot = plugin.SlotAuthorizer
	fillDummyPrompts(p)

	existing := &blueprint.ExistingProject{
		Plat5YML: []byte(`permission_separator: "_"
tenancy:
  deletion_grace: 30d
  kinds:
    organization:
      path: /orgs/{organization}
      list_permission: organization_read
    division:
      parent: organization
      path: /divisions/{division}
      list_permission: division_read
    project:
      parent: division
      path: /projects/{project}
      list_permission: project_read
    environment:
      parent: project
      path: /envs/{environment}
      list_permission: environment_read
authorizer:
  mode: authzen
identity: true
audit: true
`),
		LocalYML:    []byte("project_id: validate-check\ncli: \">=" + config.SchemaVersion + "\"\nversions: {plat5: v0.23.0, auth: v0.7.0, operator: v0.13.0}\nmodules: {auth: true, operator: true}\nobservability: {mode: local}\n"),
		HasOperator: true,
	}
	plan, err := blueprint.Build(spec, []*plugin.Plugin{p}, existing)
	if err != nil {
		return err
	}
	if err := checkPlanNoUnrenderedMarkers(plan); err != nil {
		return err
	}
	var plat5Data []byte
	for _, op := range plan.Ops {
		if op.Path == config.ConfigFileName {
			plat5Data = op.Data
			break
		}
	}
	if len(plat5Data) == 0 {
		return fmt.Errorf("plan did not emit %s", config.ConfigFileName)
	}
	var doc struct {
		Authorizer          map[string]any `yaml:"authorizer"`
		PermissionSeparator string         `yaml:"permission_separator"`
		Tenancy             struct {
			CreatorRole string `yaml:"creator_role"`
			Roles       map[string]struct {
				Permissions []string `yaml:"permissions"`
				BindableAt  []string `yaml:"bindable_at"`
			} `yaml:"roles"`
		} `yaml:"tenancy"`
	}
	if err := yaml.Unmarshal(plat5Data, &doc); err != nil {
		return fmt.Errorf("parse assembled plat5.yml: %w", err)
	}
	if len(doc.Authorizer) > 0 {
		return fmt.Errorf("external authorizer block was not removed")
	}
	if doc.PermissionSeparator != "" {
		return fmt.Errorf("permission_separator was not cleared (got %q)", doc.PermissionSeparator)
	}
	if doc.Tenancy.CreatorRole != "admin" {
		return fmt.Errorf("tenancy.creator_role = %q, want \"admin\"", doc.Tenancy.CreatorRole)
	}
	admin, ok := doc.Tenancy.Roles["admin"]
	if !ok {
		return fmt.Errorf("tenancy.roles.admin missing after switch-back")
	}
	wantKinds := []string{"organization", "division", "project", "environment"}
	if !reflect.DeepEqual(admin.BindableAt, wantKinds) {
		return fmt.Errorf("roles.admin.bindable_at = %v, want %v", admin.BindableAt, wantKinds)
	}
	if !reflect.DeepEqual(admin.Permissions, []string{"*"}) {
		return fmt.Errorf("roles.admin.permissions = %v, want [*]", admin.Permissions)
	}
	return nil
}

func validateAssembledOperatorYML(plan *blueprint.Plan, opP *plugin.Plugin) error {
	var data []byte
	for _, op := range plan.Ops {
		if op.Path == "operator.yml" {
			data = op.Data
			break
		}
	}
	if len(data) == 0 {
		return fmt.Errorf("plan did not emit operator.yml")
	}
	var doc map[string]any
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return fmt.Errorf("parse operator.yml: %w", err)
	}
	if _, hasCP := doc["control_plane"]; hasCP {
		return fmt.Errorf("operator.yml must not set legacy control_plane key")
	}
	authz, ok := doc["authorizer"].(map[string]any)
	if !ok {
		return fmt.Errorf("operator.yml missing authorizer mapping")
	}
	for _, forbidden := range []string{"url", "timeout", "token_env"} {
		if _, has := authz[forbidden]; has {
			return fmt.Errorf("operator.yml must not set legacy authorizer.%s", forbidden)
		}
	}
	mode, _ := authz["mode"].(string)
	wantMode := "authzen"
	if opP != nil && opP.Manifest.Capabilities.AuthorizerStyle == "rbac" {
		wantMode = "disabled"
	}
	if mode != wantMode {
		return fmt.Errorf("operator.yml authorizer.mode = %q, want %q", mode, wantMode)
	}
	return nil
}

func checkPlanNoUnrenderedMarkers(plan *blueprint.Plan) error {
	checkPaths := map[string]bool{
		config.ConfigFileName:      true,
		config.FileName:            true,
		"operator.yml":             true,
		"docker-compose.yml":       true,
		"docker-compose.infra.yml": true,
		".env.example":             true,
		config.DefaultEnvFile:      true,
	}
	for _, op := range plan.Ops {
		if !checkPaths[op.Path] {
			continue
		}
		if strings.Contains(string(op.Data), "[[") {
			return fmt.Errorf("unrendered template marker in %s", op.Path)
		}
	}
	return nil
}

func fillDummyPrompts(p *plugin.Plugin) {
	if p.Prompts == nil {
		p.Prompts = map[string]string{}
	}
	for _, pr := range p.Manifest.Prompts {
		switch {
		case pr.Default != "":
			if rendered, err := blueprint.RenderPromptDefault(p.Manifest.Name, pr.Key, pr.Default, p.Prompts); err == nil && !strings.Contains(rendered, "[[") {
				p.Prompts[pr.Key] = rendered
			}
		case pr.Type == "select" && len(pr.Options) > 0:
			p.Prompts[pr.Key] = pr.Options[0].Value
		case pr.Type == "confirm":
			p.Prompts[pr.Key] = "true"
		case pr.Type == "secret":
			p.Prompts[pr.Key] = "dummy_secret_value"
		case pr.Validate == "http_url" || pr.Validate == "url":
			p.Prompts[pr.Key] = "https://example.com/endpoint"
		case pr.Validate == "origin":
			p.Prompts[pr.Key] = "https://example.com"
		case pr.Validate == "hostname":
			p.Prompts[pr.Key] = "example.com"
		case pr.Validate == "email":
			p.Prompts[pr.Key] = "dev@example.com"
		default:
			p.Prompts[pr.Key] = "sample"
		}
	}
}
