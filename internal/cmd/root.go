package cmd

import (
	"errors"
	"fmt"
	"os"

	"github.com/plat5dev/cli/internal/config"
	"github.com/spf13/cobra"
)

var (
	flagControlPlaneURL string
	flagToken           string
	flagTokenFile       string
	flagTokenCmd        string
	flagOIDCAudience    string
)

func addControlPlaneURLFlag(cmd *cobra.Command) {
	cmd.Flags().StringVar(&flagControlPlaneURL, "control-plane-url", "", "Control plane admin URL (or PLAT5_CONTROL_PLANE_URL). Default: plat5.local.yml, else "+defaultControlPlaneURL)
}

func addControlPlaneFlags(cmd *cobra.Command) {
	addControlPlaneURLFlag(cmd)
	cmd.Flags().StringVar(&flagToken, "token", "", "Control plane bearer token / JWT (or PLAT5_TOKEN). Default: plat5.local.yml admin_token, else "+config.DefaultAdminToken)
	cmd.Flags().StringVar(&flagTokenFile, "token-file", "", "Path to a file containing a bearer token / JWT (or PLAT5_TOKEN_FILE)")
	cmd.Flags().StringVar(&flagTokenCmd, "token-cmd", "", "External command printing a bearer token / JWT to stdout (or PLAT5_TOKEN_CMD)")
	cmd.Flags().StringVar(&flagOIDCAudience, "oidc-audience", "", "Audience requested for CI OIDC tokens (or PLAT5_OIDC_AUDIENCE; default: control-plane URL)")
}

var rootCmd = &cobra.Command{
	Use:   "plat5",
	Short: "Run Plat5 locally, and manage a deployment's config",
	Long: `Run Plat5 locally, and manage a deployment's config.

  plat5 init my-app      create a project from integrations, templates, or an example
  cd my-app
  plat5 add <plugin>     add a service, IdP, authorizer, observability, CI, or deploy plugin
  plat5 registry search  browse available plugins across registries
  plat5 start            run Plat5, its modules, and your app in Docker
  plat5 status           links, logins, and keys
  plat5 stop

A deployment's config is plat5.yml and the service files it lists:

  plat5 validate         check it against the schema, offline
  plat5 plan             what applying it would change
  plat5 apply            plan, confirm, apply
  plat5 routes list           every service's routes, as the gateway matches them
  plat5 routes generate       write identity's and audit's routes for the kinds
  plat5 config pull           an applied revision, as files`,
	SilenceUsage:  true,
	SilenceErrors: true,
}

// Execute runs the root command.
func Execute() error {
	rootCmd.SetArgs(normalizeArgs(os.Args[1:]))
	if err := rootCmd.Execute(); err != nil {
		var e exitError
		if !errors.As(err, &e) {
			fmt.Fprintln(os.Stderr, "Error:", err)
		}
		return err
	}
	return nil
}

func init() {
	rootCmd.Version = cliVersion()
	config.CLIVersion = cliVersion()
	rootCmd.SetVersionTemplate("plat5 {{.Version}}\n")
	rootCmd.AddCommand(newInitCmd(), newAddCmd(), newRegistryCmd(), startCmd, stopCmd, resetCmd, statusCmd, logsCmd, doctorCmd, validateCmd, planCmd, applyCmd, routesCmd, configCmd, loginCmd, logoutCmd, whoamiCmd, versionCmd)
}

func loadConfig() (config.Resolved, error) {
	return config.Load(config.Overrides{ControlPlaneURL: flagControlPlaneURL, Token: flagToken})
}
