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
	"github.com/plat5dev/cli/internal/prompt"
	"github.com/plat5dev/cli/internal/registry"
	"github.com/plat5dev/cli/internal/release"
	"github.com/plat5dev/cli/internal/wizard"
	"github.com/spf13/cobra"
)

type initOptions struct {
	example            string
	tenancy            string
	services           []string
	idp                string
	authorizer         string
	operator           string
	operatorIdP        string
	operatorAuthorizer string
	customerConsole    string
	operatorConsole    string
	observability      string
	ci                 []string
	deploy             []string
	prompts            promptSetFlags
	registrySrc        string
	ref                string
	sourcesDir         string
	projectID          string
	versions           []string
	yes                bool
	force              bool
	dryRun             bool
	verify             bool
	noVerify           bool
}

func newInitCmd() *cobra.Command {
	opts := &initOptions{}
	cmd := &cobra.Command{
		Use:   "init [directory]",
		Short: "Create a Plat5 project from integrations, templates, or a standalone example",
		Long: `Create a Plat5 project with the built-in organization -> project starting config,
choosing integrations (IdP, authorizer, observability, CI, deploy) and starter
templates (services, consoles), or copy a standalone runnable example.

Run interactively on a terminal (with no selection flags) to launch the setup
wizard, or pass flags directly to script any stack:

  plat5 init my-app
  plat5 init my-app -y
  plat5 init my-app --service go-fiber-service --customer-console solid-customer-console -y
  plat5 init my-app --idp okta --authorizer cerbos --service go-fiber-service:orders -y
  plat5 init my-app --tenancy none --authorizer topaz --service go-fiber-service:api -y
  plat5 init my-app --idp none --operator none --observability none -y
  plat5 init my-tasks-app --example tasks-saas -y

Non-interactive runs without -y or selection flags fail fast instead of silently
writing defaults. Passing -y implies --no-verify unless --verify is also set.
For CI secrets, prefer --set-env key=ENV_VAR or --set-file key=/path over --set.

Every optional layer accepts "none" to turn it off explicitly:

  --tenancy none             omit multi-tenant trees (user-first mode; no tenancy: block)
  --idp none                 disable local Plat5 Auth (configure idp_config: in plat5.local.yml or AUTH_* in .env.local)
  --operator none            disable the entire operator plane (no operator.yml or console)
  --operator-idp none        keep the operator plane on, without local operator-auth
  --operator-authorizer none keep operator authorizer disabled (dev mode)
  --observability none       disable local Grafana/LGTM and Alloy
  --customer-console none    omit the customer console
  --operator-console none    omit the operator console

Integrations, templates, and examples are resolved from configured registries
(default: plat5dev/registry), owner/repo//subdir@ref, git URLs, .tar.gz URLs,
or local directories. Add more integrations or templates anytime with plat5 add.

Contributors: --sources .. resolves plat5, auth, operator, registry, and
templates from sibling checkouts in that directory.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runInit(cmd, args, opts)
		},
	}

	f := cmd.Flags()
	f.StringVar(&opts.example, "example", "", "Copy a standalone runnable example (e.g. tasks-saas, topaz-documents, user-first-topaz, enterprise-sso)")
	f.StringVar(&opts.tenancy, "tenancy", "", "Multi-tenant hierarchy (enabled or none; none creates a user-first plat5.yml without tenancy:)")
	f.StringArrayVar(&opts.services, "service", nil, "Add a service template (repeatable; optional :name alias, e.g. go-fiber-service:orders)")
	f.StringVar(&opts.idp, "idp", "", "Customer IdP integration (plat5-auth, auth0, okta, keycloak, custom-oidc, or none)")
	f.StringVar(&opts.authorizer, "authorizer", "", "Customer authorizer integration (plat5-rbac, cerbos, topaz, custom-authzen)")
	f.StringVar(&opts.operator, "operator", "", "Operator plane (enabled or none)")
	f.StringVar(&opts.operatorIdP, "operator-idp", "", "Operator IdP integration (plat5-auth, okta, auth0, custom-oidc, or none)")
	f.StringVar(&opts.operatorAuthorizer, "operator-authorizer", "", "Operator authorizer integration (cerbos, topaz, custom-authzen, or none)")
	f.StringVar(&opts.customerConsole, "customer-console", "", "Customer console template (solid-customer-console, owner/repo, or none)")
	f.StringVar(&opts.operatorConsole, "operator-console", "", "Operator console template (solid-operator-console, owner/repo, or none)")
	f.StringVar(&opts.observability, "observability", "", "Observability integration (local-lgtm, grafana-cloud, custom-otlp, or none)")
	f.StringArrayVar(&opts.ci, "ci", nil, "CI workflow integration (repeatable, e.g. github-actions)")
	f.StringArrayVar(&opts.deploy, "deploy", nil, "Deploy / overlay integration (repeatable, e.g. env-overlays)")
	opts.prompts.addFlags(cmd)
	f.StringVar(&opts.registrySrc, "registry", "", "Override the default registry source (owner/repo or local dir)")
	f.StringVar(&opts.ref, "ref", "", "Git ref of downloaded entries (default master)")
	f.StringVar(&opts.sourcesDir, "sources", "", "Resolve first-party repos from sibling checkouts in this directory (plat5, auth, operator, registry, templates)")
	f.StringVar(&opts.projectID, "project-id", "", "Project id written to plat5.local.yml (default: the directory's name)")
	f.StringArrayVar(&opts.versions, "version", nil, "Pin an image: plat5=v0.24.0 (repeatable; default the latest tag)")
	f.BoolVarP(&opts.yes, "yes", "y", false, "Don't prompt; use defaults and flags (implies --no-verify unless --verify is passed)")
	f.BoolVar(&opts.force, "force", false, "Overwrite existing files")
	f.BoolVar(&opts.dryRun, "dry-run", false, "Preview planned files without writing to disk")
	f.BoolVar(&opts.verify, "verify", false, "Run live HTTP preflight checks even with -y (non-secret probes only)")
	f.BoolVar(&opts.noVerify, "no-verify", false, "Skip live HTTP preflight checks (JWKS, OTLP) during setup")
	return cmd
}

func hasSelectionFlags(cmd *cobra.Command) bool {
	for _, name := range []string{
		"example", "tenancy", "service", "idp", "authorizer", "operator",
		"operator-idp", "operator-authorizer", "customer-console", "operator-console",
		"observability", "ci", "deploy", "set", "set-env", "set-file", "dry-run",
	} {
		if cmd.Flags().Changed(name) {
			return true
		}
	}
	return false
}

func hasLayerFlags(cmd *cobra.Command) bool {
	for _, name := range []string{
		"tenancy", "service", "idp", "authorizer", "operator",
		"operator-idp", "operator-authorizer", "customer-console", "operator-console",
		"observability", "ci", "deploy", "set", "set-env", "set-file",
	} {
		if cmd.Flags().Changed(name) {
			return true
		}
	}
	return false
}

func runInit(cmd *cobra.Command, args []string, opts *initOptions) error {
	if opts.verify && opts.noVerify {
		return errors.New("cannot combine --verify and --no-verify")
	}

	absSources, err := validateSourcesDir(opts.sourcesDir)
	if err != nil {
		return err
	}

	// Non-TTY fail-fast without -y or explicit selection flags (C4-5).
	if !opts.yes && !prompt.Interactive() && !hasSelectionFlags(cmd) {
		return errors.New("no interactive terminal: pass -y for a minimal project, or pass selection flags (e.g. --service, --example) with -y")
	}

	res := &registry.Resolver{
		SourcesDir:       absSources,
		RegistryOverride: opts.registrySrc,
		Ref:              opts.ref,
	}

	if !opts.yes && prompt.Interactive() && !hasSelectionFlags(cmd) {
		cat, err := wizard.LoadCatalog(res)
		if err != nil {
			return fmt.Errorf("load plugin catalog: %w", err)
		}
		initialDir := ""
		if len(args) == 1 {
			initialDir = args[0]
		}
		wres, err := wizard.Run(cat, wizard.Options{
			Dir:       initialDir,
			ProjectID: opts.projectID,
			NoVerify:  opts.noVerify,
		})
		if errors.Is(err, wizard.ErrCancelled) {
			fmt.Println("Cancelled.")
			return nil
		}
		if err != nil {
			return err
		}
		if wres.Example != "" {
			return executeExampleInit(res, opts, absSources, wres.Dir, wres.Example)
		}
		return executeBlueprintInit(cmd.Context(), res, opts, absSources, wres.Dir, wres.Slots, wres.NoOperator, false)
	}

	dir := "."
	if len(args) == 1 {
		dir = args[0]
	}

	if opts.example != "" {
		if hasLayerFlags(cmd) {
			return errors.New("--example copies a standalone project and cannot be combined with integration or template flags (edit the copied project or run `plat5 add` after init)")
		}
		return executeExampleInit(res, opts, absSources, dir, opts.example)
	}

	noTenancy, err := parseTenancyMode(opts.tenancy)
	if err != nil {
		return err
	}
	noOperator, err := parseOperatorMode(opts.operator)
	if err != nil {
		return err
	}
	if noOperator {
		if !isNoneOrDisabled(opts.operatorIdP) {
			return fmt.Errorf("--operator none cannot be combined with --operator-idp %s", opts.operatorIdP)
		}
		if !isNoneOrDisabled(opts.operatorAuthorizer) {
			return fmt.Errorf("--operator none cannot be combined with --operator-authorizer %s", opts.operatorAuthorizer)
		}
		if !isNoneOrDisabled(opts.operatorConsole) {
			return fmt.Errorf("--operator none cannot be combined with --operator-console %s", opts.operatorConsole)
		}
	}

	slots := map[string][]string{}
	if opts.idp != "" {
		slots[plugin.SlotIdP] = []string{opts.idp}
	}
	if opts.authorizer != "" {
		slots[plugin.SlotAuthorizer] = []string{opts.authorizer}
	}
	if opts.operatorIdP != "" {
		slots[plugin.SlotOperatorIdP] = []string{opts.operatorIdP}
	}
	if opts.operatorAuthorizer != "" {
		slots[plugin.SlotOperatorAuthorizer] = []string{opts.operatorAuthorizer}
	}
	if opts.customerConsole != "" {
		slots[plugin.SlotCustomerConsole] = []string{opts.customerConsole}
	}
	if opts.operatorConsole != "" {
		slots[plugin.SlotOperatorConsole] = []string{opts.operatorConsole}
	}
	if opts.observability != "" {
		slots[plugin.SlotObservability] = []string{opts.observability}
	}
	if len(opts.services) > 0 {
		slots[plugin.SlotService] = append([]string(nil), opts.services...)
	}
	if len(opts.ci) > 0 {
		slots[plugin.SlotCI] = append([]string(nil), opts.ci...)
	}
	if len(opts.deploy) > 0 {
		slots[plugin.SlotDeploy] = append([]string(nil), opts.deploy...)
	}

	return executeBlueprintInit(cmd.Context(), res, opts, absSources, dir, slots, noOperator, noTenancy)
}

func executeExampleInit(res *registry.Resolver, opts *initOptions, absSources, dir, exampleRef string) error {
	absDir, err := filepath.Abs(prompt.ExpandPath(dir))
	if err != nil {
		return err
	}
	devPath := filepath.Join(absDir, config.FileName)
	if !opts.dryRun {
		if _, err := os.Stat(devPath); err == nil && !opts.force {
			return fmt.Errorf("%s already exists (--force to overwrite it)", devPath)
		}
	}
	projectID, err := initProjectIDFor(absDir, opts.projectID)
	if err != nil {
		return err
	}
	if !opts.dryRun {
		if _, err := guardOwner(projectID, absDir, true); err != nil {
			return err
		}
	}

	ex, err := res.ResolveExample(exampleRef)
	if err != nil {
		return err
	}
	defer ex.Close()

	needAuth, needOperator := true, true
	if rawLocal, err := os.ReadFile(filepath.Join(ex.Dir, config.FileName)); err == nil {
		if f, err := config.Parse(rawLocal); err == nil {
			modAuth := true
			if v, ok := f.Modules[config.ModuleAuth]; ok {
				modAuth = v
			}
			modOp := true
			if v, ok := f.Modules[config.ModuleOperator]; ok {
				modOp = v
			}
			opLocalAuth := f.Operator.Auth == nil || *f.Operator.Auth
			needOperator = modOp
			needAuth = modAuth || (modOp && opLocalAuth && strings.TrimSpace(f.OperatorIdPConfig) == "")
		}
	}

	sources := map[string]string{}
	if absSources != "" {
		sources = sourcesFrom(absSources)
	}
	versionPins := map[string]string{}
	if err := parsePairs("--version", opts.versions, config.Sources, versionPins); err != nil {
		return err
	}
	versions, err := resolveVersions(versionPins, sources, needAuth, needOperator)
	if err != nil {
		return err
	}

	spec := blueprint.Spec{
		ProjectID: projectID,
		Versions:  versions,
		Sources:   sources,
	}
	plan, err := blueprint.BuildExample(spec, ex.Dir, exampleRef)
	if err != nil {
		return err
	}
	if opts.dryRun {
		fmt.Printf("Plan for %s (example %s):\n", projectID, exampleRef)
		fmt.Print(plan.FormatDryRun())
		printPlanWarnings(plan.Warnings)
		fmt.Printf("\nReproduce:\n  %s\n", plan.ReproduceCmd)
		return nil
	}

	if err := os.MkdirAll(absDir, 0o755); err != nil {
		return err
	}
	written, err := plan.Apply(absDir, opts.force)
	if err != nil {
		return err
	}
	fmt.Println("Created", relPath(mustGetwd(), absDir)+":")
	for _, rel := range written {
		fmt.Println("  wrote", rel)
	}
	printPlanWarnings(plan.Warnings)
	fmt.Printf("\nReproduce this setup:\n  %s\n", plan.ReproduceCmd)
	fmt.Println("\nNext:")
	if wd, _ := os.Getwd(); filepath.Clean(wd) != filepath.Clean(absDir) {
		fmt.Printf("  cd %s\n", relPath(wd, absDir))
	}
	fmt.Println("  plat5 start")
	return nil
}

func executeBlueprintInit(ctx context.Context, res *registry.Resolver, opts *initOptions, absSources, dir string, explicitSlots map[string][]string, noOperator, noTenancy bool) error {
	absDir, err := filepath.Abs(prompt.ExpandPath(dir))
	if err != nil {
		return err
	}
	devPath := filepath.Join(absDir, config.FileName)
	if !opts.dryRun {
		if _, err := os.Stat(devPath); err == nil && !opts.force {
			return fmt.Errorf("%s already exists (--force to overwrite it)", devPath)
		}
	}
	projectID, err := initProjectIDFor(absDir, opts.projectID)
	if err != nil {
		return err
	}
	if !opts.dryRun {
		if _, err := guardOwner(projectID, absDir, true); err != nil {
			return err
		}
	}

	slots := map[string][]string{}
	for slot, refs := range explicitSlots {
		slots[slot] = append([]string(nil), refs...)
	}
	if noOperator {
		delete(slots, plugin.SlotOperatorConsole)
		delete(slots, plugin.SlotOperatorIdP)
		delete(slots, plugin.SlotOperatorAuthorizer)
	}

	slotIsNone := func(slot string) bool {
		refs := slots[slot]
		return len(refs) == 1 && strings.EqualFold(strings.TrimSpace(refs[0]), "none")
	}
	noAuth := slotIsNone(plugin.SlotIdP)
	noObservability := slotIsNone(plugin.SlotObservability)
	noOperatorAuth := !noOperator && slotIsNone(plugin.SlotOperatorIdP)

	plugins, selectedRefs, err := resolveSlots(res, slots)
	if err != nil {
		return err
	}
	defer func() {
		for _, p := range plugins {
			p.Close()
		}
	}()

	locked, err := applyAllPromptFlags(plugins, opts.prompts)
	if err != nil {
		return err
	}
	if err := collectPromptsAndVerify(ctx, plugins, promptVerifyOptions{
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

	// Determine which core images are actually needed so we don't fetch unused tags.
	customerUsesLocalAuth := !noAuth
	operatorUsesLocalAuth := !noOperator && !noOperatorAuth
	for _, p := range plugins {
		if p.Slot == plugin.SlotIdP && pluginDisablesLocalAuth(p) {
			customerUsesLocalAuth = false
		}
		if p.Slot == plugin.SlotOperatorIdP && pluginDisablesLocalAuth(p) {
			operatorUsesLocalAuth = false
		}
	}

	sources := map[string]string{}
	if absSources != "" {
		sources = sourcesFrom(absSources)
	}
	versionPins := map[string]string{}
	if err := parsePairs("--version", opts.versions, config.Sources, versionPins); err != nil {
		return err
	}
	versions, err := resolveVersions(versionPins, sources, customerUsesLocalAuth || operatorUsesLocalAuth, !noOperator)
	if err != nil {
		return err
	}

	spec := blueprint.Spec{
		ProjectID:       projectID,
		NoAuth:          noAuth,
		NoObservability: noObservability,
		NoOperator:      noOperator,
		NoOperatorAuth:  noOperatorAuth,
		NoTenancy:       noTenancy,
		Versions:        versions,
		Sources:         sources,
		SelectedRefs:    selectedRefs,
	}
	plan, err := blueprint.Build(spec, plugins, nil)
	if err != nil {
		return err
	}

	if opts.dryRun {
		fmt.Printf("Plan for %s:\n", projectID)
		fmt.Print(plan.FormatDryRun())
		printPlanWarnings(plan.Warnings)
		fmt.Printf("\nReproduce:\n  %s\n", plan.ReproduceCmd)
		return nil
	}

	if err := os.MkdirAll(absDir, 0o755); err != nil {
		return err
	}
	written, err := plan.Apply(absDir, opts.force)
	if err != nil {
		return err
	}
	fmt.Println("Created", relPath(mustGetwd(), absDir)+":")
	for _, rel := range written {
		fmt.Println("  wrote", rel)
	}
	printPlanWarnings(plan.Warnings)
	fmt.Printf("\nReproduce this setup:\n  %s\n", plan.ReproduceCmd)
	fmt.Println("\nNext:")
	if wd, _ := os.Getwd(); filepath.Clean(wd) != filepath.Clean(absDir) {
		fmt.Printf("  cd %s\n", relPath(wd, absDir))
	}
	fmt.Println("  plat5 start")
	for _, n := range plan.Next {
		fmt.Println("  " + n)
	}
	return nil
}

func printPlanWarnings(warnings []string) {
	for _, w := range warnings {
		fmt.Println("  warning:", w)
	}
}

// initProjectIDFor validates --project-id or derives one from dir's basename.
func initProjectIDFor(dir, explicitID string) (string, error) {
	if explicitID == "" {
		id := config.SanitizeProjectID(filepath.Base(dir))
		if id == "" {
			return "", fmt.Errorf("can't make a project id from %q: pass --project-id", filepath.Base(dir))
		}
		return id, nil
	}
	id := config.SanitizeProjectID(explicitID)
	if id == "" {
		return "", fmt.Errorf("--project-id %q: a project id is letters, digits, - and _", explicitID)
	}
	if id != explicitID {
		return "", fmt.Errorf("--project-id %q: a project id is lowercase letters, digits, - and _, starting with a letter or digit, at most 64 (--project-id %s)", explicitID, id)
	}
	return id, nil
}

// sourcesFrom returns each core repo checkout present in dir (plat5, auth, operator).
func sourcesFrom(dir string) map[string]string {
	out := map[string]string{}
	for _, k := range config.Sources {
		p := filepath.Join(dir, k)
		if fi, err := os.Stat(p); err == nil && fi.IsDir() {
			out[k] = p
		}
	}
	return out
}

// parsePairs reads key=value flags into out, checking keys against allowed.
func parsePairs(flag string, pairs, allowed []string, out map[string]string) error {
	for _, p := range pairs {
		k, v, ok := strings.Cut(p, "=")
		if !ok || strings.TrimSpace(v) == "" {
			return fmt.Errorf("%s %q: want key=value", flag, p)
		}
		if !contains(allowed, k) {
			return fmt.Errorf("%s %s: unknown (want %s)", flag, k, strings.Join(allowed, ", "))
		}
		out[k] = strings.TrimSpace(v)
	}
	return nil
}

// resolveVersions pins every image to its latest tag unless --version sets it
// or it is built from a checkout. Required pins must resolve; unused optional
// pins are best-effort so turning a module on later still works when online.
func resolveVersions(pins, sources map[string]string, needAuth, needOperator bool) (map[string]string, error) {
	needed := map[string]bool{
		config.VersionPlat5:    true,
		config.VersionAuth:     needAuth,
		config.VersionOperator: needOperator,
	}
	out := map[string]string{}
	for _, k := range config.Sources {
		if sources[k] != "" {
			continue
		}
		if v := pins[k]; v != "" {
			out[k] = v
			continue
		}
		if !needed[k] {
			continue
		}
		tag, err := release.Latest(config.VersionRepos[k])
		if err != nil {
			return nil, fmt.Errorf("latest %s: %w (pin one with --version %s=vX.Y.Z)", config.VersionRepos[k], err, k)
		}
		out[k] = tag
	}
	return out, nil
}

func mustGetwd() string {
	wd, _ := os.Getwd()
	return wd
}
