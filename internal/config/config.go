// Package config reads plat5.local.yml: how plat5 start runs the project on your
// machine, and how to reach its control plane. A deployment never reads it; the
// portable deployment config is plat5.yml beside it (github.com/plat5dev/plat5/pkg/config),
// and runtime service settings live in .env.local and portable idp.yml files.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/plat5dev/cli/internal/ports"
	plat5cfg "github.com/plat5dev/plat5/pkg/config"
	"gopkg.in/yaml.v3"
)

const (
	DefaultAdminToken  = "dev-admin-token"
	DefaultSecretBrand = "plat5"
	// DefaultAuthClient is Plat5 Auth's default client, and so the gateway's audience.
	DefaultAuthClient = "plat5"
	// DefaultIdPNameClaims is the gateway's default AUTH_NAME_CLAIMS.
	DefaultIdPNameClaims = "name,preferred_username"
)

// The local dev login, seeded into local Auth, and what start seeds for it. Same
// class of local default as admin_token: never a deployment's.
const (
	DevEmail    = "dev@example.com"
	DevPassword = "password"
	DevName     = "Dev Person"
	// DevNodeName is the display_name of the node start seeds of each root kind.
	DevNodeName = "Dev"
)

// The operator module's local login: the operator IdP's dev user, and the public
// client the operator console signs in with, which is also the operator gateway's
// audience. Its password is DevPassword.
const (
	OperatorEmail  = "operator@example.com"
	OperatorClient = "operator-console"
)

// Modules run beside Plat5; auth and operator are toggled under modules: in
// plat5.local.yml, while observability is configured via observability.mode.
const (
	ModuleAuth          = "auth"
	ModuleObservability = "observability"
	ModuleOperator      = "operator"
)

// Modules is every runtime module, in start order (also accepted by `plat5 start -x`).
var Modules = []string{ModuleAuth, ModuleObservability, ModuleOperator}

// LocalModules is the set of keys allowed under modules: in plat5.local.yml.
var LocalModules = []string{ModuleAuth, ModuleOperator}

// DefaultPermissionSeparator is the default separator for route permissions.
const DefaultPermissionSeparator = ":"

// ValidatePermissionSeparator reports whether sep is an allowed permission separator
// (":", "_", ".", or "-").
func ValidatePermissionSeparator(sep string) error {
	switch sep {
	case ":", "_", ".", "-":
		return nil
	default:
		return fmt.Errorf("permission_separator: %q (want :, _, ., or -)", sep)
	}
}

// Image pins: versions: keys, and the repos plat5 init reads the latest tag from.
const (
	VersionPlat5    = "plat5"
	VersionAuth     = "auth"
	VersionOperator = "operator"
)

// VersionRepos is each pin's GitHub repo.
var VersionRepos = map[string]string{
	VersionPlat5:    "plat5dev/plat5",
	VersionAuth:     "plat5dev/auth",
	VersionOperator: "plat5dev/operator",
}

// Sources are the checkouts source: may build from, by the same keys as versions.
var Sources = []string{VersionPlat5, VersionAuth, VersionOperator}

// FileName is the project file; ConfigFileName is the deployment's config beside it.
const (
	FileName       = "plat5.local.yml"
	ConfigFileName = "plat5.yml"
)

var projectIDInvalid = regexp.MustCompile(`[^a-z0-9_-]+`)

// Observability modes for plat5.local.yml's observability.mode.
const (
	ObservabilityLocal     = "local"
	ObservabilityAlloyOnly = "alloy-only"
	ObservabilityOff       = "off"
)

// File is plat5.local.yml — strictly laptop orchestration (no deployment config
// or production env mirrors; those live in plat5.yml, idp.yml, and .env.local).
type File struct {
	// CLI is the oldest CLI the project works with: ">=X.Y.Z" (plat5 init writes it).
	CLI               string             `yaml:"cli"`
	ProjectID         string             `yaml:"project_id"`
	EnvFile           string             `yaml:"env_file"`
	Versions          map[string]string  `yaml:"versions"`
	Modules           map[string]bool    `yaml:"modules"`
	Infra             InfraBlock         `yaml:"infra"`
	App               AppBlock           `yaml:"app"`
	ComposeOverrides  []string           `yaml:"compose_overrides"`
	Ports             map[string]int     `yaml:"ports"`
	AdminToken        string             `yaml:"admin_token"`
	Auth              AuthBlock          `yaml:"auth"`
	IdPConfig         string             `yaml:"idp_config"`
	OperatorIdPConfig string             `yaml:"operator_idp_config"`
	Observability     ObservabilityBlock `yaml:"observability"`
	Otel              OtelBlock          `yaml:"otel"`
	Operator          OperatorBlock      `yaml:"operator"`
	Source            map[string]string  `yaml:"source"`
}

