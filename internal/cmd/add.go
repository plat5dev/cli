package cmd

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/charmbracelet/huh"
	"github.com/plat5dev/cli/internal/blueprint"
	"github.com/plat5dev/cli/internal/config"
	"github.com/plat5dev/cli/internal/plugin"
	"github.com/plat5dev/cli/internal/prompt"
	"github.com/plat5dev/cli/internal/registry"
	"github.com/spf13/cobra"
)

type addOptions struct {
	slot       string
	asName     string
	setPairs   []string
	sourcesDir string
	regSrc     string
	dryRun     bool
	force      bool
	yes        bool
	noVerify   bool
}

func newAddCmd() *cobra.Command {
	opts := &addOptions{}
	cmd := &cobra.Command{
		Use:   "add <plugin>",
		Short: "Add a service, provider, observability, CI, or deploy plugin to an existing project",
		Long: `Add a plugin from a registry, GitHub repo (owner/repo//subdir@ref), .tar.gz URL,
or local directory to an existing Plat5 project.

  plat5 add go-fiber-service --as orders
  plat5 add cerbos --slot operator-authorizer
  plat5 add grafana-cloud
  plat5 add github-actions --dry-run`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runAdd(args[0], opts)
		},
	}
	f := cmd.Flags()
	f.StringVar(&opts.slot, "slot", "", "Target slot (e.g. operator-idp, operator-authorizer; default inferred from plugin type)")
	f.StringVar(&opts.asName, "as", "", "Custom service name for type: service plugins (e.g. --as orders)")
	f.StringArrayVar(&opts.setPairs, "set", nil, "Set a plugin prompt value: key=value or plugin.key=value (repeatable)")
	f.StringVar(&opts.sourcesDir, "sources", "", "Resolve first-party repos from local checkouts in this directory")
	f.StringVar(&opts.regSrc, "registry", "", "Override the default registry source")
	f.BoolVar(&opts.dryRun, "dry-run", false, "Preview planned file changes without writing to disk")
	f.BoolVar(&opts.force, "force", false, "Allow overwriting existing files")
	f.BoolVarP(&opts.yes, "yes", "y", false, "Don't prompt; use defaults and --set values")
	f.BoolVar(&opts.noVerify, "no-verify", false, "Skip live HTTP preflight checks")
	return cmd
}

func runAdd(ref string, opts *addOptions) error {
	wd, err := os.Getwd()
	if err != nil {
		return err
	}
	projDir := findProjectDir(wd)
	existing, err := blueprint.LoadExisting(projDir)
	if err != nil {
		return err
	}

	res := &registry.Resolver{
		SourcesDir:       absIfSet(opts.sourcesDir),
		RegistryOverride: opts.regSrc,
	}
	p, err := res.Resolve(ref)
	if err != nil {
		return err
	}
	defer p.Close()

	if opts.slot != "" {
		if !plugin.AllowsSlot(p.Manifest.Type, opts.slot) {
			return fmt.Errorf("plugin %s (type %s) cannot attach to slot %q", p.Manifest.Name, p.Manifest.Type, opts.slot)
		}
		p.Slot = opts.slot
	}
	if opts.asName != "" {
		if p.Manifest.Type != plugin.TypeService {
			return fmt.Errorf("--as applies only to type: service plugins (%s is %s)", p.Manifest.Name, p.Manifest.Type)
		}
		p.ServiceName = strings.TrimSpace(opts.asName)
	}

	// Apply --set values and interactively collect any missing prompts.
	if err := applyPromptFlags([]*plugin.Plugin{p}, opts.setPairs); err != nil {
		return err
	}
	if !opts.yes && prompt.Interactive() {
		if err := collectPromptsAndVerify([]*plugin.Plugin{p}, opts.noVerify); err != nil {
			return err
		}
	}

	projectID := config.SanitizeProjectID(filepath.Base(projDir))
	if f, err := config.Parse(existing.LocalYML); err == nil && f.ProjectID != "" {
		projectID = f.ProjectID
	}
	spec := blueprint.Spec{ProjectID: projectID}
	plan, err := blueprint.Build(spec, []*plugin.Plugin{p}, existing)
	if err != nil {
		return err
	}

	if opts.dryRun {
		fmt.Printf("Plan for %s (%s, slot %s):\n", p.Manifest.Name, p.Manifest.Type, p.Slot)
		fmt.Print(plan.FormatDryRun())
		return nil
	}

	written, err := plan.Apply(projDir, opts.force)
	if err != nil {
		return err
	}
	fmt.Printf("Added %s (%s) to %s:\n", p.Manifest.Name, p.Manifest.Type, relPath(wd, projDir))
	for _, rel := range written {
		fmt.Println("  wrote", rel)
	}
	for _, w := range plan.Warnings {
		fmt.Println("  warning:", w)
	}
	if len(plan.Next) > 0 {
		fmt.Println("\nNext:")
		for _, n := range plan.Next {
			fmt.Println("  " + n)
		}
	}
	return nil
}

