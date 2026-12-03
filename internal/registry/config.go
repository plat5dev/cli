package registry

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"regexp"

	"github.com/plat5dev/cli/internal/fsutil"
	"github.com/plat5dev/cli/internal/xdg"
	"gopkg.in/yaml.v3"
)

var validRegistryNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

// ValidateRegistryName enforces single-segment safe registry alias names so
// registry cache paths cannot escape $XDG_CACHE_HOME/plat5/registries.
func ValidateRegistryName(name string) error {
	if !validRegistryNameRE.MatchString(name) {
		return fmt.Errorf("invalid registry name %q: must start with [a-z0-9] and contain only [a-z0-9._-] (max 64 chars)", name)
	}
	return nil
}

// ConfigPath returns $XDG_CONFIG_HOME/plat5/registries.yml.
func ConfigPath() (string, error) {
	dir, err := xdg.Plat5ConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "registries.yml"), nil
}

// CacheDir returns $XDG_CACHE_HOME/plat5/registries.
func CacheDir() (string, error) {
	dir, err := xdg.Plat5CacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "registries"), nil
}

// ArchiveCacheDir returns $XDG_CACHE_HOME/plat5/archives.
func ArchiveCacheDir() (string, error) {
	dir, err := xdg.Plat5CacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "archives"), nil
}

// LoadConfig loads registries.yml, implicitly ensuring the default official registry exists.
func LoadConfig() (Config, error) {
	p, err := ConfigPath()
	if err != nil {
		return Config{}, err
	}
	var cfg Config
	data, err := os.ReadFile(p)
	if err != nil && !os.IsNotExist(err) {
		return Config{}, err
	}
	if err == nil && len(bytes.TrimSpace(data)) > 0 {
		dec := yaml.NewDecoder(bytes.NewReader(data))
		dec.KnownFields(true)
		if err := dec.Decode(&cfg); err != nil {
			return Config{}, fmt.Errorf("%s: %w", p, err)
		}
	}
	for _, r := range cfg.Registries {
		if err := ValidateRegistryName(r.Name); err != nil {
			return Config{}, fmt.Errorf("%s: %w", p, err)
		}
	}
	hasDefault := false
	for _, r := range cfg.Registries {
		if r.Default || r.Name == DefaultRegistryName {
			hasDefault = true
			break
		}
	}
	if !hasDefault {
		cfg.Registries = append([]RegistryRef{{
			Name:    DefaultRegistryName,
			Source:  DefaultRegistrySource,
			Default: true,
		}}, cfg.Registries...)
	}
	return cfg, nil
}

// SaveConfig writes registries.yml atomically.
func SaveConfig(cfg Config) error {
	for _, r := range cfg.Registries {
		if err := ValidateRegistryName(r.Name); err != nil {
			return err
		}
	}
	p, err := ConfigPath()
	if err != nil {
		return err
	}
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(cfg); err != nil {
		return err
	}
	if err := enc.Close(); err != nil {
		return err
	}
	return fsutil.WriteFileAtomicWithDirMode(p, buf.Bytes(), 0o644, 0o755)
}

// ListRegistries returns all active registries with overrides applied.
func (r *Resolver) ListRegistries() ([]RegistryRef, error) {
	cfg, err := LoadConfig()
	if err != nil {
		return nil, err
	}
	out := make([]RegistryRef, len(cfg.Registries))
	copy(out, cfg.Registries)
	if r.RegistryOverride != "" {
		for i := range out {
			if out[i].Default || out[i].Name == DefaultRegistryName {
				out[i].Source = r.RegistryOverride
			}
		}
	}
	return out, nil
}

func (r *Resolver) loadRegistries() ([]loadedRegistry, error) {
	refs, err := r.ListRegistries()
	if err != nil {
		return nil, err
	}
	var out []loadedRegistry
	for _, ref := range refs {
		lr, err := r.loadOneRegistry(ref, false)
		if err != nil {
			return nil, fmt.Errorf("registry %s (%s): %w", ref.Name, ref.Source, err)
		}
		out = append(out, lr)
	}
	return out, nil
}

// Update refreshes cached index(es) and clears cached plugin archives.
// Empty name updates all registries.
func (r *Resolver) Update(name string) error {
	refs, err := r.ListRegistries()
	if err != nil {
		return err
	}
	found := false
	for _, ref := range refs {
		if name != "" && ref.Name != name {
			continue
		}
		found = true
		if _, err := r.loadOneRegistry(ref, true); err != nil {
			return fmt.Errorf("update registry %s: %w", ref.Name, err)
		}
	}
	if name != "" && !found {
		return fmt.Errorf("unknown registry %q", name)
	}
	if archiveDir, err := ArchiveCacheDir(); err == nil {
		_ = os.RemoveAll(archiveDir)
	}
	return nil
}
