package cmd

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/plat5dev/cli/internal/compose"
	"github.com/plat5dev/cli/internal/config"
	"github.com/plat5dev/cli/internal/controlplane"
	"github.com/plat5dev/cli/internal/devseed"
	"github.com/plat5dev/cli/internal/ports"
	"github.com/plat5dev/cli/internal/stack"
	"github.com/plat5dev/cli/internal/state"
	"github.com/spf13/cobra"
)

// excludeApp and excludeInfra are project compose layers skipped via -x app / -x infra.
const (
	excludeApp   = "app"
	excludeInfra = "infra"
)

type startOptions struct {
	exclude []string
	wait    time.Duration
	verbose bool
	noBuild bool
}

func newStartCmd() *cobra.Command {
	opts := &startOptions{}
	cmd := &cobra.Command{
		Use:   "start",
		Short: "Run Plat5, its modules, and your app in Docker",
		Long: `Run the project's local stack in Docker, then print its links, logins, and keys.

Plat5 always runs. Beside it, the modules plat5.local.yml turns on:
  auth           Plat5 Auth, the customer IdP, in dev mode (default on)
  observability  Grafana with logs, traces, and metrics (default on)
  operator       the operator gateway on operator.yml, operator-audit, and
                 the operator IdP (default on)
Then your app, from app.compose in plat5.local.yml. The operator console, which
app.compose includes, runs only with the operator module.

start applies plat5.yml as plat5 apply does, without a prompt; a blocked plan
is printed and refused. Then, through identity's user routes like any client,
it seeds the dev person, named Dev Person with PATCH /user while they have no
name, a node named Dev of each root kind (found through /user/nodes, made at
its collection, such as POST /orgs), and a personal key (POST /user/keys),
which callers send as Authorization: Bearer. Running it again updates the
stack in place.

A service file's url is what the gateway reaches, as in any deployment. When
its host is a service in your app's compose file (http://api:3000), start puts
that service on the Plat5 network, so the gateway reaches it by name and its
port on your machine can be bound to 127.0.0.1. With -x app there is no
container: start maps the name to your machine instead, so the app must listen
there on the url's port (beyond loopback on Linux).

  plat5 start -x observability    skip a module for this run
  plat5 start -x operator         no operator gateway, IdP, audit log, or console
  plat5 start -x app              run your app yourself`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runStart(cmd.Context(), opts)
		},
	}
	cmd.Flags().StringSliceVarP(&opts.exclude, "exclude", "x", nil, "Skip CLI modules (auth, observability, operator) or project compose layers (infra, app) for this run")
	cmd.Flags().DurationVar(&opts.wait, "wait", 10*time.Minute, "How long to wait for the stack to be healthy")
	cmd.Flags().BoolVarP(&opts.verbose, "verbose", "v", false, "Show docker compose's pull, build, and container output (otherwise it goes to a log file)")
	cmd.Flags().BoolVar(&opts.noBuild, "no-build", false, "Skip rebuilding local source: images (reuse already-built images)")
	return cmd
}

