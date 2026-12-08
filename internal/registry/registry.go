// Package registry manages first-party and third-party Plat5 plugin registries,
// version resolution against CLI semver constraints, and plugin fetching.
package registry

import (
	"bytes"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/plat5dev/cli/internal/config"
	"github.com/plat5dev/cli/internal/fsutil"
	"github.com/plat5dev/cli/internal/plugin"
	"gopkg.in/yaml.v3"
)

const (
	IndexFileName         = "registry.yml"
	DefaultRegistryName   = "official"
	DefaultRegistrySource = "plat5dev/registry"
	DefaultRef            = "master"

	maxIndexBytes        = 10 << 20  // 10 MiB
	maxArchiveBytes      = 100 << 20 // 100 MiB
	maxExtractedBytes    = 250 << 20 // 250 MiB
	maxArchiveEntries    = 10000
	maxDecompressedBytes = maxExtractedBytes + int64(maxArchiveEntries)*4096
)

// Index is a registry's registry.yml.
type Index struct {
	Schema      int     `yaml:"schema"`
	Name        string  `yaml:"name"`
	Description string  `yaml:"description"`
	Entries     []Entry `yaml:"entries"`
}

// Entry is one plugin in a registry index.
type Entry struct {
	ID          string    `yaml:"id"`
	Type        string    `yaml:"type"`
	Description string    `yaml:"description"`
	Tags        []string  `yaml:"tags"`
	Deprecated  string    `yaml:"deprecated"`
	Versions    []Version `yaml:"versions"`
}

// Version is one released version of a registry entry.
type Version struct {
	Version string `yaml:"version"`
	CLI     string `yaml:"cli"`
	Path    string `yaml:"path"`
	Source  string `yaml:"source"`
	SHA256  string `yaml:"sha256"`
}

// Config is $XDG_CONFIG_HOME/plat5/registries.yml.
type Config struct {
	Registries []RegistryRef `yaml:"registries"`
}

// RegistryRef is one configured registry.
type RegistryRef struct {
	Name    string `yaml:"name"`
	Source  string `yaml:"source"`
	Default bool   `yaml:"default,omitempty"`
}

// SearchResult is one plugin matched by Resolver.Search.
type SearchResult struct {
	Registry    string
	Entry       Entry
	Compatible  bool
	LatestMatch *Version
}

// Example is a resolved standalone runnable Plat5 project directory.
type Example struct {
	ID      string
	Dir     string
	Origin  string
	cleanup func()
}

// Close removes any temporary directory associated with a downloaded example.
func (e *Example) Close() {
	if e != nil && e.cleanup != nil {
		e.cleanup()
		e.cleanup = nil
	}
}

var (
	sha256HexRE     = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)
	localRepoNameRE = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
)

