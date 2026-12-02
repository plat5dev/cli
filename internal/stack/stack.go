// Package stack is a project's local stack as one compose project: Plat5 (core)
// and the modules plat5.local.yml turns on, from the compose files embedded in the CLI.
// It owns the compose env, the generated override, and the app's own compose.
package stack

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/plat5dev/cli/internal/bundle"
	"github.com/plat5dev/cli/internal/compose"
	"github.com/plat5dev/cli/internal/config"
	"github.com/plat5dev/cli/internal/ports"
	"github.com/plat5dev/cli/internal/state"
	"gopkg.in/yaml.v3"
)

// themeContainerPath is where the override mounts the sign-in theme.
const themeContainerPath = "/config/theme.json"

// idpConfigContainerPath is where the override mounts IDP_CONFIG_FILE (idp.yml).
const idpConfigContainerPath = "/config/idp.yml"

// operatorConfigPath is where the override mounts operator.yml, the
// operator gateway's CONFIG_FILE.
const operatorConfigPath = "/etc/operator/operator.yml"

// Stack is one project's local stack.
type Stack struct {
	Config config.Resolved
	// Modules is what this stack runs beside core: plat5.local.yml's, minus start -x.
	Modules []string
	// Dir is where the compose files are written (the project's state dir).
	Dir string
	// OnHost is the app's service names the gateway reaches on your machine:
	// with plat5 start -x app, each maps to host-gateway, so a service file's
	// url (http://api:3000) works whether the app runs in Docker or not.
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
// container (false when operator is off, operator.auth is false, or
// operator_idp_config configures an external IdP).
func (s *Stack) HasLocalOperatorAuth() bool {
	return s.Has(config.ModuleOperator) && s.Config.OperatorLocalAuth && s.Config.OperatorIdPConfig == ""
}

// HasLocalLGTM reports whether the stack runs the embedded Grafana/LGTM container
// (false when observability is off or observability.mode is alloy-only).
func (s *Stack) HasLocalLGTM() bool {
	return s.Has(config.ModuleObservability) && s.Config.ObservabilityMode != config.ObservabilityAlloyOnly
}

// Prepare writes the compose files and the override for this run.
func (s *Stack) Prepare() error {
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
	if s.HasLocalOperatorAuth() {
		if err := writeTheme(filepath.Join(s.Dir, "operator-auth-theme.json"), s.operatorAuthTitle(), operatorPlane); err != nil {
			return err
		}
	}
	overridePath := filepath.Join(s.Dir, "override.yml")
	if err := os.WriteFile(overridePath, []byte(s.override()), 0o600); err != nil {
		return err
	}
	return os.Chmod(overridePath, 0o600)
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

// InfraRunner is docker compose for the project's infra.compose file, or nil when none.
func (s *Stack) InfraRunner() *compose.Runner {
	if s.Config.InfraCompose == "" {
		return nil
	}
	r := s.InfraRunnerFor(s.Config.InfraCompose)
	return &r
}

// InfraRunnerFor is docker compose for an infra compose file.
func (s *Stack) InfraRunnerFor(file string) compose.Runner {
	return compose.Runner{
		Dir:         filepath.Dir(file),
		ProjectName: s.Config.InfraComposeProject,
		Files:       []string{file},
		Env:         s.AppEnv(),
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

// AppRunnerFor is docker compose for an app compose file: plat5.local.yml's, or
// the one an earlier start ran.
func (s *Stack) AppRunnerFor(file string) compose.Runner {
	return compose.Runner{
		Dir:         filepath.Dir(file),
		ProjectName: s.Config.AppComposeProject,
		Files:       []string{file},
		Env:         s.AppEnv(),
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

// CheckOperator says whether the project has what the operator module runs: the
// portable operator.yml config file and the operator console compose file if set.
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
// hash written to override.yml on the previous start. False on a fresh stack.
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
	oldHash := strings.Trim(strings.TrimSpace(line), `"`)
	data, err := os.ReadFile(s.Config.OperatorConfig)
	if err != nil {
		return false
	}
	newHash := fmt.Sprintf("%x", sha256.Sum256(data))
	return oldHash != "" && oldHash != newHash
}

// RunsOperatorConsole reports whether start runs the operator console: the
// module is on for this run and the project has one.
func (s *Stack) RunsOperatorConsole() bool {
	return s.Has(config.ModuleOperator) && s.Config.OperatorConsole != ""
}

// SkippedAppServices is the app's services start leaves out this run: the
// operator console's, which the app's compose file includes, when the operator
// module doesn't run.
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

// OtelEndpoint is where Plat5's containers send telemetry: local Alloy when the
// observability module is on (local LGTM or alloy-only), else otel.endpoint, else nowhere.
func (s *Stack) OtelEndpoint() string {
	if s.Has(config.ModuleObservability) {
		return "http://alloy:4318"
	}
	return s.Config.OtelEndpoint
}

// Env is the compose interpolation env for the stack's files.
func (s *Stack) Env() []string {
	c := s.Config
	env := map[string]string{}
	// Seed with .env.local entries first so standard container env vars
	// (SECRET_BRAND, AUTHORIZER_*, OPERATOR_AUTHORIZER_*, AUDIT_MODE, etc.)
	// flow straight into containers without a bespoke local YAML mirror.
	for k, v := range c.Env {
		if pv, ok := os.LookupEnv(k); ok && pv != "" {
			env[k] = pv
		} else {
			env[k] = v
		}
	}
	if strings.TrimSpace(env["SECRET_BRAND"]) == "" {
		env["SECRET_BRAND"] = config.DefaultSecretBrand
	}
	for k, v := range map[string]string{
		"ADMIN_TOKEN":                 c.AdminToken,
		"OTEL_EXPORTER_OTLP_ENDPOINT": s.OtelEndpoint(),

		"AUTH_DISPLAY_NAME":  s.authTitle(),
		"AUTH_CLIENTS":       strings.Join(c.AuthClients(), ","),
		"AUTH_ORIGINS":       strings.Join(c.AuthOrigins(), ","),
		"AUTH_REDIRECT_URIS": strings.Join(c.AuthRedirectURIs(), ","),
		"AUTH_DEV_USERS":     config.DevEmail + ":" + config.DevPassword,

		"OPERATOR_AUTH_DISPLAY_NAME": s.operatorAuthTitle(),
		"OPERATOR_ORIGINS":           strings.Join(c.OperatorOrigins(), ","),
		"OPERATOR_REDIRECT_URIS":     strings.Join(c.OperatorRedirectURIs(), ","),
		"OPERATOR_DEV_USERS":         config.OperatorEmail + ":" + config.DevPassword,

		"CORS_ALLOWED_ORIGINS": strings.Join(c.GatewayCORSOrigins(), ","),
	} {
		env[k] = v
	}

	// Remote OTLP endpoint and headers for alloy-only mode.
	if s.Has(config.ModuleObservability) && c.ObservabilityMode == config.ObservabilityAlloyOnly {
		env["REMOTE_OTLP_ENDPOINT"] = c.OtelEndpoint
		remoteHeaders := map[string]string{}
		for k, v := range c.OtelHeaders {
			remoteHeaders[k] = v
		}
		if raw, err := json.Marshal(remoteHeaders); err == nil {
			env["REMOTE_OTLP_HEADERS_JSON"] = string(raw)
		}
	}

	for key, name := range map[string]string{
		config.VersionPlat5:    "PLAT5_VERSION",
		config.VersionAuth:     "AUTH_VERSION",
		config.VersionOperator: "OPERATOR_VERSION",
	} {
		v := c.Versions[key]
		if c.Source[key] != "" {
			v = "source"
		}
		env[name] = v
	}
	for _, n := range ports.Names() {
		env[strings.ToUpper(string(n))+"_PORT"] = fmt.Sprint(c.Ports[n])
	}
	return sortedEnv(env)
}

// AppEnv is what the app's compose file can use: where Plat5 is, for the browser
// and for containers.
func (s *Stack) AppEnv() []string {
	c := s.Config
	env := map[string]string{}
	for k, v := range c.Env {
		if pv, ok := os.LookupEnv(k); ok && pv != "" {
			env[k] = pv
		} else {
			env[k] = v
		}
	}
	setDefault := func(k, v string) {
		if strings.TrimSpace(env[k]) == "" {
			env[k] = v
		}
	}

	otel := c.OtelEndpoint
	otelHeaders := c.OtelHeadersEnv()
	if s.Has(config.ModuleObservability) {
		otel = fmt.Sprintf("http://host.docker.internal:%d", c.Ports[ports.OTLPHTTP])
		otelHeaders = ""
	}
	env["PLAT5_GATEWAY_URL"] = c.GatewayURL()
	env["OTEL_EXPORTER_OTLP_ENDPOINT"] = otel
	env["OTEL_EXPORTER_OTLP_HEADERS"] = otelHeaders
	env["PLAT5_OPERATOR_URL"] = c.URL(ports.Operator)

	if s.Has(config.ModuleAuth) {
		env["PLAT5_AUTH_URL"] = c.URL(ports.Auth)
		env["PLAT5_AUTH_CLIENT_ID"] = config.DefaultAuthClient
		env["PLAT5_AUTH_AUDIENCE"] = ""
		env["PLAT5_AUTH_SUBJECT_CLAIM"] = "sub"
	} else {
		var issuer, aud, subClaim string
		if idpCfg, err := c.LoadIdPConfig(); err == nil && idpCfg != nil && len(idpCfg.Issuers) > 0 {
			iss := idpCfg.Issuers[0]
			issuer = iss.Issuer
			aud = firstNonWildcard(iss.Audiences)
			subClaim = iss.EffectiveSubjectClaim()
		} else {
			issuer = strings.TrimSpace(c.Env["AUTH_ISSUER"])
			aud = firstNonWildcard(splitCSV(c.Env["AUTH_ALLOWED_AUDIENCES"]))
			subClaim = firstNonEmpty(strings.TrimSpace(c.Env["AUTH_SUBJECT_CLAIM"]), "sub")
		}
		setDefault("PLAT5_AUTH_URL", issuer)
		setDefault("PLAT5_AUTH_CLIENT_ID", "")
		setDefault("PLAT5_AUTH_AUDIENCE", aud)
		setDefault("PLAT5_AUTH_SUBJECT_CLAIM", subClaim)
	}

	if s.HasLocalOperatorAuth() {
		env["PLAT5_OPERATOR_AUTH_URL"] = c.URL(ports.OperatorAuth)
		env["PLAT5_OPERATOR_CLIENT_ID"] = config.OperatorClient
		env["PLAT5_OPERATOR_AUDIENCE"] = ""
	} else if s.Has(config.ModuleOperator) {
		var issuer, aud string
		if opCfg, err := c.LoadOperatorIdPConfig(); err == nil && opCfg != nil && len(opCfg.Issuers) > 0 {
			iss := opCfg.Issuers[0]
			issuer = iss.Issuer
			aud = firstNonWildcard(iss.Audiences)
		} else {
			issuer = strings.TrimSpace(c.Env["OPERATOR_AUTH_ISSUER"])
			aud = firstNonWildcard(splitCSV(c.Env["OPERATOR_AUTH_AUDIENCES"]))
		}
		setDefault("PLAT5_OPERATOR_AUTH_URL", issuer)
		setDefault("PLAT5_OPERATOR_CLIENT_ID", "")
		setDefault("PLAT5_OPERATOR_AUDIENCE", aud)
	} else {
		env["PLAT5_OPERATOR_AUTH_URL"] = ""
		env["PLAT5_OPERATOR_CLIENT_ID"] = ""
		env["PLAT5_OPERATOR_AUDIENCE"] = ""
	}

	if seed := strings.TrimSpace(c.Env["UPSTREAM_SIGNING_KEY"]); seed != "" {
		if pub := deriveEd25519Pub(seed); pub != "" {
			setDefault("PLAT5_UPSTREAM_SIGNING_PUBLIC_KEY", pub)
		}
	}
	return sortedEnv(env)
}

func deriveEd25519Pub(seedB64 string) string {
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(seedB64))
	if err != nil || len(raw) != ed25519.SeedSize {
		return ""
	}
	priv := ed25519.NewKeyFromSeed(raw)
	pub := priv.Public().(ed25519.PublicKey)
	return base64.RawURLEncoding.EncodeToString(pub)
}

func firstNonWildcard(list []string) string {
	for _, s := range list {
		if s != "" && s != "*" {
			return s
		}
	}
	return ""
}

func splitCSV(raw string) []string {
	var out []string
	for _, part := range strings.Split(raw, ",") {
		if s := strings.TrimSpace(part); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// authTitle is the sign-in page's title: the project's.
func (s *Stack) authTitle() string { return s.Config.ProjectID }

// operatorAuthTitle is the operator IdP's sign-in page title.
func (s *Stack) operatorAuthTitle() string { return s.Config.ProjectID + " operator" }

// svcOverride is what the override sets on one service.
type svcOverride struct {
	env        map[string]string
	labels     map[string]string
	volumes    []string
	extraHosts bool
	// hostAliases are more names for host-gateway.
	hostAliases []string
	build       *sourceBuild
}

// override is the compose override for this run: what the embedded files can't
// say with env alone.
func (s *Stack) override() string {
	c := s.Config
	svcs := map[string]*svcOverride{}
	get := func(name string) *svcOverride {
		if svcs[name] == nil {
			svcs[name] = &svcOverride{env: map[string]string{}, labels: map[string]string{}}
		}
		return svcs[name]
	}
	mount := func(name, host, container string) {
		o := get(name)
		o.volumes = append(o.volumes, host+":"+container+":ro")
	}

	// Gateway IdP wiring: mutually exclusive between IDP_CONFIG_FILE and single-issuer AUTH_*.
	if s.Has(config.ModuleAuth) {
		theme := c.Auth.ThemeFile
		if theme == "" {
			theme = filepath.Join(s.Dir, "auth-theme.json")
		}
		get("auth").env["AUTH_THEME_FILE"] = themeContainerPath
		mount("auth", theme, themeContainerPath)

		gw := get("gateway")
		gw.env["AUTH_ISSUER"] = c.URL(ports.Auth)
		gw.env["AUTH_JWKS_URI"] = "http://auth:5000/.well-known/jwks.json"
		gw.env["AUTH_ALLOWED_AUDIENCES"] = strings.Join(c.AuthClients(), ",")
		gw.env["AUTH_SUBJECT_CLAIM"] = "sub"
		gw.env["AUTH_NAME_CLAIMS"] = config.DefaultIdPNameClaims
		if v := strings.TrimSpace(c.Env["AUTH_SCOPE_CLAIM"]); v != "" {
			gw.env["AUTH_SCOPE_CLAIM"] = v
		}
	} else if c.IdPConfig != "" {
		mount("gateway", c.IdPConfig, idpConfigContainerPath)
		get("gateway").env["IDP_CONFIG_FILE"] = idpConfigContainerPath
		if data, err := os.ReadFile(c.IdPConfig); err == nil {
			get("gateway").labels["dev.plat5.idp-config-sha256"] = fmt.Sprintf("%x", sha256.Sum256(data))
		}
	} else {
		gw := get("gateway")
		for _, k := range []string{
			"AUTH_ISSUER", "AUTH_JWKS_URI", "AUTH_ALLOWED_AUDIENCES",
			"AUTH_SUBJECT_CLAIM", "AUTH_NAME_CLAIMS",
			"AUTH_EMAIL_CLAIM", "AUTH_EMAIL_VERIFIED_CLAIM", "AUTH_TRUST_EMAIL_CLAIM",
			"AUTH_SCOPE_CLAIM",
		} {
			if v, ok := c.Env[k]; ok {
				gw.env[k] = v
			}
		}
	}

	if s.Has(config.ModuleOperator) {
		op := get("operator")
		if s.HasLocalOperatorAuth() {
			get("operator-auth").env["AUTH_THEME_FILE"] = themeContainerPath
			mount("operator-auth", filepath.Join(s.Dir, "operator-auth-theme.json"), themeContainerPath)

			op.env["AUTH_ISSUER"] = c.URL(ports.OperatorAuth)
			op.env["AUTH_JWKS_URI"] = "http://operator-auth:5000/.well-known/jwks.json"
			op.env["AUTH_ALLOWED_AUDIENCES"] = config.OperatorClient
			op.env["AUTH_OPERATOR_ID_CLAIM"] = "sub"
			op.env["AUTH_OPERATOR_EMAIL_CLAIM"] = "email"
		} else if c.OperatorIdPConfig != "" {
			mount("operator", c.OperatorIdPConfig, idpConfigContainerPath)
			op.env["IDP_CONFIG_FILE"] = idpConfigContainerPath
			if data, err := os.ReadFile(c.OperatorIdPConfig); err == nil {
				op.labels["dev.plat5.operator-idp-config-sha256"] = fmt.Sprintf("%x", sha256.Sum256(data))
			}
		} else {
			for envKey, containerKey := range map[string]string{
				"OPERATOR_AUTH_ISSUER":      "AUTH_ISSUER",
				"OPERATOR_AUTH_JWKS_URI":    "AUTH_JWKS_URI",
				"OPERATOR_AUTH_AUDIENCES":   "AUTH_ALLOWED_AUDIENCES",
				"OPERATOR_AUTH_ID_CLAIM":    "AUTH_OPERATOR_ID_CLAIM",
				"OPERATOR_AUTH_EMAIL_CLAIM": "AUTH_OPERATOR_EMAIL_CLAIM",
			} {
				if v := strings.TrimSpace(c.Env[envKey]); v != "" {
					op.env[containerKey] = v
				}
			}
		}

		if c.OperatorConfig != "" {
			mount("operator", c.OperatorConfig, operatorConfigPath)
			// The gateway reads its config at boot: a changed file recreates it.
			if data, err := os.ReadFile(c.OperatorConfig); err == nil {
				op.labels["dev.plat5.operator-config-sha256"] = fmt.Sprintf("%x", sha256.Sum256(data))
			}
		}
	}

	if seed := strings.TrimSpace(c.Env["UPSTREAM_SIGNING_KEY"]); seed != "" {
		get("gateway").env["UPSTREAM_SIGNING_KEY"] = seed
		if s.Has(config.ModuleOperator) {
			get("operator").env["UPSTREAM_SIGNING_KEY"] = seed
		}
	}

	// Pass OTEL_EXPORTER_OTLP_HEADERS directly when not routing through local Alloy.
	if !s.Has(config.ModuleObservability) {
		if hdrs := c.OtelHeadersEnv(); hdrs != "" {
			for _, name := range s.services() {
				get(name).env["OTEL_EXPORTER_OTLP_HEADERS"] = hdrs
			}
		}
	}

	// The app on your machine (-x app): its compose service names reach the host.
	if len(s.OnHost) > 0 {
		get("gateway").hostAliases = append([]string(nil), s.OnHost...)
		sort.Strings(get("gateway").hostAliases)
		if s.Has(config.ModuleOperator) {
			get("operator").hostAliases = append([]string(nil), s.OnHost...)
			sort.Strings(get("operator").hostAliases)
		}
	}
	// A collector on the host: containers need host.docker.internal.
	if config.NeedsHostGateway(c.OtelEndpoint) {
		for _, name := range s.services() {
			get(name).extraHosts = true
		}
	}
	// An external authorizer on the host: gateway and identity need host.docker.internal.
	if config.NeedsHostGateway(c.Env["AUTHORIZER_URL"]) {
		get("gateway").extraHosts = true
		get("identity").extraHosts = true
	}
	// An external operator authorizer or IdP on the host: operator needs host.docker.internal.
	if s.Has(config.ModuleOperator) {
		if config.NeedsHostGateway(c.Env["OPERATOR_AUTHORIZER_URL"]) ||
			config.NeedsHostGateway(c.Env["OPERATOR_AUTH_ISSUER"]) ||
			config.NeedsHostGateway(c.Env["OPERATOR_AUTH_JWKS_URI"]) {
			get("operator").extraHosts = true
		} else if opCfg, err := c.LoadOperatorIdPConfig(); err == nil && opCfg != nil {
			for _, iss := range opCfg.Issuers {
				if config.NeedsHostGateway(iss.Issuer) || config.NeedsHostGateway(iss.JWKSURI) {
					get("operator").extraHosts = true
					break
				}
			}
		}
	}
	for _, sb := range s.sourceBuilds() {
		sb := sb
		get(sb.service).build = &sb
	}

	names := make([]string, 0, len(svcs))
	for n := range svcs {
		names = append(names, n)
	}
	sort.Strings(names)

	var b strings.Builder
	b.WriteString("# Generated by plat5 start. Do not edit.\nservices:")
	if len(names) == 0 {
		b.WriteString(" {}\n")
		return b.String()
	}
	b.WriteString("\n")
	for _, n := range names {
		o := svcs[n]
		fmt.Fprintf(&b, "  %s:\n", n)
		if len(o.env) > 0 {
			b.WriteString("    environment:\n")
			for _, kv := range sortedEnv(o.env) {
				k, v, _ := strings.Cut(kv, "=")
				fmt.Fprintf(&b, "      %s: %q\n", k, escapeComposeDollar(v))
			}
		}
		if len(o.labels) > 0 {
			b.WriteString("    labels:\n")
			for _, kv := range sortedEnv(o.labels) {
				k, v, _ := strings.Cut(kv, "=")
				fmt.Fprintf(&b, "      %s: %q\n", k, v)
			}
		}
		if len(o.volumes) > 0 {
			b.WriteString("    volumes:\n")
			for _, v := range o.volumes {
				fmt.Fprintf(&b, "      - %q\n", v)
			}
		}
		if o.extraHosts || len(o.hostAliases) > 0 {
			b.WriteString("    extra_hosts:\n      - \"host.docker.internal:host-gateway\"\n")
			for _, h := range o.hostAliases {
				fmt.Fprintf(&b, "      - \"%s:host-gateway\"\n", h)
			}
		}
		if sb := o.build; sb != nil {
			fmt.Fprintf(&b, "    image: plat5-source/%s:%s\n", sb.service, c.ProjectID)
			fmt.Fprintf(&b, "    build:\n      context: %q\n", sb.context)
			if sb.target != "" {
				fmt.Fprintf(&b, "      target: %s\n", sb.target)
			}
			if sb.plat5 != "" {
				fmt.Fprintf(&b, "      additional_contexts:\n        plat5: %q\n", sb.plat5)
			}
			if s.NoBuild {
				b.WriteString("    pull_policy: never\n")
			} else {
				b.WriteString("    pull_policy: build\n")
			}
		}
	}
	return b.String()
}

// escapeComposeDollar escapes literal "$" as "$$" so Docker Compose does not
// interpolate environment variable values written into override.yml.
func escapeComposeDollar(v string) string {
	return strings.ReplaceAll(v, "$", "$$")
}

// services is every Plat5-built service the stack runs.
func (s *Stack) services() []string {
	out := []string{
		"control-plane", "control-plane-migrate",
		"gateway",
		"identity", "identity-migrate",
		"audit", "audit-migrate",
	}
	if s.Has(config.ModuleAuth) {
		out = append(out, "auth", "auth-migrate")
	}
	if s.Has(config.ModuleOperator) {
		out = append(out, "operator", "operator-audit", "operator-audit-migrate")
		if s.HasLocalOperatorAuth() {
			out = append(out, "operator-auth", "operator-auth-migrate")
		}
	}
	return out
}

// sourceBuild is one service built from a checkout. Each service gets its own
// image tag: two services building one tag at once is a build error.
type sourceBuild struct {
	service, context, target string
	// plat5 is the plat5 repo root passed as BuildKit named context `plat5`
	// for control-plane (which imports github.com/plat5dev/plat5/pkg/config).
	plat5 string
}

// sourceBuilds is the services built from source: checkouts. Prod targets: what ships.
func (s *Stack) sourceBuilds() []sourceBuild {
	src := s.Config.Source
	var out []sourceBuild
	if dir := src[config.VersionPlat5]; dir != "" {
		cpCtx := filepath.Join(dir, "services", "control-plane")
		out = append(out,
			sourceBuild{service: "control-plane", context: cpCtx, target: "prod", plat5: dir},
			sourceBuild{service: "control-plane-migrate", context: cpCtx, target: "prod", plat5: dir},
			sourceBuild{service: "gateway", context: filepath.Join(dir, "services", "gateway"), target: "prod"},
			sourceBuild{service: "identity", context: filepath.Join(dir, "services", "identity"), target: "prod"},
			sourceBuild{service: "identity-migrate", context: filepath.Join(dir, "services", "identity"), target: "prod"},
			sourceBuild{service: "audit", context: filepath.Join(dir, "services", "audit"), target: "prod"},
			sourceBuild{service: "audit-migrate", context: filepath.Join(dir, "services", "audit"), target: "prod"},
		)
	}
	if dir := src[config.VersionAuth]; dir != "" && s.Has(config.ModuleAuth) {
		authCtx := filepath.Join(dir, "issuer")
		out = append(out,
			sourceBuild{service: "auth", context: authCtx, target: "prod"},
			sourceBuild{service: "auth-migrate", context: authCtx, target: "prod"},
		)
	}
	if s.Has(config.ModuleOperator) {
		if dir := src[config.VersionAuth]; dir != "" && s.HasLocalOperatorAuth() {
			authCtx := filepath.Join(dir, "issuer")
			out = append(out,
				sourceBuild{service: "operator-auth", context: authCtx, target: "prod"},
				sourceBuild{service: "operator-auth-migrate", context: authCtx, target: "prod"},
			)
		}
		if dir := src[config.VersionOperator]; dir != "" {
			out = append(out,
				sourceBuild{service: "operator", context: dir, target: "prod"},
				sourceBuild{service: "operator-audit", context: dir, target: "operator-audit"},
				sourceBuild{service: "operator-audit-migrate", context: dir, target: "operator-audit"},
			)
		}
	}
	return out
}

// Builds reports whether start must build images (some module is from source).
func (s *Stack) Builds() bool { return len(s.sourceBuilds()) > 0 }

func sortedEnv(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k, v := range m {
		out = append(out, k+"="+v)
	}
	sort.Strings(out)
	return out
}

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

// plat5Network is the core compose file's network that the gateway is on.
// appNetworkKey is what the app's override calls it, unlikely to be the app's own.
const (
	plat5Network  = "plat5"
	appNetworkKey = "plat5-stack"
)

// JoinApp puts the app's services that a service file names as its url host
// (http://api:3000) on the Plat5 network, so the gateway reaches them by service
// name, the same way on every OS.
func (s *Stack) JoinApp(app *compose.Runner, hosts []string) ([]string, error) {
	return s.joinCompose(app, hosts, "app-override.yml", "your app")
}

// JoinInfra puts project-owned infra services (AuthZEN PDPs, local IdPs) whose
// hostnames appear in plat5.yml, operator.yml, idp.yml, or .env.local on the Plat5
// network.
func (s *Stack) JoinInfra(infra *compose.Runner, hosts []string) ([]string, error) {
	return s.joinCompose(infra, hosts, "infra-override.yml", "your infra")
}

func (s *Stack) joinCompose(r *compose.Runner, hosts []string, overrideFile, label string) ([]string, error) {
	networks, err := r.ServiceNetworks()
	if err != nil {
		return nil, fmt.Errorf("%s: %w", label, err)
	}
	joined, err := s.appServices(networks, hosts)
	if err != nil || len(joined) == 0 {
		return nil, err
	}
	path := filepath.Join(s.Dir, overrideFile)
	if err := os.MkdirAll(s.Dir, 0o755); err != nil {
		return nil, err
	}
	if err := os.WriteFile(path, []byte(appOverride(s.Config.ComposeProject, joined, networks)), 0o644); err != nil {
		return nil, err
	}
	r.Files = append(r.Files, path)
	return joined, nil
}

// AppOnHost is JoinApp for plat5 start -x app: the same services, run on your
// machine, so the gateway maps their names to it.
func (s *Stack) AppOnHost(app *compose.Runner, hosts []string) ([]string, error) {
	networks, err := app.ServiceNetworks()
	if err != nil {
		return nil, fmt.Errorf("your app: %w", err)
	}
	onHost, err := s.appServices(networks, hosts)
	if err != nil {
		return nil, err
	}
	s.OnHost = onHost
	return onHost, nil
}

func (s *Stack) appServices(networks map[string][]string, hosts []string) ([]string, error) {
	taken, err := bundle.Services()
	if err != nil {
		return nil, err
	}
	var out []string
	for _, h := range hosts {
		if _, ok := networks[h]; !ok || contains(out, h) {
			continue
		}
		if contains(taken, h) {
			return nil, fmt.Errorf("a service file's url names your app's service %q, but Plat5 has a service by that name; rename it in your compose file and the url", h)
		}
		out = append(out, h)
	}
	sort.Strings(out)
	return out, nil
}

func appOverride(project string, joined []string, networks map[string][]string) string {
	var b strings.Builder
	b.WriteString("# Generated by plat5 start. Do not edit.\n")
	b.WriteString("# Puts the services your service files' urls name on the Plat5 network, so the\n")
	b.WriteString("# gateway reaches them by service name. plat5 start -x app does not use it.\n")
	b.WriteString("services:\n")
	for _, n := range joined {
		fmt.Fprintf(&b, "  %s:\n    networks:\n", n)
		nets := networks[n]
		if len(nets) == 0 {
			nets = []string{"default"}
		}
		for _, net := range nets {
			fmt.Fprintf(&b, "      %s: {}\n", net)
		}
		fmt.Fprintf(&b, "      %s: {}\n", appNetworkKey)
	}
	fmt.Fprintf(&b, "networks:\n  %s:\n    name: %s_%s\n    external: true\n", appNetworkKey, project, plat5Network)
	return b.String()
}