func runStart(ctx context.Context, opts *startOptions) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if opts.wait <= 0 {
		return fmt.Errorf("--wait must be positive (got %s)", opts.wait)
	}
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	if !config.IsLoopbackURL(cfg.ControlPlaneURL) {
		return fmt.Errorf("plat5 start only manages a local loopback control plane (got %q; use plat5 apply for remote deployments)", cfg.ControlPlaneURL)
	}
	prev, err := loadOwned(cfg)
	if err != nil {
		return err
	}
	if err := compose.DockerAvailable(); err != nil {
		return err
	}
	// Offline first: a config that can't apply stops start before Docker does anything.
	conf, err := loadValid(cfg.ConfigPath)
	if err != nil {
		return err
	}
	hosts := collectURLHosts(conf.Flat, cfg)

	skipApp := false
	skipInfra := false
	var exclude []string
	for _, x := range opts.exclude {
		switch x {
		case excludeApp:
			skipApp = true
		case excludeInfra:
			skipInfra = true
		default:
			exclude = append(exclude, x)
		}
	}
	stk, err := stack.New(cfg, exclude)
	if err != nil {
		return err
	}
	stk.NoBuild = opts.noBuild
	if err := stk.CheckOperator(); err != nil {
		return err
	}

	infra := stk.InfraRunner()
	var infraJoined []string
	if infra != nil {
		infra.Context = ctx
		if err := config.CheckFile("infra.compose", cfg.InfraCompose); err != nil {
			return err
		}
		if skipInfra {
			infra = nil
		} else if infraJoined, err = stk.JoinInfra(infra, hosts); err != nil {
			return err
		}
	}
	app := stk.AppRunner()
	var joined []string
	if app != nil {
		app.Context = ctx
		if err := config.CheckFile("app.compose", cfg.AppCompose); err != nil {
			return err
		}
		if skipApp {
			if _, err := stk.AppOnHost(app, hosts); err != nil {
				return err
			}
			app = nil
		} else if joined, err = stk.JoinApp(app, hosts); err != nil {
			return err
		}
	}

	// Validate host ports and prepare stack files BEFORE claiming ownership or
	// tearing down any running infra/app containers.
	owned := compose.PublishedPorts(cfg.ComposeProject)
	if err := ports.Check(stk.Ports(), func(p int) bool { return owned[p] }); err != nil {
		return fmt.Errorf("%w%s", err, portHolders(stk.Ports(), cfg.ComposeProject))
	}
	opConfigChanged := stk.OperatorConfigChanged()
	if err := stk.Prepare(); err != nil {
		return err
	}

	// The first start from a folder owns the project id from here on.
	if err := claimOwner(&prev, cfg.Dir); err != nil {
		return err
	}
	if infra == nil && prev.InfraCompose != "" {
		fmt.Println("Stopping your infra containers (-x infra)…")
		old := stk.InfraRunnerFor(prev.InfraCompose)
		old.Context = ctx
		if err := old.Down(); err != nil {
			fmt.Println("warning:", err)
		}
	}
	// -x app: you run the app yourself, so the last start's app containers go,
	// and free its ports.
	if app == nil && prev.AppCompose != "" {
		fmt.Println("Stopping your app's containers (-x app)…")
		old := stk.AppRunnerFor(prev.AppCompose)
		old.Context = ctx
		if err := old.Down(); err != nil {
			fmt.Println("warning:", err)
		}
	}

	what := "Plat5"
	if len(stk.Modules) > 0 {
		what += " + " + strings.Join(stk.Modules, ", ")
	}
	out, err := newStartLog(stk.Dir, opts.verbose)
	if err != nil {
		return err
	}
	defer out.Close()

	fmt.Printf("Starting %s…\n", what)
	if opConfigChanged {
		fmt.Printf("  operator: restarting gateway (%s changed)\n", relPath(cfg.Dir, cfg.OperatorConfig))
	}
	runner := stk.Runner()
	runner.Context = ctx
	runner.Output = out.w
	if err := pullMissing(runner, out); err != nil {
		return err
	}
	shouldBuild := stk.Builds() && !opts.noBuild
	if shouldBuild {
		fmt.Println("  Building from source: checkouts (the first build takes a while)…")
	}
	// Identity and the gateway are ready only once they have a config, so the
	// stack starts, project-owned infra joins the Plat5 network, the config is
	// applied, and then start waits for health.
	if err := runner.Up(compose.UpOptions{Build: shouldBuild, NoBuild: opts.noBuild, RemoveOrphans: true}); err != nil {
		return out.failed(err, "plat5 logs")
	}
	// Preserve prev.Dev across restarts and checkpoint state after core startup.
	st := state.State{
		ProjectID: cfg.ProjectID,
		Owner:     prev.Owner,
		Modules:   stk.Modules,
		Dev:       prev.Dev,
		StartedAt: time.Now().UTC(),
	}
	_ = state.Save(st)

	if infra != nil {
		fmt.Printf("Starting project infra (%s)…\n", relPath(cfg.Dir, cfg.InfraCompose))
		infra.Output = out.w
		if err := pullMissing(*infra, out); err != nil {
			return err
		}
		if err := infra.Up(compose.UpOptions{Build: true, Wait: opts.wait}); err != nil {
			_ = state.Save(st)
			return out.failed(fmt.Errorf("your infra: %w", err), "plat5 logs --infra")
		}
		for _, svc := range infraJoined {
			fmt.Printf("  %s: project infra, on the Plat5 network\n", svc)
		}
		st.InfraCompose = cfg.InfraCompose
		st.InfraJoined = infraJoined
		_ = state.Save(st)
	}

	if !config.IsLoopbackURL(cfg.ControlPlaneURL) {
		return fmt.Errorf("plat5 start refuses to apply to non-loopback control plane %q (use plat5 apply for remote deployments)", cfg.ControlPlaneURL)
	}
	cp := controlplane.New(cfg.ControlPlaneURL, cfg.AdminToken)
	if err := cp.WaitReadyContext(ctx, time.Minute); err != nil {
		return err
	}
	fmt.Printf("Applying %s…\n", relPath(cfg.Dir, cfg.ConfigPath))
	for _, svc := range joined {
		fmt.Printf("  %s: your app's container, on the Plat5 network\n", svc)
	}
	for _, svc := range stk.OnHost {
		fmt.Printf("  %s: your machine (-x app)\n", svc)
	}
	if err := applyForStart(ctx, cp, conf, os.Stdout); err != nil {
		return err
	}

	fmt.Println("  Waiting for every container to be healthy…")
	if err := runner.Up(compose.UpOptions{NoBuild: opts.noBuild, Wait: opts.wait}); err != nil {
		return out.failed(err, "plat5 logs")
	}

	if app != nil {
		fmt.Printf("Starting your app (%s)…\n", relPath(cfg.Dir, cfg.AppCompose))
		app.Output = out.w
		run, err := appServices(stk, *app)
		if err != nil {
			return err
		}
		if run == nil || len(run) > 0 {
			if err := pullMissing(*app, out); err != nil {
				return err
			}
			if err := app.Up(compose.UpOptions{Build: true, Wait: opts.wait, Services: run}); err != nil {
				_ = state.Save(st)
				return out.failed(fmt.Errorf("your app: %w", err), "plat5 logs --app")
			}
		}
		st.AppCompose = cfg.AppCompose
		st.AppJoined = joined
		_ = state.Save(st)
	}

	if stk.Has(config.ModuleAuth) {
		dev, err := devseed.Ensure(devseed.Client{
			GatewayURL: cfg.GatewayURL(),
			AuthURL:    cfg.URL(ports.Auth),
			ClientID:   config.DefaultAuthClient,
			Email:      config.DevEmail,
			Name:       config.DevName,
			NodeName:   config.DevNodeName,
			Roots:      rootKinds(conf.Flat),
			Warn:       func(msg string) { fmt.Printf("warning: %s\n", msg) },
		}, prev.Dev)
		if err != nil {
			hint := ""
			if devseed.IsNotFound(err) {
				hint = "\n  (A route the dev seed uses isn't in the config: plat5 routes list shows the routes it has.)"
			}
			fmt.Printf("warning: could not seed dev data: %v%s\n", err, hint)
		}
		if dev != nil {
			st.Dev = dev
		}
	}

	if err := state.Save(st); err != nil {
		return err
	}
	fmt.Println()
	printSummary(stk, st)
	printOpen(stk, st)
	return nil
}

// appServices is the app's services to run: nil for all of them, or, without
// the operator module, every one but the operator console's (empty when that is
// all there is), whose last containers it removes.
func appServices(stk *stack.Stack, app compose.Runner) ([]string, error) {
	skip, err := stk.SkippedAppServices()
	if err != nil || len(skip) == 0 {
		return nil, err
	}
	networks, err := app.ServiceNetworks()
	if err != nil {
		return nil, fmt.Errorf("your app: %w", err)
	}
	run := []string{}
	for name := range networks {
		if !contains(skip, name) {
			run = append(run, name)
		}
	}
	sort.Strings(run)
	fmt.Printf("  %s: the operator console, which runs with the operator module: skipped\n", strings.Join(skip, ", "))
	if err := app.Remove(skip...); err != nil {
		fmt.Println("warning:", err)
	}
	return run, nil
}
