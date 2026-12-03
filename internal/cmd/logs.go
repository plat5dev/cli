package cmd

import (
	"context"
	"errors"

	"github.com/plat5dev/cli/internal/compose"
	"github.com/plat5dev/cli/internal/prompt"
	"github.com/spf13/cobra"
)

type logsOptions struct {
	app    bool
	infra  bool
	follow bool
}

func newLogsCmd() *cobra.Command {
	opts := &logsOptions{}
	cmd := &cobra.Command{
		Use:   "logs [service...]",
		Short: "Show container logs (gateway, identity, auth, …; --app / --infra for project containers)",
		Long: `Show the local stack's container logs. Name services to narrow it:

  plat5 logs gateway identity
  plat5 logs auth | grep code  login codes for new sign-ups
  plat5 logs --infra
  plat5 logs --app`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if opts.app && opts.infra {
				return errors.New("cannot combine --app and --infra")
			}
			follow := opts.follow
			if !cmd.Flags().Changed("follow") {
				follow = prompt.StdoutTerminal()
			}
			return runLogs(cmd.Context(), opts, follow, args)
		},
	}
	cmd.Flags().BoolVar(&opts.app, "app", false, "Your app's logs")
	cmd.Flags().BoolVar(&opts.infra, "infra", false, "Project infra logs (infra.compose)")
	cmd.Flags().BoolVarP(&opts.follow, "follow", "f", true, "Follow. The default on a terminal; piped, logs print and exit (plat5 logs auth | grep code)")
	return cmd
}

func runLogs(ctx context.Context, opts *logsOptions, follow bool, args []string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	st, err := loadOwned(cfg)
	if err != nil {
		return err
	}
	if err := compose.DockerAvailable(); err != nil {
		return err
	}
	stk, err := stackFromState(cfg, st)
	if err != nil {
		return err
	}
	if opts.infra {
		infra := stk.InfraRunner()
		if infra == nil {
			return errors.New("no infra.compose configured in plat5.local.yml")
		}
		infra.Context = ctx
		return infra.Logs(follow, args...)
	}
	if opts.app {
		app := stk.AppRunner()
		if app == nil {
			return errNoApp
		}
		app.Context = ctx
		return app.Logs(follow, args...)
	}
	// Never call stk.Prepare() on read-only logs.
	r := stk.ReadOnlyRunner()
	r.Context = ctx
	return r.Logs(follow, args...)
}
