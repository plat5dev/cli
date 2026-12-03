package xdg

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
)

// validProjectID enforces safe, single-segment project IDs compatible with
// Docker Compose project names and filesystem directories (no slashes, "..",
// leading hyphens, or whitespace).
var validProjectID = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)

// ValidateProjectID reports whether projectID is a valid Plat5 project ID.
func ValidateProjectID(projectID string) error {
	if !validProjectID.MatchString(projectID) {
		return fmt.Errorf("invalid project_id %q: must start with [a-z0-9] and contain only [a-z0-9_-] (max 63 chars)", projectID)
	}
	return nil
}

// ConfigHome returns $XDG_CONFIG_HOME or ~/.config (same on macOS and Linux).
func ConfigHome() (string, error) {
	if v := os.Getenv("XDG_CONFIG_HOME"); v != "" {
		return v, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".config"), nil
}

// Plat5ConfigDir is ~/.config/plat5 (or $XDG_CONFIG_HOME/plat5).
func Plat5ConfigDir() (string, error) {
	base, err := ConfigHome()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "plat5"), nil
}

// CacheHome returns $XDG_CACHE_HOME or ~/.cache (same on macOS and Linux).
func CacheHome() (string, error) {
	if v := os.Getenv("XDG_CACHE_HOME"); v != "" {
		return v, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".cache"), nil
}

// Plat5CacheDir is ~/.cache/plat5 (or $XDG_CACHE_HOME/plat5).
func Plat5CacheDir() (string, error) {
	base, err := CacheHome()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "plat5"), nil
}

// StateHome returns $XDG_STATE_HOME or ~/.local/state (same on macOS and Linux).
func StateHome() (string, error) {
	if v := os.Getenv("XDG_STATE_HOME"); v != "" {
		return v, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".local", "state"), nil
}

// Plat5StateDir is ~/.local/state/plat5 (or $XDG_STATE_HOME/plat5).
func Plat5StateDir() (string, error) {
	base, err := StateHome()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "plat5"), nil
}

// ProjectDir is state home for one validated project_id.
func ProjectDir(projectID string) (string, error) {
	if err := ValidateProjectID(projectID); err != nil {
		return "", err
	}
	base, err := Plat5StateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "projects", projectID), nil
}
