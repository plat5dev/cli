// Package stack is a project's local stack as one compose project: Plat5 (core)
// and the modules plat5.local.yml turns on, from the compose files embedded in the CLI.
// It owns the compose env, the generated override, and the app's own compose.
package stack

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/plat5dev/cli/internal/bundle"
	"github.com/plat5dev/cli/internal/compose"
	"github.com/plat5dev/cli/internal/config"
	"github.com/plat5dev/cli/internal/fsutil"
	"github.com/plat5dev/cli/internal/ports"
	"github.com/plat5dev/cli/internal/state"
	"gopkg.in/yaml.v3"
)

const (
	themeContainerPath       = "/config/theme.json"
	authClientsContainerPath = "/config/auth-clients.json"
	idpConfigContainerPath   = "/config/idp.yml"
	operatorConfigPath       = "/etc/operator/operator.yml"
)

// Stack is one project's local stack.
type Stack struct {
	Config config.Resolved
	// Modules is what this stack runs beside core: plat5.local.yml's, minus start -x.
	Modules []string
	// Dir is where the compose files are written (the project's state dir).
	Dir string
	// OnHost is the app's service names the gateway reaches on your machine:
	// with plat5 start -x app, each maps to host-gateway.
	OnHost []string
	// NoBuild skips building source: images by emitting pull_policy: never
	// instead of pull_policy: build in override.yml.
	NoBuild bool
}

// New is the stack for cfg, without the excluded modules.
func New(cfg config.Resolved, exclude []string) (*Stack, error) {
	for _, x := range exclude {
		if !isModule(x) {
			return nil, fmt.Errorf("-x %s: unknown module (want %s)", x, strings.Join(config.Modules, ", "))
		}
	}
	var mods []string
	for _, m := range config.Modules {
		if cfg.Modules[m] && !contains(exclude, m) {
			mods = append(mods, m)
		}
	}
	if !contains(mods, config.ModuleAuth) && !cfg.HasExternalIdP() {
		return nil, fmt.Errorf("-x auth: the gateway needs an IdP; set idp_config: in %s (or AUTH_ISSUER and AUTH_ALLOWED_AUDIENCES in %s) and turn modules.auth off", config.FileName, config.DefaultEnvFile)
	}
	dir, err := state.Dir(cfg.ProjectID)
	if err != nil {
		return nil, err
	}
	return &Stack{Config: cfg, Modules: mods, Dir: filepath.Join(dir, "stack")}, nil
}

// Has reports whether the stack runs a module.
func (s *Stack) Has(module string) bool { return contains(s.Modules, module) }

// HasLocalOperatorAuth reports whether the stack runs the embedded operator-auth
// container.
func (s *Stack) HasLocalOperatorAuth() bool {
	return s.Has(config.ModuleOperator) && s.Config.OperatorLocalAuth && s.Config.OperatorIdPConfig == ""
}

// HasLocalLGTM reports whether the stack runs the embedded Grafana/LGTM container.
func (s *Stack) HasLocalLGTM() bool {
	return s.Has(config.ModuleObservability) && s.Config.ObservabilityMode != config.ObservabilityAlloyOnly
}

// UsesMultiClientAuthFile reports whether local Plat5 Auth must be configured
// via AUTH_CLIENTS_FILE because more than one client is declared (C4-1).
func (s *Stack) UsesMultiClientAuthFile() bool {
	return s.Has(config.ModuleAuth) && len(s.Config.AuthClients()) > 1
}

// Prepare writes the compose files, generated client/theme files, and override.yml
// for this run inside the 0700 project state directory.
func (s *Stack) Prepare() error {
	if err := os.MkdirAll(filepath.Dir(s.Dir), 0o700); err != nil {
		return fmt.Errorf("create state dir: %w", err)
	}
	_ = os.Chmod(filepath.Dir(s.Dir), 0o700)
	if err := bundle.Materialize(s.Dir); err != nil {
		return fmt.Errorf("write compose files: %w", err)
	}
	if err := config.CheckFile("auth.theme_file", s.Config.Auth.ThemeFile); err != nil {
		return err
	}
	if !s.Has(config.ModuleAuth) && s.Config.IdPConfig != "" {
		if err := config.CheckFile("idp_config", s.Config.IdPConfig); err != nil {
			return err
		}
		if _, err := s.Config.LoadIdPConfig(); err != nil {
			return err
		}
	}
	if s.Has(config.ModuleOperator) && s.Config.OperatorIdPConfig != "" {
		if err := config.CheckFile("operator_idp_config", s.Config.OperatorIdPConfig); err != nil {
			return err
		}
		if _, err := s.Config.LoadOperatorIdPConfig(); err != nil {
			return err
		}
	}
	for _, p := range s.Config.ComposeOverrides {
		if err := config.CheckFile("compose_overrides", p); err != nil {
			return err
		}
	}
	if s.Has(config.ModuleAuth) && s.Config.Auth.ThemeFile == "" {
		if err := writeTheme(filepath.Join(s.Dir, "auth-theme.json"), s.authTitle(), customerPlane); err != nil {
			return err
		}
	}
	if s.UsesMultiClientAuthFile() {
		if err := writeAuthClientsFile(filepath.Join(s.Dir, "auth-clients.json"), s.Config); err != nil {
			return err
		}
	}
	if s.HasLocalOperatorAuth() {
		if err := writeTheme(filepath.Join(s.Dir, "operator-auth-theme.json"), s.operatorAuthTitle(), operatorPlane); err != nil {
			return err
		}
	}
	overrideYAML, err := s.override()
	if err != nil {
		return fmt.Errorf("build compose override: %w", err)
	}
	overridePath := filepath.Join(s.Dir, "override.yml")
	return fsutil.WriteFileAtomic(overridePath, []byte(overrideYAML), 0o600)
}

