package cmd

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/plat5dev/cli/internal/controlplane"
	plat5cfg "github.com/plat5dev/plat5/pkg/config"
	plat5auth "github.com/plat5dev/plat5/pkg/config/auth"
	plat5proj "github.com/plat5dev/plat5/pkg/config/project"
	"github.com/spf13/cobra"
)

const defaultConfigFile = "plat5.yml"

// fileFlags holds repeatable -f/--file config paths for deployment config commands.
type fileFlags struct {
	files []string
}

func (f *fileFlags) addFlag(cmd *cobra.Command) {
	cmd.Flags().StringArrayVarP(&f.files, "file", "f", nil, "Config file (repeatable: later files merge over earlier ones)")
}

// resolvePaths returns the config file paths to load. When walkUp is true
// (read-only commands: validate, plan, routes), it searches parent directories
// for plat5.yml if no explicit path is given and none exists in CWD (D-4).
func (f *fileFlags) resolvePaths(args []string, walkUp bool) ([]string, error) {
	if len(f.files) > 0 {
		if len(args) > 0 {
			return nil, fmt.Errorf("cannot combine -f with a positional file argument")
		}
		return f.files, nil
	}
	if len(args) == 1 {
		return []string{args[0]}, nil
	}
	if walkUp {
		if wd, err := os.Getwd(); err == nil {
			if found := findConfigFileUp(wd); found != "" {
				return []string{found}, nil
			}
		}
	}
	return []string{defaultConfigFile}, nil
}

func findConfigFileUp(start string) string {
	dir := start
	for {
		cand := filepath.Join(dir, defaultConfigFile)
		if fi, err := os.Stat(cand); err == nil && !fi.IsDir() {
			if rel, err := filepath.Rel(start, cand); err == nil {
				return rel
			}
			return cand
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

// loadValid reads the config (base plus any overlays) and checks it against the
// schema and semantic rules offline using plat5/pkg/config.
func loadValid(paths ...string) (*plat5proj.LoadedConfig, error) {
	cfg, _, err := loadValidChecked(paths...)
	return cfg, err
}

func loadValidChecked(paths ...string) (*plat5proj.LoadedConfig, *plat5cfg.Checked, error) {
	cfg, err := plat5proj.LoadMany(paths...)
	if err != nil {
		return nil, nil, err
	}
	checked, problems, err := cfg.Validate()
	if err != nil {
		return nil, nil, err
	}
	if len(problems) > 0 {
		for _, p := range problems {
			fmt.Fprintln(os.Stderr, "  "+p)
		}
		noun := "errors"
		if len(problems) == 1 {
			noun = "error"
		}
		return nil, nil, fmt.Errorf("%d schema %s; nothing sent", len(problems), noun)
	}
	return cfg, checked, nil
}

// explain turns a control plane error into lines naming the file and field.
func explain(cfg *plat5proj.LoadedConfig, err error) error {
	var ce *controlplane.ConfigError
	if !errors.As(err, &ce) {
		return err
	}
	if len(ce.Fields) > 0 {
		if cfg != nil {
			for _, line := range cfg.Describe(ce.Fields) {
				fmt.Fprintln(os.Stderr, "  "+line)
			}
		} else {
			for _, f := range ce.Fields {
				fmt.Fprintln(os.Stderr, "  "+f.Error())
			}
		}
		return fmt.Errorf("the control plane refused the config (%s)", ce.Code)
	}
	if ce.Code == "PLAN_STALE" {
		return fmt.Errorf("the deployment changed since this plan was made (%v: planned %v, now %v). Nothing applied; plan again",
			ce.Details["precondition"], orNone(ce.Details["expected"]), orNone(ce.Details["actual"]))
	}
	return err
}

func orNone(v any) any {
	if v == nil {
		return "none"
	}
	return v
}

type validateOptions struct {
	files      fileFlags
	authConfig string
	idpConfig  string
}

func newValidateCmd() *cobra.Command {
	opts := &validateOptions{}
	cmd := &cobra.Command{
		Use:   "validate [-f file ...] [plat5.yml]",
		Short: "Check plat5.yml and its service files against the schema, offline",
		Long: `Check plat5.yml and its service files against the schema, offline.

Pass -f multiple times to merge environment overlays (RFC 7396 merge-patch):
  plat5 validate -f plat5.yml -f plat5.prod.yml`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runValidate(opts, args)
		},
	}
	opts.files.addFlag(cmd)
	cmd.Flags().StringVar(&opts.authConfig, "auth-config", "", "Validate a control-plane AUTH_CONFIG_FILE against control_plane_auth.json")
	cmd.Flags().StringVar(&opts.idpConfig, "idp-config", "", "Validate a gateway/operator IDP_CONFIG_FILE against idp_auth.json")
	return cmd
}

func runValidate(opts *validateOptions, args []string) error {
	if opts.authConfig != "" && opts.idpConfig != "" {
		return fmt.Errorf("cannot combine --auth-config with --idp-config")
	}
	if opts.authConfig != "" {
		if len(opts.files.files) > 0 || len(args) > 0 {
			return fmt.Errorf("cannot combine --auth-config with -f or a positional plat5.yml path")
		}
		return validateAuthConfigFile(opts.authConfig)
	}
	if opts.idpConfig != "" {
		if len(opts.files.files) > 0 || len(args) > 0 {
			return fmt.Errorf("cannot combine --idp-config with -f or a positional plat5.yml path")
		}
		return validateIDPConfigFile(opts.idpConfig)
	}
	paths, err := opts.files.resolvePaths(args, true)
	if err != nil {
		return err
	}
	_, checked, err := loadValidChecked(paths...)
	if err != nil {
		return err
	}
	fmt.Printf("%s is valid: %d services.\n", strings.Join(paths, " + "), len(checked.Services))
	return nil
}

func validateAuthConfigFile(path string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	cfg, errs, err := plat5auth.ParseControlPlaneAuth(raw)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	if len(errs) > 0 {
		for _, e := range errs {
			fmt.Fprintf(os.Stderr, "  %s: %s\n", path, e.Error())
		}
		noun := "errors"
		if len(errs) == 1 {
			noun = "error"
		}
		return fmt.Errorf("%d auth config %s", len(errs), noun)
	}
	fmt.Printf("%s is valid: %d issuers.\n", path, len(cfg.Issuers))
	return nil
}

func validateIDPConfigFile(path string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	cfg, errs, err := plat5auth.ParseIDPConfig(raw)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	if len(errs) > 0 {
		for _, e := range errs {
			fmt.Fprintf(os.Stderr, "  %s: %s\n", path, e.Error())
		}
		noun := "errors"
		if len(errs) == 1 {
			noun = "error"
		}
		return fmt.Errorf("%d idp config %s", len(errs), noun)
	}
	fmt.Printf("%s is valid: %d issuers.\n", path, len(cfg.Issuers))
	return nil
}
