package cmd

import (
	"context"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	"github.com/plat5dev/cli/internal/controlplane"
	"github.com/spf13/cobra"
)

type routesOptions struct {
	files fileFlags
	cp    controlPlaneFlags
	live  bool
}

func newRoutesCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "routes",
		Short: "The routes the gateway serves for the config",
	}
	cmd.AddCommand(newRoutesListCmd())
	return cmd
}

func newRoutesListCmd() *cobra.Command {
	opts := &routesOptions{}
	cmd := &cobra.Command{
		Use:   "list [-f file ...] [plat5.yml]",
		Short: "Every service's expanded routes, built-in identity and audit included",
		Long: `Every service's expanded routes, built-in identity and audit included, as the
gateway matches them: method, public path, scope, upstream and permissions,
sorted by path.

Runs offline by default using the local plat5/pkg/config expander. Pass --live
to send the config as a dry run to a running control plane instead.

Pass -f multiple times to merge environment overlays (-f plat5.yml -f plat5.prod.yml).`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !opts.live && opts.cp.anySet(cmd) {
				return fmt.Errorf("--control-plane-url and control-plane auth flags require --live")
			}
			return runRoutesList(cmd.Context(), opts, args)
		},
	}
	opts.files.addFlag(cmd)
	opts.cp.addFlags(cmd)
	cmd.Flags().BoolVar(&opts.live, "live", false, "Expand routes via a live control-plane dry run instead of offline")
	return cmd
}

func runRoutesList(ctx context.Context, opts *routesOptions, args []string) error {
	paths, err := opts.files.resolvePaths(args, true)
	if err != nil {
		return err
	}
	cfg, checked, err := loadValidChecked(paths...)
	if err != nil {
		return err
	}
	if !opts.live {
		printRoutes(os.Stdout, checked.Services)
		return nil
	}
	client, err := opts.cp.resolveClient(ctx)
	if err != nil {
		return err
	}
	p, err := client.DryRunContext(ctx, cfg.Flat)
	if err != nil {
		return explain(cfg, err)
	}
	printRoutes(os.Stdout, p.Services)
	return nil
}

// printRoutes writes each service, by name, and under it one route per line:
// method, public path, scope, upstream, permissions, in the order the control
// plane serves them: by path, then method. Columns line up across services.
func printRoutes(w io.Writer, services map[string]controlplane.Service) {
	names := make([]string, 0, len(services))
	for n := range services {
		names = append(names, n)
	}
	sort.Strings(names)
	var width [4]int
	for _, s := range services {
		for _, r := range s.Routes {
			for i, cell := range []string{r.Method, r.Path, r.Scope, r.Upstream} {
				width[i] = max(width[i], len(cell))
			}
		}
	}
	for i, n := range names {
		if i > 0 {
			_, _ = fmt.Fprintln(w)
		}
		s := services[n]
		_, _ = fmt.Fprintf(w, "%s  %s\n", n, s.URL)
		for _, r := range s.Routes {
			perms := ""
			if r.Permissions != nil {
				perms = r.Permissions.String()
			}
			if r.Resource != nil {
				if perms != "" {
					perms += "  "
				}
				perms += r.Resource.String()
			}
			line := fmt.Sprintf("  %-*s  %-*s  %-*s  %-*s  %s", width[0], r.Method, width[1], r.Path, width[2], r.Scope, width[3], r.Upstream, perms)
			_, _ = fmt.Fprintln(w, strings.TrimRight(line, " "))
		}
	}
}