// InfraBlock is project-owned local infrastructure (AuthZEN PDPs, local IdPs)
// that stays running even when `plat5 start -x app` skips app.compose.
type InfraBlock struct {
	Compose string `yaml:"compose"`
}

// ObservabilityBlock configures the local observability stack mode.
type ObservabilityBlock struct {
	// Mode is "local" (lgtm + alloy, default), "alloy-only" (alloy forwarding to
	// otel.endpoint / remote exporters), or "off".
	Mode string `yaml:"mode"`
}

// OperatorBlock is what the operator module runs from the project.
type OperatorBlock struct {
	// Config is the operator gateway's config file, its CONFIG_FILE (operator.yml).
	Config string `yaml:"config"`
	// Auth controls whether local operator-auth runs (nil defaults to true when
	// operator_idp_config is unset; false requires operator_idp_config or
	// OPERATOR_AUTH_ISSUER + OPERATOR_AUTH_AUDIENCES in .env.local).
	Auth *bool `yaml:"auth"`
	// Console is the operator console: its compose file, which app.compose
	// includes and plat5 start runs only with the module, and its browser origin,
	// allowed to sign in with the operator IdP and to call the operator gateway.
	Console AppBlock `yaml:"console"`
	// Origins is more browser origins the operator side allows, beyond the console's.
	Origins []string `yaml:"origins"`
}

// AppBlock is the project's own app, which plat5 start runs after Plat5.
type AppBlock struct {
	// Compose is the app's compose file. Empty: you run the app yourself.
	Compose string `yaml:"compose"`
	// Web is the app's browser origin, wired into local Auth redirect allowlists
	// and Gateway CORS_ALLOWED_ORIGINS.
	Web string `yaml:"web"`
}

// AuthBlock adds to local Auth's allowlists, beyond the app's web origin.
type AuthBlock struct {
	Clients      []string `yaml:"clients"`
	RedirectURIs []string `yaml:"redirect_uris"`
	Origins      []string `yaml:"origins"`
	// ThemeFile is a theme JSON for the local Plat5 Auth sign-in page.
	ThemeFile string `yaml:"theme_file"`
}

// OtelBlock sends telemetry to your own collector or remote OTLP gateway.
type OtelBlock struct {
	Endpoint string            `yaml:"endpoint"`
	Headers  map[string]string `yaml:"headers"`
}

// Overrides are CLI flags for commands that may talk to a control plane that is
// not the local one. PLAT5_CONTROL_PLANE_URL and PLAT5_TOKEN
// do the same from the environment.
type Overrides struct {
	ControlPlaneURL string
	Token           string
}