// Runner is docker compose for the stack.
func (s *Stack) Runner() compose.Runner {
	files := []string{bundle.Files["core"], bundle.DBInitFile}
	for _, m := range s.Modules {
		switch m {
		case config.ModuleObservability:
			if s.Config.ObservabilityMode == config.ObservabilityAlloyOnly {
				files = append(files, bundle.AlloyFile)
			} else {
				files = append(files, bundle.Files[m])
			}
		case config.ModuleOperator:
			files = append(files, bundle.Files[m])
			if s.HasLocalOperatorAuth() {
				files = append(files, bundle.OperatorAuthFile)
			}
		default:
			files = append(files, bundle.Files[m])
		}
	}
	files = append(files, "override.yml")
	files = append(files, s.Config.ComposeOverrides...)
	return compose.Runner{Dir: s.Dir, ProjectName: s.Config.ComposeProject, Files: files, Env: s.Env()}
}

// ReadOnlyRunner returns a compose.Runner for read/teardown commands (logs,
// status, stop, reset) without calling Prepare or mutating override.yml.
// Only compose files already present on disk are passed; if the state dir has
// not been materialized yet, it falls back to a project-name-only runner.
func (s *Stack) ReadOnlyRunner() compose.Runner {
	base := s.Runner()
	corePath := filepath.Join(s.Dir, bundle.Files["core"])
	if _, err := os.Stat(corePath); err != nil {
		return compose.Runner{ProjectName: s.Config.ComposeProject, Env: s.Env()}
	}
	var existing []string
	for _, f := range base.Files {
		check := f
		if !filepath.IsAbs(check) {
			check = filepath.Join(s.Dir, check)
		}
		if _, err := os.Stat(check); err == nil {
			existing = append(existing, f)
		}
	}
	if len(existing) == 0 {
		return compose.Runner{ProjectName: s.Config.ComposeProject, Env: s.Env()}
	}
	base.Files = existing
	return base
}

// InfraRunner is docker compose for the project's infra.compose file, or nil when none.
func (s *Stack) InfraRunner() *compose.Runner {
	if s.Config.InfraCompose == "" {
		return nil
	}
	r := s.InfraRunnerFor(s.Config.InfraCompose)
	return &r
}

// InfraRunnerFor is docker compose for an infra compose file, using InfraEnv() (C4-5).
func (s *Stack) InfraRunnerFor(file string) compose.Runner {
	return compose.Runner{
		Dir:         filepath.Dir(file),
		ProjectName: s.Config.InfraComposeProject,
		Files:       []string{file},
		Env:         s.InfraEnv(),
		StripEnv:    InfraStrippedSecrets(),
	}
}

// AppRunner is docker compose for the app's own file, or nil when there is none.
func (s *Stack) AppRunner() *compose.Runner {
	if s.Config.AppCompose == "" {
		return nil
	}
	r := s.AppRunnerFor(s.Config.AppCompose)
	return &r
}

// AppRunnerFor is docker compose for an app compose file, using isolated AppEnv() (C4-5).
func (s *Stack) AppRunnerFor(file string) compose.Runner {
	return compose.Runner{
		Dir:         filepath.Dir(file),
		ProjectName: s.Config.AppComposeProject,
		Files:       []string{file},
		Env:         s.AppEnv(),
		StripEnv:    AppStrippedSecrets(),
	}
}

// Ports is the host ports the stack publishes.
func (s *Stack) Ports() map[ports.Name]int {
	want := map[ports.Name]int{
		ports.Gateway:      s.Config.Ports[ports.Gateway],
		ports.ControlPlane: s.Config.Ports[ports.ControlPlane],
	}
	add := func(names ...ports.Name) {
		for _, n := range names {
			want[n] = s.Config.Ports[n]
		}
	}
	if s.Has(config.ModuleAuth) {
		add(ports.Auth)
	}
	if s.Has(config.ModuleObservability) {
		if s.HasLocalLGTM() {
			add(ports.Grafana)
		}
		add(ports.OTLPGRPC, ports.OTLPHTTP)
	}
	if s.Has(config.ModuleOperator) {
		add(ports.Operator)
		if s.HasLocalOperatorAuth() {
			add(ports.OperatorAuth)
		}
	}
	return want
}

