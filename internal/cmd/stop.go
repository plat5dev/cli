package cmd

import (
	"context"
	"fmt"
	"os"

	"github.com/plat5dev/cli/internal/compose"
	"github.com/plat5dev/cli/internal/stack"
	"github.com/plat5dev/cli/internal/state"
	"github.com/spf13/cobra"
)

func newStopCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "stop",
		Short: "Stop the local stack and your app. Data is kept",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runStop(cmd.Context())
		},
	}
}

func runStop(ctx context.Context) error {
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
	stk, err := stack.New(cfg, nil)
	if err != nil {
		return err
	}

	// The app first: it calls Plat5, not the other way round. The last start's
	// app, else plat5.local.yml's (state may be gone).
	appFile := firstNonEmpty(st.AppCompose, cfg.AppCompose)
	if appFile != "" {
		if _, err := os.Stat(appFile); err == nil {
			app := stk.AppRunnerFor(appFile)
			app.Context = ctx
			fmt.Println("Stopping your app…")
			if err := app.Down(); err != nil {
				fmt.Println("warning:", err)
			}
		}
	}
	infraFile := firstNonEmpty(st.InfraCompose, cfg.InfraCompose)
	if infraFile != "" {
		if _, err := os.Stat(infraFile); err == nil {
			infra := stk.InfraRunnerFor(infraFile)
			infra.Context = ctx
			fmt.Println("Stopping project infra…")
			if err := infra.Down(); err != nil {
				fmt.Println("warning:", err)
			}
		}
	}
	if !compose.Running(cfg.ComposeProject) {
		fmt.Printf("%s is not running.\n", cfg.ProjectID)
		return nil
	}
	// Never call stk.Prepare() during teardown: use ReadOnlyRunner so override.yml isn't mutated.
	r := stk.ReadOnlyRunner()
	r.Context = ctx
	fmt.Println("Stopping Plat5…")
	if err := r.Down(); err != nil {
		return err
	}
	st.AppCompose = ""
	st.InfraCompose = ""
	if err := state.Save(st); err != nil {
		return err
	}
	fmt.Println("Stopped. Data is kept for next time.")
	return nil
}