// Resolved is plat5.local.yml with defaults applied and paths made absolute.
type Resolved struct {
	ProjectID string
	// Path is plat5.local.yml's; Dir is the project directory.
	Path string
	Dir  string
	// ConfigPath is the deployment's config, plat5.yml beside it.
	ConfigPath string

	// EnvFile is the resolved .env.local path when present on disk. Empty: none.
	EnvFile string
	// Env holds key/value pairs loaded from EnvFile.
	Env map[string]string

	Versions map[string]string
	// Modules is each module's on/off from plat5.local.yml (before start -x).
	Modules map[string]bool
	// ObservabilityMode is "local", "alloy-only", or "off".
	ObservabilityMode string

	InfraCompose     string   // absolute; empty = no infra compose
	AppCompose       string   // absolute; empty = no app
	AppWeb           string   // origin, no trailing slash
	ComposeOverrides []string // absolute; merged onto the core stack compose runner

	Ports    ports.Set
	PortPins ports.Set

	AdminToken      string
	ControlPlaneURL string

	Auth AuthBlock
	// IdPConfig is the portable IDP_CONFIG_FILE mounted into gateway when
	// modules.auth is false (empty when using local Plat5 Auth or single-issuer
	// AUTH_* env vars in .env.local).
	IdPConfig string
	// OperatorIdPConfig is the portable IDP_CONFIG_FILE mounted into operator
	// when operator.auth is false (empty when using local operator-auth or
	// single-issuer OPERATOR_AUTH_* env vars in .env.local).
	OperatorIdPConfig string

	OtelEndpoint string
	OtelHeaders  map[string]string

	// OperatorConfig is the operator gateway's config file. Absolute; empty = unset.
	OperatorConfig string
	// OperatorConsole is the operator console's compose file (absolute), and
	// OperatorWeb its origin. Empty: no operator console.
	OperatorConsole string
	OperatorWeb     string
	// OperatorExtraOrigins is operator.origins: more origins the operator side allows.
	OperatorExtraOrigins []string
	// OperatorLocalAuth reports whether local operator-auth is enabled (true unless
	// operator.auth is false or operator_idp_config configures an external IdP).
	OperatorLocalAuth bool

	// Source is checkouts to build images from, by version key. Absolute.
	Source map[string]string

	// ComposeProject is the local stack's compose project, plat5-<project_id>.
	ComposeProject string
	// InfraComposeProject is the project's infra compose project, <project_id>-infra.
	InfraComposeProject string
	// AppComposeProject is the app's compose project: the project id.
	AppComposeProject string
}

// ErrNoProject means no plat5.local.yml was found.
type ErrNoProject struct{}

func (ErrNoProject) Error() string { return "no " + FileName + " found; run plat5 init" }

// Load finds plat5.local.yml (walking up from the working directory) and resolves it.
func Load(o Overrides) (Resolved, error) {
	file, path, err := find()
	if err != nil {
		return Resolved{}, err
	}
	if file == nil {
		return Resolved{}, ErrNoProject{}
	}
	r, err := Resolve(file, path, o)
	if err != nil {
		return Resolved{}, fmt.Errorf("%s: %w", path, err)
	}
	return r, nil
}

// Resolve applies defaults and checks a parsed plat5.local.yml found at path.
func Resolve(f *File, path string, o Overrides) (Resolved, error) {
	return resolveWithEnv(f, path, o, nil)
}

// ResolveWithEnv validates a parsed plat5.local.yml in memory using an explicit
// env map (instead of reading .env.local from disk). Used by blueprint.Build.
func ResolveWithEnv(f *File, path string, o Overrides, env map[string]string) (Resolved, error) {
	if env == nil {
		env = map[string]string{}
	}
	return resolveWithEnv(f, path, o, env)
}

