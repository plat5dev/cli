package cmd

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/plat5dev/cli/internal/compose"
	"github.com/plat5dev/cli/internal/config"
	"github.com/plat5dev/cli/internal/ports"
	"github.com/plat5dev/cli/internal/stack"
	"github.com/plat5dev/cli/internal/state"
	"github.com/spf13/cobra"
)

func newStatusCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Links, logins, keys, and container health",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runStatus(cmd.Context())
		},
	}
}

func runStatus(ctx context.Context) error {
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
	if !compose.Running(cfg.ComposeProject) {
		fmt.Printf("%s is not running. Start it: plat5 start\n", cfg.ProjectID)
		return nil
	}
	// What the last start ran, falling back to plat5.local.yml when state.json
	// has no recorded modules yet.
	stk, err := stackFromState(cfg, st)
	if err != nil {
		return err
	}
	printSummary(stk, st)

	r := stk.ReadOnlyRunner()
	r.Context = ctx
	r.Quiet = true
	if out, err := r.Ps(); err == nil {
		fmt.Println("Containers")
		for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
			fmt.Println("  " + line)
		}
	}
	if st.InfraCompose != "" {
		ir := stk.InfraRunnerFor(st.InfraCompose)
		ir.Context = ctx
		ir.Quiet = true
		if out, err := ir.Ps(); err == nil && strings.TrimSpace(out) != "" {
			fmt.Println("\nInfra containers")
			for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
				fmt.Println("  " + line)
			}
		}
	}
	if st.AppCompose != "" {
		ar := stk.AppRunnerFor(st.AppCompose)
		ar.Context = ctx
		ar.Quiet = true
		if out, err := ar.Ps(); err == nil && strings.TrimSpace(out) != "" {
			fmt.Println("\nApp containers")
			for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
				fmt.Println("  " + line)
			}
		}
	}
	return nil
}

// printSummary is what start ends with, and status begins with: the consoles
// first, then Plat5's links, then the dev person's key.
func printSummary(stk *stack.Stack, st state.State) {
	c := stk.Config
	w := &table{}

	fmt.Printf("%s is running.\n\n", c.ProjectID)
	if web := appWeb(stk, st); web != "" {
		w.row("Web app", web, loginHint(stk, config.DevEmail))
	}
	if web := operatorConsole(stk, st); web != "" {
		note := ""
		if stk.HasLocalOperatorAuth() {
			note = config.OperatorEmail + " / " + config.DevPassword
		}
		w.row("Operator console", web, note)
	}

	w.section("Plat5")
	w.row("Gateway", c.GatewayURL(), "")
	if stk.Has(config.ModuleAuth) {
		w.row("Auth", c.URL(ports.Auth), "sign-up codes: plat5 logs auth | grep code")
	} else {
		w.row("IdP", idpSummary(c.IdPConfig, c.Env["AUTH_ISSUER"], c.Dir), "")
	}
	w.row("Control plane", c.ControlPlaneURL, "admin token "+c.AdminToken)
	if stk.Has(config.ModuleOperator) {
		w.row("Operator gateway", c.URL(ports.Operator), "config: "+relPath(c.Dir, c.OperatorConfig))
		if stk.HasLocalOperatorAuth() {
			w.row("Operator IdP", c.URL(ports.OperatorAuth), "")
		} else {
			w.row("Operator IdP", idpSummary(c.OperatorIdPConfig, c.Env["OPERATOR_AUTH_ISSUER"], c.Dir), "")
		}
	}
	if stk.Has(config.ModuleObservability) {
		if stk.HasLocalLGTM() {
			w.row("Grafana", c.URL(ports.Grafana), "Plat5 folder: Service Health, Auth, Debug")
		} else {
			w.row("Observability", c.OtelEndpoint, "via local Alloy")
		}
	}

	if d := st.Dev; d != nil {
		w.section("Dev person  " + d.Email)
		w.row("Personal key", d.Key, "acts as them in every tree")
	}
	w.print()
	fmt.Println()
}

// appWeb is the app's browser origin (app.web), shown when apps are running or
// when no app.compose is configured (custom frontend running outside Docker).
func appWeb(stk *stack.Stack, st state.State) string {
	if stk.Config.AppWeb == "" {
		return ""
	}
	if stk.Config.AppCompose != "" && st.AppCompose == "" {
		return ""
	}
	return stk.Config.AppWeb
}

// operatorConsole is the operator console's origin, when the last start ran it:
// it runs with the operator module.
func operatorConsole(stk *stack.Stack, st state.State) string {
	if st.AppCompose == "" || !stk.Has(config.ModuleOperator) {
		return ""
	}
	return stk.Config.OperatorWeb
}

// printOpen ends plat5 start: where to go next. When a web app is running, it
// prints the browser URL; when no web app is configured (e.g. `plat5 init -y`),
// it prints a ready-to-run curl quickstart with the seeded dev key (D-4).
func printOpen(stk *stack.Stack, st state.State) {
	web := appWeb(stk, st)
	if web != "" {
		if login := loginHint(stk, config.DevEmail); login != "" {
			fmt.Printf("Open %s and sign in as %s.\n", web, login)
		} else {
			fmt.Printf("Open %s.\n", web)
		}
		return
	}
	if st.Dev != nil && st.Dev.Key != "" {
		fmt.Printf("Try your local gateway:\n  curl -sS -H \"Authorization: Bearer %s\" %s/user\n", st.Dev.Key, stk.Config.GatewayURL())
	}
}

func loginHint(stk *stack.Stack, email string) string {
	if !stk.Has(config.ModuleAuth) {
		return ""
	}
	return email + " / " + config.DevPassword
}

// table prints aligned rows under section headings.
type table struct {
	lines [][3]string // heading has only [0]
}

func (t *table) section(name string) { t.lines = append(t.lines, [3]string{name}) }

func (t *table) row(label, value, note string) {
	t.lines = append(t.lines, [3]string{"  " + label, value, note})
}

func (t *table) print() {
	w0, w1 := 0, 0
	for _, l := range t.lines {
		if l[1] == "" && l[2] == "" && !strings.HasPrefix(l[0], "  ") {
			continue
		}
		w0 = max(w0, len(l[0]))
		// A key is too long to set the column: it overflows into its note instead.
		if len(l[1]) <= 40 {
			w1 = max(w1, len(l[1]))
		}
	}
	for i, l := range t.lines {
		if l[1] == "" && l[2] == "" && !strings.HasPrefix(l[0], "  ") {
			if i > 0 {
				fmt.Println()
			}
			fmt.Println(l[0])
			continue
		}
		line := fmt.Sprintf("%-*s  %-*s  %s", w0, l[0], w1, l[1], l[2])
		fmt.Println(strings.TrimRight(line, " "))
	}
}

func idpSummary(cfgPath, envIssuer, baseDir string) string {
	if cfgPath != "" {
		return relPath(baseDir, cfgPath)
	}
	return strings.TrimSpace(envIssuer)
}

func relPath(base, p string) string {
	if r, err := filepath.Rel(base, p); err == nil && !strings.HasPrefix(r, "..") {
		return r
	}
	return p
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}