// CheckOperator says whether the project has what the operator module runs.
func (s *Stack) CheckOperator() error {
	if !s.Has(config.ModuleOperator) {
		return nil
	}
	c := s.Config
	if c.OperatorConfig == "" {
		return fmt.Errorf("operator.config: the operator gateway's config file is required with the operator module (plat5 init writes operator.yml); or turn modules.operator off")
	}
	if err := config.CheckFile("operator.config", c.OperatorConfig); err != nil {
		return err
	}
	if err := checkOperatorConfigYAML(c.OperatorConfig); err != nil {
		return fmt.Errorf("operator.config (%s): %w", c.OperatorConfig, err)
	}
	return config.CheckFile("operator.console.compose", c.OperatorConsole)
}

func checkOperatorConfigYAML(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var doc map[string]any
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return err
	}
	if _, hasCP := doc["control_plane"]; hasCP {
		return fmt.Errorf("control_plane: was removed from portable operator.yml; set CONTROL_PLANE_URL in environment instead")
	}
	if rawAuthz, ok := doc["authorizer"].(map[string]any); ok {
		for _, removed := range []string{"url", "timeout", "token_env"} {
			if _, exists := rawAuthz[removed]; exists {
				return fmt.Errorf("authorizer.%s was removed from portable operator.yml; set OPERATOR_AUTHORIZER_URL / OPERATOR_AUTHORIZER_TIMEOUT / OPERATOR_AUTHORIZER_TOKEN in %s", removed, config.DefaultEnvFile)
			}
		}
	}
	if raw, ok := doc["services"]; ok && raw != nil {
		services, ok := raw.(map[string]any)
		if !ok {
			return fmt.Errorf("services must be a mapping")
		}
		for name, entry := range services {
			if _, ok := entry.(map[string]any); !ok {
				return fmt.Errorf("services.%s must be a mapping", name)
			}
		}
	}
	return nil
}

// OperatorConfigChanged reports whether operator.yml differs from the
// hash written to override.yml on the previous start.
func (s *Stack) OperatorConfigChanged() bool {
	if !s.Has(config.ModuleOperator) || s.Config.OperatorConfig == "" {
		return false
	}
	prev, err := os.ReadFile(filepath.Join(s.Dir, "override.yml"))
	if err != nil {
		return false
	}
	const key = "dev.plat5.operator-config-sha256: "
	_, rest, ok := strings.Cut(string(prev), key)
	if !ok {
		return false
	}
	line, _, _ := strings.Cut(rest, "\n")
	oldHash := strings.Trim(strings.TrimSpace(line), `"'`)
	data, err := os.ReadFile(s.Config.OperatorConfig)
	if err != nil {
		return false
	}
	newHash := fmt.Sprintf("%x", sha256.Sum256(data))
	return oldHash != "" && oldHash != newHash
}

// RunsOperatorConsole reports whether start runs the operator console.
func (s *Stack) RunsOperatorConsole() bool {
	return s.Has(config.ModuleOperator) && s.Config.OperatorConsole != ""
}

// SkippedAppServices is the app's services start leaves out this run.
func (s *Stack) SkippedAppServices() ([]string, error) {
	c := s.Config
	if c.OperatorConsole == "" || s.Has(config.ModuleOperator) {
		return nil, nil
	}
	if _, err := os.Stat(c.OperatorConsole); err != nil {
		return nil, nil
	}
	r := s.AppRunnerFor(c.OperatorConsole)
	networks, err := r.ServiceNetworks()
	if err != nil {
		return nil, fmt.Errorf("the operator console (operator.console.compose): %w", err)
	}
	out := make([]string, 0, len(networks))
	for name := range networks {
		out = append(out, name)
	}
	sort.Strings(out)
	return out, nil
}

// OtelEndpoint is where Plat5's containers send telemetry.
func (s *Stack) OtelEndpoint() string {
	if s.Has(config.ModuleObservability) {
		return "http://alloy:4318"
	}
	return s.Config.OtelEndpoint
}

// Builds reports whether start must build images (some module is from source).
func (s *Stack) Builds() bool { return len(s.sourceBuilds()) > 0 }

func (s *Stack) authTitle() string         { return s.Config.ProjectID }
func (s *Stack) operatorAuthTitle() string { return s.Config.ProjectID + " operator" }

func isModule(m string) bool { return contains(config.Modules, m) }

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}