func resolveWithEnv(f *File, path string, o Overrides, preloadedEnv map[string]string) (Resolved, error) {
	dir := filepath.Dir(path)
	r := Resolved{
		Path:        path,
		Dir:         dir,
		ConfigPath:  filepath.Join(dir, ConfigFileName),
		Env:         map[string]string{},
		Versions:    map[string]string{},
		Modules:     map[string]bool{},
		Source:      map[string]string{},
		OtelHeaders: map[string]string{},
		AdminToken:  DefaultAdminToken,
	}

	// Load .env.local (or explicit env_file:) before expanding ${VAR} values.
	if preloadedEnv != nil {
		for k, v := range preloadedEnv {
			r.Env[k] = v
		}
	} else if envPath := strings.TrimSpace(f.EnvFile); envPath != "" {
		abs := resolveAgainst(dir, envPath)
		loaded, err := LoadEnvFile(abs)
		if err != nil {
			return Resolved{}, fmt.Errorf("env_file: %w", err)
		}
		r.EnvFile = abs
		r.Env = loaded
	} else {
		defPath := filepath.Join(dir, DefaultEnvFile)
		if loaded, err := LoadEnvFile(defPath); err == nil {
			r.EnvFile = defPath
			r.Env = loaded
		} else if !os.IsNotExist(err) {
			return Resolved{}, fmt.Errorf("%s: %w", DefaultEnvFile, err)
		}
	}

	r.ProjectID = sanitizeProjectID(firstNonEmpty(f.ProjectID, filepath.Base(dir)))
	if r.ProjectID == "" {
		return Resolved{}, fmt.Errorf("project_id: invalid")
	}
	r.ComposeProject = "plat5-" + r.ProjectID
	r.InfraComposeProject = r.ProjectID + "-infra"
	r.AppComposeProject = r.ProjectID

	for k, v := range f.Modules {
		if k == ModuleObservability {
			return Resolved{}, fmt.Errorf("modules.observability was removed; use observability.mode: local | alloy-only | off")
		}
		if !contains(LocalModules, k) {
			return Resolved{}, fmt.Errorf("modules.%s: unknown module (want %s)", k, strings.Join(LocalModules, ", "))
		}
		r.Modules[k] = v
	}
	for _, m := range LocalModules {
		if _, set := r.Modules[m]; !set {
			r.Modules[m] = true
		}
	}
	obsMode := strings.TrimSpace(f.Observability.Mode)
	switch obsMode {
	case "":
		obsMode = ObservabilityLocal
	case ObservabilityLocal, ObservabilityAlloyOnly, ObservabilityOff:
	default:
		return Resolved{}, fmt.Errorf("observability.mode: %q (want local, alloy-only, or off)", obsMode)
	}
	r.ObservabilityMode = obsMode
	r.Modules[ModuleObservability] = obsMode != ObservabilityOff

	for k, v := range f.Source {
		if !contains(Sources, k) {
			return Resolved{}, fmt.Errorf("source.%s: unknown (want %s)", k, strings.Join(Sources, ", "))
		}
		if v = strings.TrimSpace(v); v != "" {
			r.Source[k] = resolveAgainst(dir, v)
		}
	}
	for k, v := range f.Versions {
		if _, known := VersionRepos[k]; !known {
			return Resolved{}, fmt.Errorf("versions.%s: unknown (want %s)", k, strings.Join(sortedKeys(VersionRepos), ", "))
		}
		r.Versions[k] = strings.TrimSpace(v)
	}

	r.OperatorConfig = resolveAgainst(dir, strings.TrimSpace(f.Operator.Config))
	r.OperatorConsole = resolveAgainst(dir, strings.TrimSpace(f.Operator.Console.Compose))
	if web := strings.TrimSpace(f.Operator.Console.Web); web != "" {
		web, err := expandValue("operator.console.web", web, r.Env)
		if err != nil {
			return Resolved{}, err
		}
		origin, err := parseOrigin(web)
		if err != nil {
			return Resolved{}, fmt.Errorf("operator.console.web: %w", err)
		}
		r.OperatorWeb = origin
	}
	opOrigins, err := expandSlice("operator.origins", f.Operator.Origins, r.Env)
	if err != nil {
		return Resolved{}, err
	}
	r.OperatorExtraOrigins = trimOrigins(opOrigins)
	r.OperatorLocalAuth = true
	if f.Operator.Auth != nil {
		r.OperatorLocalAuth = *f.Operator.Auth
	}

	r.IdPConfig = resolveAgainst(dir, strings.TrimSpace(f.IdPConfig))
	r.OperatorIdPConfig = resolveAgainst(dir, strings.TrimSpace(f.OperatorIdPConfig))

	if r.Modules[ModuleAuth] && r.IdPConfig != "" {
		return Resolved{}, fmt.Errorf("idp_config: is for external IdP(s); turn modules.auth off to use it")
	}
	if !r.Modules[ModuleAuth] && r.IdPConfig == "" {
		iss := strings.TrimSpace(r.Env["AUTH_ISSUER"])
		auds := splitCSV(r.Env["AUTH_ALLOWED_AUDIENCES"])
		if iss == "" || len(auds) == 0 {
			return Resolved{}, fmt.Errorf("modules.auth is off: set idp_config: in %s (or AUTH_ISSUER and AUTH_ALLOWED_AUDIENCES in %s)", FileName, DefaultEnvFile)
		}
		for _, a := range auds {
			if a == "*" {
				return Resolved{}, fmt.Errorf("AUTH_ALLOWED_AUDIENCES: wildcard \"*\" is not allowed")
			}
		}
	}

	if r.OperatorIdPConfig != "" {
		if f.Operator.Auth != nil && *f.Operator.Auth {
			return Resolved{}, fmt.Errorf("operator_idp_config: is for external IdP(s); turn operator.auth off to use it")
		}
		r.OperatorLocalAuth = false
	} else if r.Modules[ModuleOperator] && !r.OperatorLocalAuth {
		iss := strings.TrimSpace(r.Env["OPERATOR_AUTH_ISSUER"])
		auds := splitCSV(r.Env["OPERATOR_AUTH_AUDIENCES"])
		if iss == "" || len(auds) == 0 {
			return Resolved{}, fmt.Errorf("operator.auth is off: set operator_idp_config: in %s (or OPERATOR_AUTH_ISSUER and OPERATOR_AUTH_AUDIENCES in %s)", FileName, DefaultEnvFile)
		}
		for _, a := range auds {
			if a == "*" {
				return Resolved{}, fmt.Errorf("OPERATOR_AUTH_AUDIENCES: wildcard \"*\" is not allowed")
			}
		}
	}

	r.InfraCompose = resolveAgainst(dir, strings.TrimSpace(f.Infra.Compose))
	r.AppCompose = resolveAgainst(dir, strings.TrimSpace(f.App.Compose))
	for _, raw := range f.ComposeOverrides {
		if p := strings.TrimSpace(raw); p != "" {
			r.ComposeOverrides = append(r.ComposeOverrides, resolveAgainst(dir, p))
		}
	}
	if web := strings.TrimSpace(f.App.Web); web != "" {
		web, err := expandValue("app.web", web, r.Env)
		if err != nil {
			return Resolved{}, err
		}
		origin, err := parseOrigin(web)
		if err != nil {
			return Resolved{}, fmt.Errorf("app.web: %w", err)
		}
		r.AppWeb = origin
	}
	for _, k := range r.NeededVersions() {
		if r.Versions[k] == "" && r.Source[k] == "" {
			hint := ""
			if k == VersionOperator {
				hint = ", or turn modules.operator off"
			}
			return Resolved{}, fmt.Errorf("versions.%s is required (plat5 init writes the latest tag%s)", k, hint)
		}
	}

	r.PortPins = ports.Set{}
	for k, v := range f.Ports {
		n := ports.Name(k)
		if _, known := ports.Defaults[n]; !known {
			return Resolved{}, fmt.Errorf("ports.%s: unknown port", k)
		}
		r.PortPins[n] = v
	}
	r.Ports = ports.With(r.PortPins)
	if err := ports.Validate(r.Ports); err != nil {
		return Resolved{}, err
	}

	if f.AdminToken != "" {
		tok, err := expandValue("admin_token", f.AdminToken, r.Env)
		if err != nil {
			return Resolved{}, err
		}
		r.AdminToken = tok
	}
	r.ControlPlaneURL = r.URL(ports.ControlPlane)
	if v := firstNonEmpty(o.ControlPlaneURL, os.Getenv("PLAT5_CONTROL_PLANE_URL")); v != "" {
		r.ControlPlaneURL = strings.TrimRight(v, "/")
	}
	if v := firstNonEmpty(o.Token, os.Getenv("PLAT5_TOKEN")); v != "" {
		r.AdminToken = v
	}

	authClients, err := expandSlice("auth.clients", f.Auth.Clients, r.Env)
	if err != nil {
		return Resolved{}, err
	}
	authRedirects, err := expandSlice("auth.redirect_uris", f.Auth.RedirectURIs, r.Env)
	if err != nil {
		return Resolved{}, err
	}
	authOrigins, err := expandSlice("auth.origins", f.Auth.Origins, r.Env)
	if err != nil {
		return Resolved{}, err
	}
	r.Auth = AuthBlock{
		Clients:      trimNonEmpty(authClients),
		RedirectURIs: trimNonEmpty(authRedirects),
		Origins:      trimOrigins(authOrigins),
		ThemeFile:    resolveAgainst(dir, strings.TrimSpace(f.Auth.ThemeFile)),
	}

	otelEndpoint, err := expandValue("otel.endpoint", strings.TrimSpace(f.Otel.Endpoint), r.Env)
	if err != nil {
		return Resolved{}, err
	}
	r.OtelEndpoint = otelEndpoint
	for k, v := range f.Otel.Headers {
		k = strings.TrimSpace(k)
		if k == "" {
			return Resolved{}, fmt.Errorf("otel.headers: empty header name")
		}
		ev, err := expandValue("otel.headers."+k, strings.TrimSpace(v), r.Env)
		if err != nil {
			return Resolved{}, err
		}
		r.OtelHeaders[k] = ev
	}

	return r, nil
}

