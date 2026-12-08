// Package plugin loads and validates declarative Plat5 plugin manifests (plat5.plugin.yml).
package plugin

import (
	"bytes"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/plat5dev/cli/internal/config"
	"github.com/plat5dev/cli/internal/fsutil"
	"gopkg.in/yaml.v3"
)

const ManifestName = "plat5.plugin.yml"

// Plugin types (plat5.plugin.yml type: and registry.yml type:).
const (
	TypeIdP             = "idp"
	TypeAuthorizer      = "authorizer"
	TypeService         = "service"
	TypeCustomerConsole = "customer-console"
	TypeOperatorConsole = "operator-console"
	TypeObservability   = "observability"
	TypeCI              = "ci"
	TypeDeploy          = "deploy"
	TypeExample         = "example"
)

// Project slots where plugins attach.
const (
	SlotIdP                = "idp"
	SlotAuthorizer         = "authorizer"
	SlotService            = "service"
	SlotCustomerConsole    = "customer-console"
	SlotOperatorConsole    = "operator-console"
	SlotOperatorIdP        = "operator-idp"
	SlotOperatorAuthorizer = "operator-authorizer"
	SlotObservability      = "observability"
	SlotCI                 = "ci"
	SlotDeploy             = "deploy"
)

var validTypes = map[string]bool{
	TypeIdP:             true,
	TypeAuthorizer:      true,
	TypeService:         true,
	TypeCustomerConsole: true,
	TypeOperatorConsole: true,
	TypeObservability:   true,
	TypeCI:              true,
	TypeDeploy:          true,
}

// IsValidType reports whether typ is a known plugin manifest type.
func IsValidType(typ string) bool { return validTypes[typ] }

// IsValidRegistryType reports whether typ is a known registry.yml entry type
// (any plugin manifest type or "example").
func IsValidRegistryType(typ string) bool { return validTypes[typ] || typ == TypeExample }

// IsValidEnvName reports whether name is a valid environment variable identifier.
func IsValidEnvName(name string) bool { return envVarRE.MatchString(name) }

var (
	nameRE      = regexp.MustCompile(`^[a-z][a-z0-9-]{0,63}$`)
	promptKeyRE = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)
	envVarRE    = regexp.MustCompile(`^[A-Z_][A-Z0-9_]{0,127}$`)
)

// Manifest is a plugin's plat5.plugin.yml.
type Manifest struct {
	Schema       int          `yaml:"schema"`
	Name         string       `yaml:"name"`
	Type         string       `yaml:"type"`
	ServiceName  string       `yaml:"service_name"`
	Description  string       `yaml:"description"`
	CLI          string       `yaml:"cli"`
	Requires     Requires     `yaml:"requires"`
	Conflicts    []Conflict   `yaml:"conflicts"`
	Capabilities Capabilities `yaml:"capabilities"`
	Prompts      []Prompt     `yaml:"prompts"`
	Verify       *Verify      `yaml:"verify"`
	Target       string       `yaml:"target"`
	Render       []string     `yaml:"render"`
	Exclude      []string     `yaml:"exclude"`
	Fragments    Fragments    `yaml:"fragments"`
	App          App          `yaml:"app"`
	Next         []string     `yaml:"next"`
}

// Requires declares compatibility prerequisites.
type Requires struct {
	Authorizer      string `yaml:"authorizer"`
	AuthorizerStyle string `yaml:"authorizer_style"`
	Operator        bool   `yaml:"operator"`
}

// Conflict declares an explicit incompatibility.
type Conflict struct {
	ID              string `yaml:"id"`
	Type            string `yaml:"type"`
	AuthorizerStyle string `yaml:"authorizer_style"`
}

// Capabilities declares traits exposed to downstream layers.
type Capabilities struct {
	PermissionSeparator string `yaml:"permission_separator"`
	AuthorizerStyle     string `yaml:"authorizer_style"`
	DevSeed             bool   `yaml:"dev_seed"`
}

// Prompt is a declarative user input collected during init or add.
type Prompt struct {
	Key         string         `yaml:"key"`
	Type        string         `yaml:"type"`
	Title       string         `yaml:"title"`
	Help        string         `yaml:"help"`
	Placeholder string         `yaml:"placeholder"`
	Default     string         `yaml:"default"`
	Options     []PromptOption `yaml:"options"`
	Validate    string         `yaml:"validate"`
	Required    *bool          `yaml:"required"`
	When        string         `yaml:"when"`
}

// PromptOption is one choice for a select prompt.
type PromptOption struct {
	Label string `yaml:"label"`
	Value string `yaml:"value"`
}

// IsRequired reports whether the prompt requires a non-empty value.
func (p Prompt) IsRequired() bool {
	if p.Required != nil {
		return *p.Required
	}
	return p.Default == "" && p.Type != "confirm"
}

