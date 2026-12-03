package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/charmbracelet/huh"
	"github.com/plat5dev/cli/internal/config"
	"github.com/spf13/cobra"
)

const (
	groupSetup  = "setup"
	groupStack  = "stack"
	groupConfig = "config"
	groupAuth   = "auth"
)

// exitError ends the command with a specific exit code, suppressing the default
// "Error:" prefix when silent is true (e.g. --detailed-exitcode 2 or SIGINT 130).
type exitError struct {
	code   int
	silent bool
}

func (e exitError) Error() string { return fmt.Sprintf("exit %d", e.code) }

// ExitCode maps an Execute error to a process exit code:
//   - explicit exitError code (e.g. 2 for --detailed-exitcode, 130 for SIGINT)
//   - 130 for context.Canceled / huh.ErrUserAborted (Ctrl+C)
//   - 1 for all other errors
func ExitCode(err error) int {
	if err == nil {
		return 0
	}
	var e exitError
	if errors.As(err, &e) {
		return e.code
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, huh.ErrUserAborted) {
		return 130
	}
	return 1
}

// newRootCmd constructs a fresh Cobra command tree with zero package-global flag
// state, organized into logical help groups.
func newRootCmd() *cobra.Command {
	root := &cobra.Command{
		Use:   "plat5",
		Short: "Run Plat5 locally, and manage a deployment's config",
		Long: `Run Plat5 locally, and manage a deployment's config.

  plat5 init my-app      create a project from integrations, templates, or an example
  cd my-app
  plat5 add <plugin>     add a service, IdP, authorizer, observability, CI, or deploy plugin
  plat5 registry search  browse available plugins across registries
  plat5 start            run Plat5, its modules, and your app in Docker
  plat5 status           links, logins, and keys
  plat5 doctor           check Docker, local config, plat5.yml, and ports
  plat5 stop             stop the local stack (keeping data)
  plat5 reset            stop the local stack and delete its data

A deployment's config is plat5.yml and the service files it lists:

  plat5 validate         check plat5.yml (or --auth-config / --idp-config), offline
  plat5 routes list      every service's expanded routes, offline (or --live)
  plat5 plan             what applying it would change
  plat5 apply            plan, confirm, apply
  plat5 config pull      an applied revision, as files
  plat5 login            sign in to a remote control plane via OIDC`,
		SilenceUsage:  true,
		SilenceErrors: true,
	}

	root.Version = cliVersion()
	config.SetCLIVersion(root.Version)
	root.SetVersionTemplate("plat5 {{.Version}}\n")

	root.AddGroup(
		&cobra.Group{ID: groupSetup, Title: "Project & Plugins:"},
		&cobra.Group{ID: groupStack, Title: "Local Stack:"},
		&cobra.Group{ID: groupConfig, Title: "Deployment Config:"},
		&cobra.Group{ID: groupAuth, Title: "Auth & Utilities:"},
	)

	addGrouped := func(groupID string, cmds ...*cobra.Command) {
		for _, c := range cmds {
			c.GroupID = groupID
			root.AddCommand(c)
		}
	}

	addGrouped(groupSetup, newInitCmd(), newAddCmd(), newRegistryCmd())
	addGrouped(groupStack, newStartCmd(), newStopCmd(), newResetCmd(), newStatusCmd(), newLogsCmd(), newDoctorCmd())
	addGrouped(groupConfig, newValidateCmd(), newPlanCmd(), newApplyCmd(), newRoutesCmd(), newConfigCmd())
	addGrouped(groupAuth, newLoginCmd(), newLogoutCmd(), newWhoAmICmd(), newVersionCmd())

	return root
}

// Execute runs the root command with a background context.
func Execute() error {
	return ExecuteContext(context.Background())
}

// ExecuteContext runs the root command with ctx for signal cancellation (C4-6).
func ExecuteContext(ctx context.Context) error {
	root := newRootCmd()
	root.SetArgs(normalizeArgs(os.Args[1:]))
	if err := root.ExecuteContext(ctx); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, huh.ErrUserAborted) {
			return exitError{code: 130, silent: true}
		}
		var e exitError
		if errors.As(err, &e) {
			return err
		}
		fmt.Fprintln(os.Stderr, "Error:", err)
		return err
	}
	return nil
}

// normalizeArgs accepts Terraform's single-dash -out as --out, scoped strictly
// to the `plan` subcommand before any `--` flag terminator.
func normalizeArgs(args []string) []string {
	out := make([]string, len(args))
	copy(out, args)

	// Find the first non-flag subcommand token.
	subIdx := -1
	for i, a := range out {
		if a == "--" {
			return out
		}
		if !strings.HasPrefix(a, "-") {
			subIdx = i
			break
		}
	}
	if subIdx < 0 || out[subIdx] != "plan" {
		return out
	}
	for i := subIdx + 1; i < len(out); i++ {
		if out[i] == "--" {
			break
		}
		switch {
		case out[i] == "-out":
			out[i] = "--out"
		case strings.HasPrefix(out[i], "-out="):
			out[i] = "-" + out[i]
		}
	}
	return out
}