// NeededVersions is the image pins the enabled modules need. The local operator
// IdP is Plat5 Auth at the auth pin, unless operator.auth is off or
// operator_idp_config points at an external IdP.
func (r Resolved) NeededVersions() []string {
	need := []string{VersionPlat5}
	if r.Modules[ModuleAuth] || (r.Modules[ModuleOperator] && r.OperatorLocalAuth) {
		need = append(need, VersionAuth)
	}
	if r.Modules[ModuleOperator] {
		need = append(need, VersionOperator)
	}
	return need
}

// LoadIdPConfig loads and validates idp_config (IDP_CONFIG_FILE) if configured.
func (r Resolved) LoadIdPConfig() (*plat5cfg.IDPConfig, error) {
	if r.IdPConfig == "" {
		return nil, nil
	}
	return plat5cfg.LoadIDPConfigFile(r.IdPConfig)
}

// LoadOperatorIdPConfig loads and validates operator_idp_config (IDP_CONFIG_FILE) if configured.
func (r Resolved) LoadOperatorIdPConfig() (*plat5cfg.IDPConfig, error) {
	if r.OperatorIdPConfig == "" {
		return nil, nil
	}
	return plat5cfg.LoadIDPConfigFile(r.OperatorIdPConfig)
}

// HasExternalIdP reports whether an external customer IdP is configured (via
// idp_config or AUTH_ISSUER in .env.local).
func (r Resolved) HasExternalIdP() bool {
	if r.IdPConfig != "" {
		return true
	}
	return strings.TrimSpace(r.Env["AUTH_ISSUER"]) != "" && len(splitCSV(r.Env["AUTH_ALLOWED_AUDIENCES"])) > 0
}

