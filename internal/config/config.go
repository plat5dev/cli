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
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/plat5dev/cli/internal/ports"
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
	Config  string   `yaml:"config"`
	Auth    *bool    `yaml:"auth"`
	Console AppBlock `yaml:"console"`
	Origins []string `yaml:"origins"`
}

// AppBlock is the project's own app, which plat5 start runs after Plat5.
type AppBlock struct {
	Compose string `yaml:"compose"`
	Web     string `yaml:"web"`
}

// AuthBlock adds to local Auth's allowlists, beyond the app's web origin.
type AuthBlock struct {
	Clients      []string `yaml:"clients"`
	RedirectURIs []string `yaml:"redirect_uris"`
	Origins      []string `yaml:"origins"`
	ThemeFile    string   `yaml:"theme_file"`
}

// OtelBlock sends telemetry to your own collector or remote OTLP gateway.
type OtelBlock struct {
	Endpoint string            `yaml:"endpoint"`
	Headers  map[string]string `yaml:"headers"`
}

// Overrides are explicit programmatic overrides for ControlPlaneURL and Token.
// Local stack resolution (plat5 start/stop/status/reset/logs) never inherits
// remote PLAT5_CONTROL_PLANE_URL or PLAT5_TOKEN from the environment; remote
// control-plane commands resolve those separately in internal/cmd/client.go.
type Overrides struct {
	ControlPlaneURL string
	Token           string
}

// Resolved is plat5.local.yml with defaults applied and paths made absolute.
type Resolved struct {
	ProjectID  string
	Path       string
	Dir        string
	ConfigPath string

	EnvFile string
	Env     map[string]string

	Versions          map[string]string
	Modules           map[string]bool
	ObservabilityMode string

	InfraCompose     string
	AppCompose       string
	AppWeb           string
	ComposeOverrides []string

	Ports    ports.Set
	PortPins ports.Set

	AdminToken           string
	AdminTokenFromFlag   bool
	ControlPlaneURL      string
	ControlPlaneExplicit bool

	Auth              AuthBlock
	IdPConfig         string
	OperatorIdPConfig string

	OtelEndpoint string
	OtelHeaders  map[string]string

	OperatorConfig       string
	OperatorConsole      string
	OperatorWeb          string
	OperatorExtraOrigins []string
	OperatorLocalAuth    bool

	Source map[string]string

	ComposeProject      string
	InfraComposeProject string
	AppComposeProject   string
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

	if err := loadEnvInto(&r, f, dir, preloadedEnv); err != nil {
		return Resolved{}, err
	}
	if err := resolveProjectIdentity(&r, f, dir); err != nil {
		return Resolved{}, err
	}
	if err := resolveModulesAndVersions(&r, f, dir); err != nil {
		return Resolved{}, err
	}
	if err := resolveIdPAndOperator(&r, f, dir); err != nil {
		return Resolved{}, err
	}
	if err := resolveAppAndPorts(&r, f, dir, o); err != nil {
		return Resolved{}, err
	}
	if err := resolveOtel(&r, f); err != nil {
		return Resolved{}, err
	}
	if err := validateCrossFields(&r); err != nil {
		return Resolved{}, err
	}
	return r, nil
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
