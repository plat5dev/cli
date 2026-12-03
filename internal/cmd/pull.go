package cmd

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	plat5proj "github.com/plat5dev/plat5/pkg/config/project"
	"github.com/spf13/cobra"
)

type pullOptions struct {
	cp       controlPlaneFlags
	revision int64
}

func newConfigCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "config",
		Short: "Read the applied config",
	}
	cmd.AddCommand(newConfigPullCmd())
	return cmd
}

func newConfigPullCmd() *cobra.Command {
	opts := &pullOptions{}
	cmd := &cobra.Command{
		Use:   "pull [dir]",
		Short: "Write an applied revision out as plat5.yml and services/<service>.yml",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if cmd.Flags().Changed("revision") && opts.revision < 1 {
				return fmt.Errorf("--revision must be >= 1 (got %d)", opts.revision)
			}
			return runConfigPull(cmd.Context(), opts, args)
		},
	}
	opts.cp.addFlags(cmd)
	cmd.Flags().Int64Var(&opts.revision, "revision", 0, "The revision to pull (default: the current one)")
	return cmd
}

func runConfigPull(ctx context.Context, opts *pullOptions, args []string) error {
	dir := "."
	if len(args) == 1 {
		dir = args[0]
	}
	if found := existingConfigTargets(dir); len(found) > 0 {
		return fmt.Errorf("%s already holds %s: pull into a directory without plat5.yml or services/", dir, strings.Join(found, ", "))
	}
	client, err := opts.cp.resolveClient(ctx)
	if err != nil {
		return err
	}
	// Fetch the revision BEFORE creating dir so failed network/auth calls don't
	// leave behind empty directories.
	rev, err := client.GetRevision(opts.revision)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	written, err := plat5proj.WriteProject(dir, rev.Config)
	if err != nil {
		return err
	}
	fmt.Printf("Revision %d (%s) written to %s: %s\n", rev.Revision, rev.CreatedAt, dir, strings.Join(written, ", "))
	return nil
}

// existingConfigTargets reports whether plat5.yml or services/ already exists in dir.
func existingConfigTargets(dir string) []string {
	var out []string
	if _, err := os.Stat(filepath.Join(dir, "plat5.yml")); err == nil {
		out = append(out, "plat5.yml")
	}
	if _, err := os.Stat(filepath.Join(dir, "services")); err == nil {
		out = append(out, "services/")
	}
	return out
}
