package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/plat5dev/cli/internal/blueprint"
	"github.com/plat5dev/cli/internal/config"
	"github.com/plat5dev/cli/internal/plugin"
	"github.com/plat5dev/cli/internal/registry"
	"github.com/plat5dev/cli/internal/wizard"
	plat5cfg "github.com/plat5dev/plat5/pkg/config"
	"github.com/spf13/cobra"
)

type addOptions struct {
	slot       string
	asName     string
	prompts    promptSetFlags
	sourcesDir string
	regSrc     string
	dryRun     bool
	force      bool
	yes        bool
	verify     bool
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
  plat5 add go-fiber-service:orders
  plat5 add cerbos --slot operator-authorizer
  plat5 add grafana-cloud
  plat5 add github-actions --dry-run`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runAdd(cmd.Context(), args[0], opts)
		},
	}
	f := cmd.Flags()
	f.StringVar(&opts.slot, "slot", "", "Target slot (e.g. operator-idp, operator-authorizer; default inferred from plugin type)")
	f.StringVar(&opts.asName, "as", "", "Custom service name for type: service plugins (e.g. --as orders)")
	opts.prompts.addFlags(cmd)
	f.StringVar(&opts.sourcesDir, "sources", "", "Resolve first-party repos from local checkouts in this directory")
	f.StringVar(&opts.regSrc, "registry", "", "Override the default registry source")
	f.BoolVar(&opts.dryRun, "dry-run", false, "Preview planned file changes without writing to disk")
	f.BoolVar(&opts.force, "force", false, "Allow overwriting existing files")
	f.BoolVarP(&opts.yes, "yes", "y", false, "Don't prompt; use defaults and --set values (implies --no-verify unless --verify is passed)")
	f.BoolVar(&opts.verify, "verify", false, "Run live HTTP preflight checks even with -y (non-secret probes only)")
	f.BoolVar(&opts.noVerify, "no-verify", false, "Skip live HTTP preflight checks")
	return cmd
}

func runAdd(ctx context.Context, rawRef string, opts *addOptions) error {
	if opts.verify && opts.noVerify {
		return errors.New("cannot combine --verify and --no-verify")
	}
	absSources, err := validateSourcesDir(opts.sourcesDir)
	if err != nil {
		return err
	}

	ref, inlineAlias, err := parseServiceRef(rawRef)
	if err != nil {
		return err
	}
	asName := strings.TrimSpace(opts.asName)
	if inlineAlias != "" && asName != "" {
		return fmt.Errorf("cannot combine inline alias %q with --as %q", inlineAlias, asName)
	}
	if inlineAlias != "" {
		asName = inlineAlias
	}
	if asName != "" && !plat5cfg.IsValidServiceName(asName) {
		return fmt.Errorf("--as %q: invalid service name (must be lowercase letters, digits, and hyphens starting with a letter)", asName)
	}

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
		SourcesDir:       absSources,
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
	if asName != "" {
		if p.Manifest.Type != plugin.TypeService {
			return fmt.Errorf("service alias %q applies only to type: service plugins (%s is %s)", asName, p.Manifest.Name, p.Manifest.Type)
		}
		p.ServiceName = asName
	}

	locked, err := applyAllPromptFlags([]*plugin.Plugin{p}, opts.prompts)
	if err != nil {
		return err
	}
	if err := collectPromptsAndVerify(ctx, []*plugin.Plugin{p}, promptVerifyOptions{
		yes:      opts.yes,
		dryRun:   opts.dryRun,
		verify:   opts.verify,
		noVerify: opts.noVerify,
		locked:   locked,
	}); errors.Is(err, wizard.ErrCancelled) {
		fmt.Println("Cancelled.")
		return nil
	} else if err != nil {
		return err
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
		printPlanWarnings(plan.Warnings)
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
	printPlanWarnings(plan.Warnings)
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