func isSafeLocalRepoName(name string) bool {
	if name == "" || name == "." || name == ".." {
		return false
	}
	if strings.ContainsAny(name, `/\`) {
		return false
	}
	return localRepoNameRE.MatchString(name)
}

// ParseIndex strictly decodes and validates registry.yml.
func ParseIndex(data []byte) (Index, error) {
	var idx Index
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&idx); err != nil {
		return Index{}, err
	}
	if err := idx.Validate(); err != nil {
		return Index{}, err
	}
	return idx, nil
}

// Validate checks registry.yml invariants including path containment and semver syntax.
func (idx Index) Validate() error {
	if idx.Schema != 1 {
		return fmt.Errorf("schema must be 1 (got %d)", idx.Schema)
	}
	if strings.TrimSpace(idx.Name) == "" {
		return fmt.Errorf("name is required")
	}
	seen := map[string]bool{}
	for _, e := range idx.Entries {
		if strings.TrimSpace(e.ID) == "" {
			return fmt.Errorf("entry id is required")
		}
		if seen[e.ID] {
			return fmt.Errorf("duplicate entry id %q", e.ID)
		}
		seen[e.ID] = true
		if strings.TrimSpace(e.Type) == "" {
			return fmt.Errorf("entry %s: type is required", e.ID)
		}
		if !plugin.IsValidRegistryType(e.Type) {
			return fmt.Errorf("entry %s: unknown type %q", e.ID, e.Type)
		}
		if len(e.Versions) == 0 {
			return fmt.Errorf("entry %s: at least one version is required", e.ID)
		}
		for _, v := range e.Versions {
			if _, ok := config.CompareSemver(v.Version, v.Version); !ok {
				return fmt.Errorf("entry %s: invalid version %q", e.ID, v.Version)
			}
			if v.CLI != "" && !config.IsValidCLIConstraint(v.CLI) {
				return fmt.Errorf("entry %s@%s: invalid cli constraint %q", e.ID, v.Version, v.CLI)
			}
			if (v.Path == "") == (v.Source == "") {
				return fmt.Errorf("entry %s@%s: must set exactly one of path or source", e.ID, v.Version)
			}
			if v.Path != "" {
				if err := plugin.ValidateSafeRelPath(fmt.Sprintf("entry %s@%s path", e.ID, v.Version), v.Path, false, false); err != nil {
					return err
				}
			}
			if v.SHA256 != "" && !sha256HexRE.MatchString(strings.TrimSpace(v.SHA256)) {
				return fmt.Errorf("entry %s@%s: sha256 must be 64 hex characters", e.ID, v.Version)
			}
		}
	}
	return nil
}

// Resolver resolves plugin references from registries, GitHub repos/subpaths,
// archive URLs, or local directories.
type Resolver struct {
	SourcesDir       string
	RegistryOverride string
	Ref              string
	HTTPClient       *http.Client
	GitHubBase       string
	CLIVersion       string
}

func (r *Resolver) client() *http.Client {
	if r.HTTPClient != nil {
		return r.HTTPClient
	}
	return &http.Client{Timeout: 60 * time.Second}
}

func (r *Resolver) githubBase() string {
	if r.GitHubBase != "" {
		return strings.TrimRight(r.GitHubBase, "/")
	}
	return "https://github.com"
}

func (r *Resolver) cliVersion() string {
	if r.CLIVersion != "" {
		return r.CLIVersion
	}
	return config.CLIVersion
}

func (r *Resolver) defaultRef() string {
	if r.Ref != "" {
		return r.Ref
	}
	return DefaultRef
}

type loadedRegistry struct {
	Ref      RegistryRef
	Index    Index
	LocalDir string
	// Remote reports whether this registry came from a remote (non-local, non-file://) source.
	Remote bool
}

// Search lists entries across all configured registries matching query and optional type.
func (r *Resolver) Search(query, filterType string) ([]SearchResult, error) {
	regs, err := r.loadRegistries()
	if err != nil {
		return nil, err
	}
	q := strings.ToLower(strings.TrimSpace(query))
	var out []SearchResult
	for _, lr := range regs {
		for _, e := range lr.Index.Entries {
			if filterType != "" && e.Type != filterType {
				continue
			}
			if q != "" && !matchesQuery(e, q) {
				continue
			}
			v := selectCompatibleVersion(e.Versions, r.cliVersion())
			out = append(out, SearchResult{
				Registry:    lr.Ref.Name,
				Entry:       e,
				Compatible:  v != nil,
				LatestMatch: v,
			})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Entry.Type != out[j].Entry.Type {
			return out[i].Entry.Type < out[j].Entry.Type
		}
		if out[i].Registry != out[j].Registry {
			return out[i].Registry < out[j].Registry
		}
		return out[i].Entry.ID < out[j].Entry.ID
	})
	return out, nil
}

func matchesQuery(e Entry, q string) bool {
	if strings.Contains(strings.ToLower(e.ID), q) || strings.Contains(strings.ToLower(e.Description), q) {
		return true
	}
	for _, tag := range e.Tags {
		if strings.Contains(strings.ToLower(tag), q) {
			return true
		}
	}
	return false
}

// ResolveLocalSourceDir resolves an external registry version's source:
// (e.g. "plat5dev/templates//services/go-fiber-service@v0.1.4") against a local
// checkout directory under sourcesDir without making any network calls.
// Returns ("", false, nil) when no matching local checkout exists.
func ResolveLocalSourceDir(sourcesDir, src string) (string, bool, error) {
	if strings.TrimSpace(sourcesDir) == "" {
		return "", false, nil
	}
	trimmed := strings.TrimSpace(src)
	if trimmed == "" || IsGitSource(trimmed) || strings.HasPrefix(trimmed, "https://") || strings.HasPrefix(trimmed, "http://") {
		return "", false, nil
	}
	repo, subdir, _ := splitRepoSubdirRef(trimmed)
	rest, ok := strings.CutPrefix(repo, "plat5dev/")
	if !ok {
		return "", false, nil
	}
	if !isSafeLocalRepoName(rest) {
		return "", true, fmt.Errorf("invalid local source repository %q", rest)
	}
	localRepo, err := fsutil.EnsureWithin(sourcesDir, rest)
	if err != nil {
		return "", true, err
	}
	fi, err := os.Stat(localRepo)
	if err != nil || !fi.IsDir() {
		return "", false, nil
	}
	if subdir == "" {
		return localRepo, true, nil
	}
	if err := plugin.ValidateSafeRelPath("subdir", subdir, false, false); err != nil {
		return "", true, err
	}
	dir, err := fsutil.EnsureWithin(localRepo, filepath.FromSlash(subdir))
	if err != nil {
		return "", true, err
	}
	return dir, true, nil
}

// ValidateDir checks a registry directory's registry.yml and every inline plugin manifest.
func ValidateDir(dir string) ([]string, error) {
	return ValidateDirWithSources(dir, "")
}

// ValidateDirWithSources checks a registry directory's registry.yml, every inline
// plugin manifest, and (offline, without network calls) any external source: entries
// whose local checkout exists under sourcesDir.
func ValidateDirWithSources(dir, sourcesDir string) ([]string, error) {
	data, err := os.ReadFile(filepath.Join(dir, IndexFileName))
	if err != nil {
		return nil, err
	}
	idx, err := ParseIndex(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", IndexFileName, err)
	}
	var problems []string
	for _, e := range idx.Entries {
		for _, v := range e.Versions {
			var pDir, refLabel string
			switch {
			case v.Path != "":
				refLabel = v.Path
				pDir, err = fsutil.EnsureWithin(dir, filepath.FromSlash(v.Path))
				if err != nil {
					problems = append(problems, fmt.Sprintf("%s@%s (%s): %v", e.ID, v.Version, refLabel, err))
					continue
				}
			case v.Source != "":
				refLabel = v.Source
				var found bool
				pDir, found, err = ResolveLocalSourceDir(sourcesDir, v.Source)
				if !found {
					continue
				}
				if err != nil {
					problems = append(problems, fmt.Sprintf("%s@%s (%s): %v", e.ID, v.Version, refLabel, err))
					continue
				}
			default:
				continue
			}
			if e.Type == plugin.TypeExample {
				if _, err := os.Stat(filepath.Join(pDir, config.ConfigFileName)); err != nil {
					problems = append(problems, fmt.Sprintf("%s@%s (%s): missing %s", e.ID, v.Version, refLabel, config.ConfigFileName))
				}
				continue
			}
			p, err := plugin.LoadDir(pDir)
			if err != nil {
				problems = append(problems, fmt.Sprintf("%s@%s (%s): %v", e.ID, v.Version, refLabel, err))
				continue
			}
			if p.Manifest.Type != e.Type {
				problems = append(problems, fmt.Sprintf("%s@%s: registry type %q != manifest type %q", e.ID, v.Version, e.Type, p.Manifest.Type))
			}
			if p.Manifest.Name != e.ID {
				problems = append(problems, fmt.Sprintf("%s@%s: registry id %q != manifest name %q", e.ID, v.Version, e.ID, p.Manifest.Name))
			}
		}
	}
	return problems, nil
}