// Verify is an optional read-only HTTP preflight check.
type Verify struct {
	HTTPGet      string            `yaml:"http_get"`
	HTTPHead     string            `yaml:"http_head"`
	Headers      map[string]string `yaml:"headers"`
	ExpectStatus int               `yaml:"expect_status"`
	Timeout      string            `yaml:"timeout"`
	Label        string            `yaml:"label"`
}

// Fragments holds structured patches merged into project root files.
type Fragments struct {
	Plat5        map[string]any    `yaml:"plat5"`
	Operator     map[string]any    `yaml:"operator"`
	Local        map[string]any    `yaml:"local"`
	Services     []ServiceFragment `yaml:"services"`
	Compose      string            `yaml:"compose"`
	InfraCompose string            `yaml:"infra_compose"`
	Env          []EnvEntry        `yaml:"env"`
	Gitignore    []string          `yaml:"gitignore"`
}

// ServiceFragment copies/renders a service file from the plugin into services/.
type ServiceFragment struct {
	Src  string `yaml:"src"`
	Dest string `yaml:"dest"`
}

// UnmarshalYAML accepts either a plain path string or a strict {src, dest} mapping
// (enforcing KnownFields semantics even inside custom unmarshaling).
func (s *ServiceFragment) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind == yaml.AliasNode && value.Alias != nil {
		value = value.Alias
	}
	switch value.Kind {
	case yaml.ScalarNode:
		if value.ShortTag() != "!!str" {
			return fmt.Errorf("line %d: service fragment must be a path string or {src, dest} mapping", value.Line)
		}
		var p string
		if err := value.Decode(&p); err != nil {
			return err
		}
		s.Src = p
		s.Dest = p
		return nil
	case yaml.MappingNode:
		seen := make(map[string]bool, len(value.Content)/2)
		var out ServiceFragment
		for i := 0; i+1 < len(value.Content); i += 2 {
			kNode, vNode := value.Content[i], value.Content[i+1]
			if kNode.Kind != yaml.ScalarNode || kNode.ShortTag() != "!!str" {
				return fmt.Errorf("line %d: service fragment key must be a string", kNode.Line)
			}
			key := kNode.Value
			if seen[key] {
				return fmt.Errorf("line %d: duplicate key %q in service fragment", kNode.Line, key)
			}
			seen[key] = true
			switch key {
			case "src":
				if vNode.Kind != yaml.ScalarNode || vNode.ShortTag() != "!!str" {
					return fmt.Errorf("line %d: src must be a string", vNode.Line)
				}
				if err := vNode.Decode(&out.Src); err != nil {
					return fmt.Errorf("line %d: src: %w", vNode.Line, err)
				}
			case "dest":
				if vNode.Kind != yaml.ScalarNode || vNode.ShortTag() != "!!str" {
					return fmt.Errorf("line %d: dest must be a string", vNode.Line)
				}
				if err := vNode.Decode(&out.Dest); err != nil {
					return fmt.Errorf("line %d: dest: %w", vNode.Line, err)
				}
			default:
				return fmt.Errorf("line %d: field %s not found in type plugin.ServiceFragment", kNode.Line, key)
			}
		}
		if out.Dest == "" {
			out.Dest = out.Src
		}
		*s = out
		return nil
	default:
		return fmt.Errorf("line %d: service fragment must be a path string or {src, dest} mapping", value.Line)
	}
}

// EnvEntry describes one .env.example / .env.local variable.
type EnvEntry struct {
	Name    string `yaml:"name"`
	Value   string `yaml:"value"`
	Secret  bool   `yaml:"secret"`
	Comment string `yaml:"comment"`
}

// App holds browser origin metadata for console plugins.
type App struct {
	Web string `yaml:"web"`
}

// Plugin is a loaded plugin directory on disk.
type Plugin struct {
	Dir      string
	Manifest Manifest
	Origin   string
	cleanup  func()

	// Instance-level overrides set during assembly.
	Slot        string
	ServiceName string
	Prompts     map[string]string
}

// SetCleanup registers a cleanup callback (e.g. removing a downloaded temp dir).
func (p *Plugin) SetCleanup(fn func()) { p.cleanup = fn }

// Close removes any temporary directory associated with a downloaded plugin.
func (p *Plugin) Close() {
	if p != nil && p.cleanup != nil {
		p.cleanup()
		p.cleanup = nil
	}
}