// OtelHeadersEnv serializes otel.headers to RFC 4317 OTEL_EXPORTER_OTLP_HEADERS
// format (sorted "k=v,k2=v2"). Empty when no headers are set.
func (r Resolved) OtelHeadersEnv() string {
	if len(r.OtelHeaders) == 0 {
		return ""
	}
	keys := sortedKeys(r.OtelHeaders)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+r.OtelHeaders[k])
	}
	return strings.Join(parts, ",")
}

// URL is the local URL of a published port.
func (r Resolved) URL(n ports.Name) string {
	return fmt.Sprintf("http://localhost:%d", r.Ports[n])
}

// GatewayURL is where clients call the deployment.
func (r Resolved) GatewayURL() string { return r.URL(ports.Gateway) }

// AuthClients is local Auth's client ids, which are also the gateway's audiences
// (Plat5 Auth puts the client id in the token's aud).
func (r Resolved) AuthClients() []string {
	return uniq(append([]string{DefaultAuthClient}, r.Auth.Clients...))
}

// AuthOrigins is the browser origins local Auth allows: the app's, and any extra.
func (r Resolved) AuthOrigins() []string {
	var out []string
	if r.AppWeb != "" {
		out = append(out, r.AppWeb)
	}
	return uniq(append(out, r.Auth.Origins...))
}

// GatewayCORSOrigins is CORS_ALLOWED_ORIGINS for the local gateway:
// CORS_ALLOWED_ORIGINS from .env.local when set, otherwise app.web and auth.origins.
func (r Resolved) GatewayCORSOrigins() []string {
	if raw := strings.TrimSpace(r.Env["CORS_ALLOWED_ORIGINS"]); raw != "" {
		return uniq(trimOrigins(splitCSV(raw)))
	}
	return r.AuthOrigins()
}

// AuthRedirectURIs is <origin>/callback for each allowed origin, and any extra.
func (r Resolved) AuthRedirectURIs() []string {
	var out []string
	for _, o := range r.AuthOrigins() {
		out = append(out, o+"/callback")
	}
	return uniq(append(out, r.Auth.RedirectURIs...))
}

