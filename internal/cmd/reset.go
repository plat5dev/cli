package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/charmbracelet/huh"
	"github.com/plat5dev/cli/internal/compose"
	"github.com/plat5dev/cli/internal/prompt"
	"github.com/plat5dev/cli/internal/stack"
	"github.com/plat5dev/cli/internal/state"
	"github.com/spf13/cobra"
)

type resetOptions struct {
	yes bool
}

func newResetCmd() *cobra.Command {
	opts := &resetOptions{}
	cmd := &cobra.Command{
		Use:   "reset",
		Short: "Stop the local stack and your app, and delete their data",
		Long: `Stop the local stack and your app, and delete the project's volumes: Plat5's
and the operator's databases, your apps' volumes, Grafana's data. The next
plat5 start begins empty and seeds a fresh dev person.

For a stack whose schema changed in place, or to start over. Asks first; -y
doesn't, and without a terminal -y is required.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runReset(cmd.Context(), opts)
		},
	}
	cmd.Flags().BoolVarP(&opts.yes, "yes", "y", false, "Delete without asking")
	return cmd
}

func runReset(ctx context.Context, opts *resetOptions) error {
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
	if !opts.yes {
		if !prompt.Interactive() {
			return errors.New("reset deletes the project's data: pass -y to confirm")
		}
		ok := false
		err := huh.NewConfirm().
			Title(fmt.Sprintf("Delete all local data for %s?", cfg.ProjectID)).
			Description("Its databases, your apps' volumes and the dev person. plat5 start begins empty.").
			Affirmative("Delete").Negative("Cancel").Value(&ok).Run()
		if err != nil {
			return err
		}
		if !ok {
			fmt.Println("Nothing deleted.")
			return nil
		}
	}
	if err := compose.DockerAvailable(); err != nil {
		return err
	}
	stk, err := stack.New(cfg, nil)
	if err != nil {
		return err
	}

	// The app first, as in stop. The last start's app, else plat5.local.yml's.
	appFile := firstNonEmpty(st.AppCompose, cfg.AppCompose)
	if appFile != "" {
		if _, err := os.Stat(appFile); err == nil {
			app := stk.AppRunnerFor(appFile)
			app.Context = ctx
			fmt.Println("Deleting your app's containers and volumes…")
			if err := app.DownVolumes(); err != nil {
				return err
			}
		}
	}
	infraFile := firstNonEmpty(st.InfraCompose, cfg.InfraCompose)
	if infraFile != "" {
		if _, err := os.Stat(infraFile); err == nil {
			infra := stk.InfraRunnerFor(infraFile)
			infra.Context = ctx
			fmt.Println("Deleting project infra containers and volumes…")
			if err := infra.DownVolumes(); err != nil {
				return err
			}
		}
	}

	// Never call stk.Prepare() during reset; tear down with ReadOnlyRunner and
	// remove any remaining labeled project volumes (including from modules that
	// were later disabled in plat5.local.yml).
	fmt.Println("Deleting Plat5's containers and volumes…")
	r := stk.ReadOnlyRunner()
	r.Context = ctx
	if err := r.DownVolumes(); err != nil {
		return err
	}
	for _, proj := range []string{cfg.ComposeProject, cfg.AppComposeProject, cfg.InfraComposeProject} {
		if err := compose.RemoveProjectVolumes(ctx, proj); err != nil {
			return err
		}
	}

	// The dev person's key and nodes were in the deleted databases.
	st.AppCompose = ""
	st.InfraCompose = ""
	st.Dev = nil
	if err := state.Save(st); err != nil {
		return err
	}
	fmt.Println("Reset. plat5 start begins empty.")
	return nil
}