func findProjectDir(start string) string {
	dir := start
	for {
		if _, err := os.Stat(filepath.Join(dir, config.ConfigFileName)); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return start
		}
		dir = parent
	}
}

func applyPromptFlags(plugins []*plugin.Plugin, pairs []string) error {
	bySlot := map[string]*plugin.Plugin{}
	byService := map[string]*plugin.Plugin{}
	byName := map[string][]*plugin.Plugin{}
	for _, p := range plugins {
		if p.Slot != "" && p.Slot != plugin.SlotService && p.Slot != plugin.SlotCI && p.Slot != plugin.SlotDeploy {
			bySlot[p.Slot] = p
		}
		if p.Slot == plugin.SlotService && p.ServiceName != "" {
			byService[p.ServiceName] = p
		}
		byName[p.Manifest.Name] = append(byName[p.Manifest.Name], p)
	}
	for _, raw := range pairs {
		k, v, ok := strings.Cut(raw, "=")
		if !ok {
			return fmt.Errorf("--set %q: want key=value, plugin.key=value, or slot.key=value", raw)
		}
		if prefix, pKey, hasDot := strings.Cut(k, "."); hasDot {
			if p, ok := bySlot[prefix]; ok {
				p.Prompts[pKey] = v
				continue
			}
			if p, ok := byService[prefix]; ok {
				p.Prompts[pKey] = v
				continue
			}
			matches := byName[prefix]
			switch len(matches) {
			case 0:
				return fmt.Errorf("--set %q: plugin or slot %q is not selected", raw, prefix)
			case 1:
				matches[0].Prompts[pKey] = v
			default:
				var hints []string
				for _, m := range matches {
					if m.Slot == plugin.SlotService && m.ServiceName != "" {
						hints = append(hints, m.ServiceName+"."+pKey)
					} else {
						hints = append(hints, m.Slot+"."+pKey)
					}
				}
				return fmt.Errorf("--set %q: %q is selected multiple times; disambiguate with %s", raw, prefix, strings.Join(hints, " or "))
			}
			continue
		}
		if len(plugins) == 1 {
			plugins[0].Prompts[k] = v
			continue
		}
		return fmt.Errorf("--set %q: qualify with <plugin>.%s=<value> or <slot>.%s=<value> when multiple plugins are selected", raw, k, k)
	}
	return nil
}

func collectMissingPrompts(plugins []*plugin.Plugin) error {
	for _, p := range plugins {
		for _, pr := range p.Manifest.Prompts {
			if !plugin.EvalWhen(pr.When, p.Prompts) {
				continue
			}
			if _, already := p.Prompts[pr.Key]; already {
				continue
			}
			key := pr.Key
			def := pr.Default
			if strings.Contains(def, "[[") {
				def = ""
			}

			if pr.Type == "confirm" {
				bVal := strings.EqualFold(def, "true") || def == "1" || strings.EqualFold(def, "yes")
				f := huh.NewConfirm().
					Title(pr.Title).
					Description(pr.Help).
					Value(&bVal)
				if err := runForm([]huh.Field{f}); err != nil {
					return err
				}
				if bVal {
					p.Prompts[key] = "true"
				} else {
					p.Prompts[key] = "false"
				}
				continue
			}

			val := def
			validateFn := func(s string) error {
				s = strings.TrimSpace(s)
				if s == "" && pr.IsRequired() {
					return fmt.Errorf("%s is required", pr.Title)
				}
				return plugin.ValidatePromptValue(pr.Validate, s)
			}

			var f huh.Field
			switch pr.Type {
			case "select":
				opts := make([]huh.Option[string], 0, len(pr.Options))
				for _, o := range pr.Options {
					opts = append(opts, huh.NewOption(o.Label, o.Value))
				}
				f = huh.NewSelect[string]().
					Title(pr.Title).
					Description(pr.Help).
					Options(opts...).
					Validate(validateFn).
					Value(&val)
			case "secret":
				f = huh.NewInput().
					Title(pr.Title).
					Description(pr.Help).
					EchoMode(huh.EchoModePassword).
					Validate(validateFn).
					Value(&val)
			default:
				f = huh.NewInput().
					Title(pr.Title).
					Description(pr.Help).
					Placeholder(pr.Placeholder).
					Validate(validateFn).
					Value(&val)
			}
			if err := runForm([]huh.Field{f}); err != nil {
				return err
			}
			p.Prompts[key] = strings.TrimSpace(val)
		}
	}
	return nil
}