// LoadDir loads and validates a plugin directory containing plat5.plugin.yml.
func LoadDir(dir string) (*Plugin, error) {
	path := filepath.Join(dir, ManifestName)
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	m, err := ParseManifest(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if m.CLI != "" {
		if err := config.CheckMinVersion(m.CLI, "plugin "+m.Name); err != nil {
			return nil, err
		}
	}
	return &Plugin{
		Dir:         dir,
		Manifest:    m,
		Origin:      dir,
		Slot:        DefaultSlot(m.Type),
		ServiceName: m.DefaultServiceName(),
		Prompts:     map[string]string{},
	}, nil
}

// ParseManifest decodes and validates plat5.plugin.yml strictly.
func ParseManifest(data []byte) (Manifest, error) {
	var m Manifest
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&m); err != nil {
		return Manifest{}, err
	}
	if err := m.Validate(); err != nil {
		return Manifest{}, err
	}
	return m, nil
}

// DefaultServiceName returns service_name if set, else name.
func (m Manifest) DefaultServiceName() string {
	if m.ServiceName != "" {
		return m.ServiceName
	}
	return m.Name
}

// DefaultTarget returns the default project-relative destination directory for
// copied files when target: is omitted.
func (m Manifest) DefaultTarget() string {
	if m.Target != "" {
		return m.Target
	}
	switch m.Type {
	case TypeIdP:
		return "idp"
	case TypeAuthorizer:
		return "authorizer"
	case TypeService:
		return "[[.ServiceName]]"
	case TypeCustomerConsole:
		return "customer-console"
	case TypeOperatorConsole:
		return "operator-console"
	case TypeObservability:
		return "observability"
	case TypeCI, TypeDeploy:
		return "."
	default:
		return m.Name
	}
}

// TargetDir returns the slot-scoped destination directory for this plugin instance.
func (p *Plugin) TargetDir() string {
	t := p.Manifest.DefaultTarget()
	switch p.Slot {
	case SlotOperatorIdP:
		if t == "idp" {
			return "operator-idp"
		}
	case SlotOperatorAuthorizer:
		if t == "authorizer" {
			return "operator-authorizer"
		}
	}
	return t
}

// DefaultSlot returns the default project slot for a plugin type.
func DefaultSlot(typ string) string {
	switch typ {
	case TypeIdP:
		return SlotIdP
	case TypeAuthorizer:
		return SlotAuthorizer
	case TypeService:
		return SlotService
	case TypeCustomerConsole:
		return SlotCustomerConsole
	case TypeOperatorConsole:
		return SlotOperatorConsole
	case TypeObservability:
		return SlotObservability
	case TypeCI:
		return SlotCI
	case TypeDeploy:
		return SlotDeploy
	default:
		return typ
	}
}

// AllowsSlot reports whether a plugin of typ may attach to slot.
func AllowsSlot(typ, slot string) bool {
	if DefaultSlot(typ) == slot {
		return true
	}
	if typ == TypeIdP && slot == SlotOperatorIdP {
		return true
	}
	if typ == TypeAuthorizer && slot == SlotOperatorAuthorizer {
		return true
	}
	return false
}

// AllowsDotGitHub reports whether a plugin type may write under .github/.
func AllowsDotGitHub(typ string) bool {
	return typ == TypeCI || typ == TypeDeploy
}

// Noise and metadata never copied from a plugin directory.
var noise = []string{".git", "node_modules", "dist", ".env", ".env.local", "*.local", ".DS_Store", "*.log"}
var rootMeta = []string{ManifestName, "plat5.yml", "plat5.local.yml", "services", "data/*.db", "data/*.db-*"}

// IsExcluded reports whether a plugin-relative path should be skipped when copying files.
// Uses POSIX path.Match against slash-normalized paths, unconditionally bans .git,
// and bans .github for non-CI/deploy plugins (C4-4).
func (p *Plugin) IsExcluded(rel string) bool {
	norm := path.Clean(filepath.ToSlash(rel))
	if norm == "." || norm == "" {
		return false
	}
	for _, seg := range strings.Split(norm, "/") {
		if fsutil.IsGitSegment(seg) {
			return true
		}
		if fsutil.IsDotGitHubSegment(seg) && (!AllowsDotGitHub(p.Manifest.Type) || seg != ".github") {
			return true
		}
	}
	base := path.Base(norm)
	for _, pat := range noise {
		if ok, _ := path.Match(pat, base); ok {
			return true
		}
	}
	for _, pat := range rootMeta {
		if ok, _ := path.Match(path.Clean(pat), norm); ok {
			return true
		}
	}
	for _, pat := range p.Manifest.Exclude {
		cleanPat := path.Clean(filepath.ToSlash(pat))
		if ok, _ := path.Match(cleanPat, norm); ok {
			return true
		}
		if ok, _ := path.Match(cleanPat, base); ok && !strings.Contains(cleanPat, "/") {
			return true
		}
	}
	return false
}

// IsRendered reports whether rel is listed in manifest.Render.
func (p *Plugin) IsRendered(rel string) bool {
	norm := path.Clean(filepath.ToSlash(rel))
	for _, r := range p.Manifest.Render {
		if path.Clean(filepath.ToSlash(r)) == norm {
			return true
		}
	}
	return false
}
