package cmd

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/plat5dev/cli/internal/compose"
	"github.com/plat5dev/cli/internal/config"
	"github.com/plat5dev/cli/internal/controlplane"
	"github.com/plat5dev/cli/internal/ports"
	"github.com/plat5dev/cli/internal/stack"
	plat5proj "github.com/plat5dev/plat5/pkg/config/project"
	"github.com/spf13/cobra"
)

func newDoctorCmd() *cobra.Command {
	cpFlags := &controlPlaneFlags{}
	cmd := &cobra.Command{
		Use:   "doctor",
		Short: "Check Docker, plat5.local.yml, plat5.yml, and ports",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runDoctor(cmd.Context(), cpFlags)
		},
	}
	cpFlags.addFlags(cmd)
	return cmd
}

func runDoctor(ctx context.Context, cpFlags *controlPlaneFlags) error {
	if ctx == nil {
		ctx = context.Background()
	}
	failed := false
	check := func(name string, err error) {
		if err != nil {
			fmt.Printf("✗ %s: %v\n", name, err)
			failed = true
			return
		}
		fmt.Printf("✓ %s\n", name)
	}

	check("docker", compose.DockerAvailable())

	cfg, err := loadConfig()
	if err != nil {
		check(config.FileName, err)
		return doctorExit(failed)
	}
	check(config.FileName+" "+cfg.Path, nil)
	if _, err := loadOwned(cfg); err != nil {
		check("project_id "+cfg.ProjectID, err)
	} else {
		check("project_id "+cfg.ProjectID+": this folder's", nil)
	}

	stk, err := stack.New(cfg, nil)
	if err != nil {
		check("modules", err)
		return doctorExit(failed)
	}
	check("modules: core "+strings.Join(stk.Modules, " "), nil)
	for _, k := range cfg.NeededVersions() {
		if src := cfg.Source[k]; src != "" {
			fmt.Printf("· %s: built from %s\n", k, src)
			continue
		}
		fmt.Printf("· %s: %s\n", k, cfg.Versions[k])
	}
	if cfg.InfraCompose != "" {
		check("infra.compose", config.CheckFile("infra.compose", cfg.InfraCompose))
	}
	check("app.compose", config.CheckFile("app.compose", cfg.AppCompose))
	if cfg.EnvFile != "" {
		checkEnvFileGitIgnored(cfg.Dir, cfg.EnvFile)
	}
	if cfg.IdPConfig != "" {
		_, err := cfg.LoadIdPConfig()
		check("idp_config", err)
	}
	if stk.Has(config.ModuleOperator) {
		check("operator.config", stk.CheckOperator())
		if cfg.OperatorIdPConfig != "" {
			_, err := cfg.LoadOperatorIdPConfig()
			check("operator_idp_config", err)
		}
	}
	if conf, err := plat5proj.Load(cfg.ConfigPath); err != nil {
		check(config.ConfigFileName, err)
	} else if checked, problems, err := conf.Validate(); err != nil {
		check(config.ConfigFileName, err)
	} else if len(problems) > 0 {
		fmt.Printf("✗ %s (%d validation error(s)):\n", config.ConfigFileName, len(problems))
		for _, p := range problems {
			fmt.Printf("    %s\n", p)
		}
		failed = true
	} else {
		check(fmt.Sprintf("%s: %d services", config.ConfigFileName, len(checked.Services)), nil)
	}

	running := compose.Running(cfg.ComposeProject)
	owned := compose.PublishedPorts(cfg.ComposeProject)
	if busy := ports.Busy(stk.Ports(), func(p int) bool { return owned[p] }); len(busy) > 0 {
		check("ports", fmt.Errorf("in use: %s%s", strings.Join(busy, ", "), portHolders(stk.Ports(), cfg.ComposeProject)))
	} else {
		check("ports free", nil)
	}
	// The operator console's port is its compose file's: free before a start,
	// its own once running.
	if p := originPort(cfg.OperatorWeb); stk.RunsOperatorConsole() && p > 0 && !running {
		if ports.Free(p) {
			check(fmt.Sprintf("operator console port %d free", p), nil)
		} else {
			check("operator console port", fmt.Errorf("%d (%s) in use", p, cfg.OperatorWeb))
		}
	}

	cp, probe, cpErr := resolveDoctorControlPlane(ctx, cfg, cpFlags, running)
	if !probe {
		fmt.Println("· not running (plat5 start)")
	} else if cpErr != nil {
		check("control plane auth", cpErr)
	} else if cp.ReadyContext(ctx) {
		check("control plane "+cp.BaseURL, nil)
	} else {
		check("control plane "+cp.BaseURL, doctorControlPlaneNotReadyErr(cp.BaseURL))
	}
	return doctorExit(failed)
}

// resolveDoctorControlPlane selects the control plane client for `plat5 doctor`.
// When --control-plane-url is not explicitly passed, doctor probes the local
// project's control plane directly from plat5.local.yml (when running) instead
// of inheriting a remote PLAT5_CONTROL_PLANE_URL from the shell.
func resolveDoctorControlPlane(ctx context.Context, cfg config.Resolved, cpFlags *controlPlaneFlags, running bool) (*controlplane.Client, bool, error) {
	if cpFlags != nil && strings.TrimSpace(cpFlags.url) != "" {
		cp, err := cpFlags.resolveClient(ctx)
		return cp, true, err
	}
	if !running {
		return nil, false, nil
	}
	return controlplane.New(strings.TrimRight(cfg.ControlPlaneURL, "/"), cfg.AdminToken), true, nil
}

func doctorControlPlaneNotReadyErr(baseURL string) error {
	if config.IsLoopbackURL(baseURL) {
		return errors.New("not ready (plat5 logs control-plane)")
	}
	return errors.New("not ready")
}

func doctorExit(failed bool) error {
	if failed {
		return errors.New("doctor found problems")
	}
	return nil
}

// checkEnvFileGitIgnored warns when a local secrets file lives inside a git
// worktree and is not covered by .gitignore. Files outside the repo are skipped.
func checkEnvFileGitIgnored(dir, envFile string) {
	if _, err := exec.LookPath("git"); err != nil {
		return
	}
	topOut, err := exec.Command("git", "-C", dir, "rev-parse", "--show-toplevel").Output()
	if err != nil {
		return
	}
	repoRoot := strings.TrimSpace(string(topOut))
	if repoRoot == "" {
		return
	}
	if realRoot, err := filepath.EvalSymlinks(repoRoot); err == nil {
		repoRoot = realRoot
	}
	absEnv, err := filepath.Abs(envFile)
	if err != nil {
		return
	}
	if realEnv, err := filepath.EvalSymlinks(absEnv); err == nil {
		absEnv = realEnv
	}
	rel, err := filepath.Rel(repoRoot, absEnv)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		// Secret file lives outside the git repository — nothing to check in .gitignore.
		return
	}
	if err := exec.Command("git", "-C", repoRoot, "check-ignore", "-q", "--", rel).Run(); err != nil {
		fmt.Printf("! %s is not in .gitignore (local secrets should never be committed)\n", relPath(dir, envFile))
	} else {
		fmt.Printf("✓ %s ignored by git\n", relPath(dir, envFile))
	}
}

// originPort is an origin's port, or 0.
func originPort(origin string) int {
	u, err := url.Parse(origin)
	if err != nil || u.Port() == "" {
		return 0
	}
	p, _ := strconv.Atoi(u.Port())
	return p
}
