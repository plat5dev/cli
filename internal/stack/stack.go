// Package stack is a project's local stack as one compose project: Plat5 (core)
// and the modules plat5.local.yml turns on, from the compose files embedded in the CLI.
// It owns the compose env, the generated override, and the app's own compose.
package stack

import (
	"crypto/ed25519"
	"crypto/rand"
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
	if !contains(mods, config.ModuleAuth) && cfg.IdP.Issuer == "" {
		return nil, fmt.Errorf("-x auth: the gateway needs an IdP; set idp: in plat5.local.yml and turn modules.auth off")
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
// container (false when operator is off, operator.auth is false, or operator.idp configures an external IdP).
func (s *Stack) HasLocalOperatorAuth() bool {
	return s.Has(config.ModuleOperator) && s.Config.OperatorLocalAuth && !s.Config.OperatorIdP.AnySet()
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
	if s.Config.Gateway.UpstreamSigning {
		if _, _, err := s.ensureSigningKey(); err != nil {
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
// the one an earlier start ran. The app is its own compose project, named after
// the project id, so two folders with different ids never share its containers,
// volumes or images.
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
// config file (valid YAML with services: or control_plane:), and the operator
// console's compose file if it names one. Nil without the module.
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
	_, hasServices := doc["services"]
	_, hasCP := doc["control_plane"]
	if !hasServices && !hasCP {
		return fmt.Errorf("must set services: or control_plane:")
	}
	if raw, ok := doc["services"]; ok && raw != nil {
		services, ok := raw.(map[string]any)
		if !ok {
			return fmt.Errorf("services must be a mapping")
		}
		for name, entry := range services {
			svc, ok := entry.(map[string]any)
			if !ok {
				return fmt.Errorf("services.%s must be a mapping", name)
			}
			if u, _ := svc["url"].(string); strings.TrimSpace(u) == "" && !hasCP {
				return fmt.Errorf("services.%s.url is required when control_plane is not set", name)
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
// module doesn't run. The console's folder stays; it just doesn't run.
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
	// Seed with .env.local entries first so Plat5-managed keys always win on conflict.
	for k, v := range c.Env {
		env[k] = v
	}
	for k, v := range map[string]string{
		"ADMIN_TOKEN":                 c.AdminToken,
		"SECRET_BRAND":                c.SecretBrand,
		"OTEL_EXPORTER_OTLP_ENDPOINT": s.OtelEndpoint(),

		"AUTH_DISPLAY_NAME": s.authTitle(),
		"AUTH_CLIENTS":      strings.Join(c.AuthClients(), ","),
		"AUTH_ORIGINS":      strings.Join(c.AuthOrigins(), ","),
		"AUTH_DEV_USERS":    config.DevEmail + ":" + config.DevPassword,

		"OPERATOR_AUTH_DISPLAY_NAME": s.operatorAuthTitle(),
		"OPERATOR_ORIGINS":           strings.Join(c.OperatorOrigins(), ","),
		"OPERATOR_REDIRECT_URIS":     strings.Join(c.OperatorRedirectURIs(), ","),
		"OPERATOR_DEV_USERS":         config.OperatorEmail + ":" + config.DevPassword,

		"CORS_ALLOWED_ORIGINS": strings.Join(c.GatewayCORSOrigins(), ","),
		"CORS_ALLOWED_HEADERS": strings.Join(c.GatewayCORSHeaders(), ","),

		"AUTHORIZER_URL":                c.Authorizer.URL,
		"AUTHORIZER_TOKEN":              c.Authorizer.Token,
		"AUTHORIZER_TIMEOUT":            c.Authorizer.Timeout,
		"AUTHORIZER_CACHE_TTL":          c.Authorizer.CacheTTL,
		"AUTHORIZER_NEGATIVE_CACHE_TTL": c.Authorizer.NegativeCacheTTL,
	} {
		env[k] = v
	}
	env["AUTH_REDIRECT_URIS"] = strings.Join(c.AuthRedirectURIs(), ",")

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

	// The gateway's IdP: local Auth, or the project's own.
	if s.Has(config.ModuleAuth) {
		env["IDP_ISSUER"] = c.URL(ports.Auth)
		env["IDP_JWKS_URI"] = "http://auth:5000/.well-known/jwks.json"
		env["IDP_AUDIENCES"] = strings.Join(c.AuthClients(), ",")
		env["IDP_SUBJECT_CLAIM"] = "sub"
		env["IDP_NAME_CLAIMS"] = config.DefaultIdPNameClaims
	} else {
		env["IDP_ISSUER"] = c.IdP.Issuer
		env["IDP_JWKS_URI"] = c.IdP.JWKSURI
		env["IDP_AUDIENCES"] = strings.Join(c.IdP.Audiences, ",")
		env["IDP_SUBJECT_CLAIM"] = firstNonEmpty(c.IdP.SubjectClaim, "sub")
		env["IDP_NAME_CLAIMS"] = c.IdP.NameClaimsEnv()
	}

	// The operator gateway's IdP: local operator-auth, or operator.idp.
	if c.OperatorIdP.AnySet() {
		env["OPERATOR_AUTH_ISSUER"] = c.OperatorIdP.Issuer
		env["OPERATOR_AUTH_JWKS_URI"] = c.OperatorIdP.JWKSURI
		env["OPERATOR_AUTH_AUDIENCES"] = strings.Join(c.OperatorIdP.Audiences, ",")
		env["OPERATOR_AUTH_ID_CLAIM"] = firstNonEmpty(c.OperatorIdP.OperatorIDClaim, config.DefaultOperatorIDClaim)
		env["OPERATOR_AUTH_EMAIL_CLAIM"] = firstNonEmpty(c.OperatorIdP.OperatorEmailClaim, config.DefaultOperatorEmailClaim)
	} else {
		env["OPERATOR_AUTH_ISSUER"] = c.URL(ports.OperatorAuth)
		env["OPERATOR_AUTH_JWKS_URI"] = "http://operator-auth:5000/.well-known/jwks.json"
		env["OPERATOR_AUTH_AUDIENCES"] = config.OperatorClient
		env["OPERATOR_AUTH_ID_CLAIM"] = config.DefaultOperatorIDClaim
		env["OPERATOR_AUTH_EMAIL_CLAIM"] = config.DefaultOperatorEmailClaim
	}

	for key, name := range map[string]string{
		config.VersionPlat5:    "PLAT5_VERSION",
		config.VersionAuth:     "AUTH_VERSION",
		config.VersionOperator: "OPERATOR_VERSION",
	} {
		v := c.Versions[key]
		if c.Source[key] != "" {
			// Built from a checkout: the override replaces the image. The pin only
			// has to be non-empty for the files to interpolate.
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
// and for containers. The template contract (cli README) names these.
func (s *Stack) AppEnv() []string {
	c := s.Config
	env := map[string]string{}
	// Seed with .env.local entries so project slices/infra receive local secrets.
	for k, v := range c.Env {
		env[k] = v
	}
	otel := c.OtelEndpoint
	otelHeaders := c.OtelHeadersEnv()
	if s.Has(config.ModuleObservability) {
		otel = fmt.Sprintf("http://host.docker.internal:%d", c.Ports[ports.OTLPHTTP])
		otelHeaders = ""
	}
	for k, v := range map[string]string{
		"PLAT5_GATEWAY_URL":           c.GatewayURL(),
		"PLAT5_AUTH_URL":              "",
		"PLAT5_AUTH_CLIENT_ID":        config.DefaultAuthClient,
		"PLAT5_AUTH_AUDIENCE":         "",
		"PLAT5_AUTH_SUBJECT_CLAIM":    "sub",
		"OTEL_EXPORTER_OTLP_ENDPOINT": otel,
		"OTEL_EXPORTER_OTLP_HEADERS":  otelHeaders,
		// The operator module, for the operator console.
		"PLAT5_OPERATOR_URL":       c.URL(ports.Operator),
		"PLAT5_OPERATOR_AUTH_URL":  c.URL(ports.OperatorAuth),
		"PLAT5_OPERATOR_CLIENT_ID": config.OperatorClient,
		"PLAT5_OPERATOR_AUDIENCE":  "",
	} {
		env[k] = v
	}
	if s.Has(config.ModuleAuth) {
		env["PLAT5_AUTH_URL"] = c.URL(ports.Auth)
	} else {
		env["PLAT5_AUTH_URL"] = c.IdP.Issuer
		env["PLAT5_AUTH_CLIENT_ID"] = c.IdP.ClientID
		env["PLAT5_AUTH_AUDIENCE"] = firstNonWildcard(c.IdP.Audiences)
		env["PLAT5_AUTH_SUBJECT_CLAIM"] = firstNonEmpty(c.IdP.SubjectClaim, "sub")
	}
	if c.OperatorIdP.AnySet() {
		env["PLAT5_OPERATOR_AUTH_URL"] = c.OperatorIdP.Issuer
		env["PLAT5_OPERATOR_CLIENT_ID"] = c.OperatorIdP.ClientID
		env["PLAT5_OPERATOR_AUDIENCE"] = firstNonWildcard(c.OperatorIdP.Audiences)
	} else if !s.HasLocalOperatorAuth() {
		env["PLAT5_OPERATOR_AUTH_URL"] = ""
	}
	if c.Gateway.UpstreamSigning {
		if _, pub, err := s.ensureSigningKey(); err == nil {
			env["PLAT5_UPSTREAM_SIGNING_PUBLIC_KEY"] = pub
		}
	}
	return sortedEnv(env)
}

func firstNonWildcard(list []string) string {
	for _, s := range list {
		if s != "" && s != "*" {
			return s
		}
	}
	return ""
}

// ensureSigningKey returns the project's persistent local Ed25519 upstream
// signing seed and public key (base64url without padding), creating one on
// first use.
func (s *Stack) ensureSigningKey() (seedB64, pubB64 string, err error) {
	p := filepath.Join(s.Dir, "upstream-signing.key")
	if data, err := os.ReadFile(p); err == nil {
		seedStr := strings.TrimSpace(string(data))
		if raw, err := base64.RawURLEncoding.DecodeString(seedStr); err == nil && len(raw) == ed25519.SeedSize {
			priv := ed25519.NewKeyFromSeed(raw)
			pub := priv.Public().(ed25519.PublicKey)
			return seedStr, base64.RawURLEncoding.EncodeToString(pub), nil
		}
	}
	var seed [ed25519.SeedSize]byte
	if _, err := rand.Read(seed[:]); err != nil {
		return "", "", fmt.Errorf("generate upstream signing key: %w", err)
	}
	seedStr := base64.RawURLEncoding.EncodeToString(seed[:])
	if err := os.MkdirAll(s.Dir, 0o755); err != nil {
		return "", "", err
	}
	if err := os.WriteFile(p, []byte(seedStr+"\n"), 0o600); err != nil {
		return "", "", err
	}
	priv := ed25519.NewKeyFromSeed(seed[:])
	pub := priv.Public().(ed25519.PublicKey)
	return seedStr, base64.RawURLEncoding.EncodeToString(pub), nil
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

	if s.Has(config.ModuleAuth) {
		theme := c.Auth.ThemeFile
		if theme == "" {
			theme = filepath.Join(s.Dir, "auth-theme.json")
		}
		get("auth").env["AUTH_THEME_FILE"] = themeContainerPath
		mount("auth", theme, themeContainerPath)
	}
	var opAuthzURL string
	if s.Has(config.ModuleOperator) {
		if s.HasLocalOperatorAuth() {
			get("operator-auth").env["AUTH_THEME_FILE"] = themeContainerPath
			mount("operator-auth", filepath.Join(s.Dir, "operator-auth-theme.json"), themeContainerPath)
		}
		if c.OperatorConfig != "" {
			mount("operator", c.OperatorConfig, operatorConfigPath)
			// The gateway reads its config at boot: a changed file recreates it.
			if data, err := os.ReadFile(c.OperatorConfig); err == nil {
				get("operator").labels["dev.plat5.operator-config-sha256"] = fmt.Sprintf("%x", sha256.Sum256(data))
				var tokenEnv string
				opAuthzURL, tokenEnv = operatorAuthorizerConfig(data)
				if tokenEnv != "" {
					if val, ok := os.LookupEnv(tokenEnv); ok && val != "" {
						get("operator").env[tokenEnv] = val
					} else if val, ok := c.Env[tokenEnv]; ok && val != "" {
						get("operator").env[tokenEnv] = val
					}
				}
			}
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
	// Optional local gateway overrides from plat5.local.yml gateway: block.
	if c.Gateway.ScopeClaim != "" {
		get("gateway").env["AUTH_SCOPE_CLAIM"] = c.Gateway.ScopeClaim
	}
	if c.Gateway.AuditMode != "" {
		get("gateway").env["AUDIT_MODE"] = c.Gateway.AuditMode
	}
	if c.Gateway.RateLimitEnabled != nil {
		get("gateway").env["RATE_LIMIT_ENABLED"] = fmt.Sprintf("%t", *c.Gateway.RateLimitEnabled)
	}
	if c.Gateway.UpstreamSigning {
		if seed, _, err := s.ensureSigningKey(); err == nil {
			get("gateway").env["UPSTREAM_SIGNING_KEY"] = seed
			if s.Has(config.ModuleOperator) {
				get("operator").env["UPSTREAM_SIGNING_KEY"] = seed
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
	if config.NeedsHostGateway(c.Authorizer.URL) {
		get("gateway").extraHosts = true
		get("identity").extraHosts = true
	}
	// An external operator authorizer on the host: operator needs host.docker.internal.
	if config.NeedsHostGateway(opAuthzURL) {
		get("operator").extraHosts = true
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
			if sb.schema != "" {
				fmt.Fprintf(&b, "      additional_contexts:\n        schema: %q\n", sb.schema)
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

// operatorAuthorizerConfig returns operator.yml's authorizer.url and authorizer.token_env when set.
func operatorAuthorizerConfig(data []byte) (url, tokenEnv string) {
	var doc struct {
		Authorizer struct {
			URL      string `yaml:"url"`
			TokenEnv string `yaml:"token_env"`
		} `yaml:"authorizer"`
	}
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return "", ""
	}
	return strings.TrimSpace(doc.Authorizer.URL), strings.TrimSpace(doc.Authorizer.TokenEnv)
}

// services is every Plat5-built service the stack runs.
func (s *Stack) services() []string {
	out := []string{"control-plane", "gateway", "identity", "audit", "audit-migrate"}
	if s.Has(config.ModuleAuth) {
		out = append(out, "auth")
	}
	if s.Has(config.ModuleOperator) {
		out = append(out, "operator", "operator-audit", "operator-audit-migrate")
		if s.HasLocalOperatorAuth() {
			out = append(out, "operator-auth")
		}
	}
	return out
}

// sourceBuild is one service built from a checkout. Each service gets its own
// image tag: two services building one tag at once is a build error.
type sourceBuild struct {
	service, context, target string
	// schema is the config schema the service compiles in, as the build's
	// named schema context. Empty: none.
	schema string
}

// sourceBuilds is the services built from source: checkouts. Prod targets: what ships.
func (s *Stack) sourceBuilds() []sourceBuild {
	src := s.Config.Source
	var out []sourceBuild
	if dir := src[config.VersionPlat5]; dir != "" {
		for _, svc := range []string{"control-plane", "gateway", "identity", "audit"} {
			sb := sourceBuild{service: svc, context: filepath.Join(dir, "services", svc), target: "prod"}
			if svc == "control-plane" {
				sb.schema = filepath.Join(dir, "schema")
			}
			out = append(out, sb)
		}
		out = append(out, sourceBuild{service: "audit-migrate", context: filepath.Join(dir, "services", "audit"), target: "prod"})
	}
	if dir := src[config.VersionAuth]; dir != "" && s.Has(config.ModuleAuth) {
		out = append(out, sourceBuild{service: "auth", context: filepath.Join(dir, "issuer"), target: "prod"})
	}
	if s.Has(config.ModuleOperator) {
		if dir := src[config.VersionAuth]; dir != "" && s.HasLocalOperatorAuth() {
			out = append(out, sourceBuild{service: "operator-auth", context: filepath.Join(dir, "issuer"), target: "prod"})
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
// name, the same way on every OS. The app can then publish its ports on
// 127.0.0.1 only. It writes an override, adds it to app, and returns the
// services it joined.
func (s *Stack) JoinApp(app *compose.Runner, hosts []string) ([]string, error) {
	return s.joinCompose(app, hosts, "app-override.yml", "your app")
}

// JoinInfra puts project-owned infra services (AuthZEN PDPs, local IdPs) whose
// hostnames appear in plat5.yml, operator.yml, or plat5.local.yml on the Plat5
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

// appServices is the url hosts that are services in the app's compose file. A
// service named like a Plat5 one can't join: its name would shadow Plat5's on
// the network.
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

// appOverride puts each joined service on the Plat5 network, beside its own.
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
