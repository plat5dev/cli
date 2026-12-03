package cmd

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/plat5dev/cli/internal/blueprint"
	"github.com/plat5dev/cli/internal/plugin"
	"github.com/plat5dev/cli/internal/prompt"
	"github.com/plat5dev/cli/internal/registry"
	"github.com/spf13/cobra"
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
	return &cobra.Command{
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
			problems, err := registry.ValidateDir(abs)
			if err != nil {
				return err
			}
			assembled, assemblyProblems := validateRegistrySampleAssemblies(abs)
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
}

// validateRegistrySampleAssemblies test-assembles every inline plugin in dir
// against the built-in default plat5.yml through blueprint.Build (running
// plat5yml schema validation and config.Parse in memory) and validates any
// inline example directories.
func validateRegistrySampleAssemblies(dir string) (int, []string) {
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
		if len(e.Versions) == 0 || e.Versions[0].Path == "" {
			continue
		}
		target := filepath.Join(dir, filepath.FromSlash(e.Versions[0].Path))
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
		if _, err := blueprint.Build(spec, []*plugin.Plugin{p}, nil); err != nil {
			problems = append(problems, fmt.Sprintf("sample assembly %s (%s): %v", e.ID, e.Type, err))
		}
		count++
	}
	return count, problems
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
		case pr.Type == "secret":
			p.Prompts[pr.Key] = "dummy_secret_value"
		case pr.Validate == "http_url" || pr.Validate == "url":
			p.Prompts[pr.Key] = "https://example.com/endpoint"
		case pr.Validate == "hostname":
			p.Prompts[pr.Key] = "example.com"
		case pr.Validate == "email":
			p.Prompts[pr.Key] = "dev@example.com"
		default:
			p.Prompts[pr.Key] = "sample"
		}
	}
}
