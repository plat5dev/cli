package cmd

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/plat5dev/cli/internal/config"
	"github.com/plat5dev/cli/internal/prompt"
	"github.com/plat5dev/cli/internal/stack"
	"github.com/plat5dev/cli/internal/state"
)

var errNoApp = errors.New("no app: set app.compose in plat5.local.yml")

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func loadConfig() (config.Resolved, error) {
	return config.Load(config.Overrides{})
}

func loadConfigWithOverrides(o config.Overrides) (config.Resolved, error) {
	return config.Load(o)
}

func loadLocalProjectIfPresent(urlOverride string) (*config.Resolved, error) {
	cfg, err := config.Load(config.Overrides{ControlPlaneURL: urlOverride})
	if err == nil {
		return &cfg, nil
	}
	if errors.Is(err, config.ErrNoProject{}) {
		return nil, nil
	}
	return nil, err
}

// stackFromState reconstructs the stack matching the last start's active modules,
// falling back to all configured modules when state.json has no module list yet
// (prevents empty-state `-x auth` crashes in status/logs).
func stackFromState(cfg config.Resolved, st state.State) (*stack.Stack, error) {
	var exclude []string
	if len(st.Modules) > 0 {
		for _, m := range config.Modules {
			if cfg.Modules[m] && !contains(st.Modules, m) {
				exclude = append(exclude, m)
			}
		}
	}
	return stack.New(cfg, exclude)
}

// validateSourcesDir verifies --sources points to an existing directory when set.
func validateSourcesDir(raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	abs, err := filepath.Abs(prompt.ExpandPath(raw))
	if err != nil {
		return "", err
	}
	fi, err := os.Stat(abs)
	if err != nil || !fi.IsDir() {
		return "", fmt.Errorf("--sources %s: no directory at %s", raw, abs)
	}
	return abs, nil
}