// OperatorOrigins is the browser origins the operator IdP and the operator
// gateway allow: the operator console's, and any extra.
func (r Resolved) OperatorOrigins() []string {
	var out []string
	if r.OperatorWeb != "" {
		out = append(out, r.OperatorWeb)
	}
	return uniq(append(out, r.OperatorExtraOrigins...))
}

// OperatorRedirectURIs is <origin>/callback for each operator origin.
func (r Resolved) OperatorRedirectURIs() []string {
	var out []string
	for _, o := range r.OperatorOrigins() {
		out = append(out, o+"/callback")
	}
	return out
}

var unknownFieldRE = regexp.MustCompile(`^line (\d+): field (\S+) not found in type `)

// Parse decodes plat5.local.yml strictly: an unknown key is an error naming the key.
func Parse(data []byte) (*File, error) {
	if err := checkCLI(data); err != nil {
		return nil, err
	}
	var f File
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&f); err != nil && !errors.Is(err, io.EOF) {
		var te *yaml.TypeError
		if !errors.As(err, &te) {
			return nil, err
		}
		var msgs []string
		unknown := false
		for _, e := range te.Errors {
			if m := unknownFieldRE.FindStringSubmatch(e); m != nil {
				msgs = append(msgs, fmt.Sprintf("line %s: unknown key %q", m[1], m[2]))
				unknown = true
				continue
			}
			msgs = append(msgs, e)
		}
		msg := strings.Join(msgs, "; ")
		if unknown {
			msg += " (" + unknownKeyHint() + ")"
		}
		return nil, errors.New(msg)
	}
	return &f, nil
}

func find() (*File, string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return nil, "", err
	}
	for {
		p := filepath.Join(dir, FileName)
		data, err := os.ReadFile(p)
		if err == nil {
			f, err := Parse(data)
			if err != nil {
				return nil, "", fmt.Errorf("parse %s: %w", p, err)
			}
			abs, err := filepath.Abs(p)
			if err != nil {
				return nil, "", err
			}
			return f, abs, nil
		}
		if !os.IsNotExist(err) {
			return nil, "", fmt.Errorf("read %s: %w", p, err)
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return nil, "", nil
		}
		dir = parent
	}
}

// CheckFile fails if a configured file is missing or a directory. Empty is fine.
func CheckFile(key, path string) error {
	if path == "" {
		return nil
	}
	st, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("%s: file not found: %s", key, path)
		}
		return fmt.Errorf("%s: %w", key, err)
	}
	if st.IsDir() {
		return fmt.Errorf("%s: not a file: %s", key, path)
	}
	return nil
}

// NeedsHostGateway reports whether endpoint targets host.docker.internal.
func NeedsHostGateway(endpoint string) bool {
	u, err := url.Parse(strings.TrimSpace(endpoint))
	return err == nil && strings.EqualFold(u.Hostname(), "host.docker.internal")
}

func parseOrigin(raw string) (string, error) {
	u, err := url.Parse(strings.TrimRight(strings.TrimSpace(raw), "/"))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.Path != "" || u.RawQuery != "" {
		return "", fmt.Errorf("%q is not an origin (scheme://host[:port])", raw)
	}
	return u.Scheme + "://" + u.Host, nil
}

func trimOrigins(in []string) []string {
	out := trimNonEmpty(in)
	for i, o := range out {
		out[i] = strings.TrimRight(o, "/")
	}
	return out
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

func resolveAgainst(base, p string) string {
	if p == "" {
		return ""
	}
	if strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			p = filepath.Join(home, p[2:])
		}
	}
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	return filepath.Clean(filepath.Join(base, p))
}

// SanitizeProjectID is the project id plat5 makes of a name.
func SanitizeProjectID(id string) string { return sanitizeProjectID(id) }

// sanitizeProjectID is docker compose's normalisation of a project name
// (lowercased, without other characters, without a leading - or _), at most 64.
// So a folder's default id is the name compose gives a project in that folder.
func sanitizeProjectID(id string) string {
	id = projectIDInvalid.ReplaceAllString(strings.ToLower(id), "")
	id = strings.TrimLeft(id, "_-")
	if len(id) > 64 {
		id = id[:64]
	}
	return id
}

func trimNonEmpty(in []string) []string {
	var out []string
	for _, s := range in {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func uniq(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v = strings.TrimSpace(v); v != "" {
			return v
		}
	}
	return ""
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
