package cmd

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/plat5dev/cli/internal/auth"
	"github.com/plat5dev/cli/internal/config"
	"github.com/plat5dev/cli/internal/controlplane"
	"github.com/spf13/cobra"
)

const defaultControlPlaneURL = "http://localhost:5402"

// controlPlaneFlags holds the per-command control-plane connection & auth flags.
type controlPlaneFlags struct {
	url          string
	token        string
	tokenFile    string
	tokenCmd     string
	oidcAudience string
}

func (f *controlPlaneFlags) addURLFlag(cmd *cobra.Command) {
	cmd.Flags().StringVar(&f.url, "control-plane-url", "", "Control plane admin URL (or PLAT5_CONTROL_PLANE_URL). Default: plat5.local.yml, else "+defaultControlPlaneURL)
}

func (f *controlPlaneFlags) addFlags(cmd *cobra.Command) {
	f.addURLFlag(cmd)
	cmd.Flags().StringVar(&f.token, "token", "", "Control plane bearer token / JWT (or PLAT5_TOKEN). Local loopback default: plat5.local.yml admin_token, else "+config.DefaultAdminToken)
	cmd.Flags().StringVar(&f.tokenFile, "token-file", "", "Path to a file containing a bearer token / JWT (or PLAT5_TOKEN_FILE)")
	cmd.Flags().StringVar(&f.tokenCmd, "token-cmd", "", "External command printing a bearer token / JWT to stdout (or PLAT5_TOKEN_CMD)")
	cmd.Flags().StringVar(&f.oidcAudience, "oidc-audience", "", "Audience requested for CI OIDC tokens (or PLAT5_OIDC_AUDIENCE; default: control-plane URL)")
}

func (f *controlPlaneFlags) anySet(cmd *cobra.Command) bool {
	for _, name := range []string{"control-plane-url", "token", "token-file", "token-cmd", "oidc-audience"} {
		if cmd.Flags().Changed(name) {
			return true
		}
	}
	return false
}

func (f *controlPlaneFlags) validateMutualExclusion() error {
	n := 0
	if strings.TrimSpace(f.token) != "" {
		n++
	}
	if strings.TrimSpace(f.tokenFile) != "" {
		n++
	}
	if strings.TrimSpace(f.tokenCmd) != "" {
		n++
	}
	if n > 1 {
		return fmt.Errorf("cannot combine --token, --token-file, and --token-cmd")
	}
	return nil
}

func (f *controlPlaneFlags) resolveURL() (string, error) {
	url := firstNonEmpty(strings.TrimSpace(f.url), strings.TrimSpace(os.Getenv("PLAT5_CONTROL_PLANE_URL")))
	if url != "" {
		return strings.TrimRight(url, "/"), nil
	}
	cfg, err := loadLocalProjectIfPresent("")
	if err != nil {
		return "", err
	}
	if cfg != nil && cfg.ControlPlaneURL != "" {
		return strings.TrimRight(cfg.ControlPlaneURL, "/"), nil
	}
	return defaultControlPlaneURL, nil
}

// resolveClient builds an authenticated controlplane.Client using strict
// credential precedence and fail-closed remote authentication (C4-3):
//  1. Explicit CLI flags (mutually exclusive): --token, --token-file, --token-cmd
//  2. Environment variables: PLAT5_TOKEN, PLAT5_TOKEN_FILE, PLAT5_TOKEN_CMD
//  3. Cached `plat5 login` OIDC credential for the target URL (flock-locked auto-refresh)
//  4. Native CI OIDC (GitHub Actions ACTIONS_ID_TOKEN_REQUEST_URL, GitLab PLAT5_OIDC_TOKEN)
//  5. Loopback URLs only: local plat5.local.yml admin_token, else dev-admin-token
//
// Remote (non-loopback) control planes fail closed if no credential is available
// or if credentials.json fails to load.
func (f *controlPlaneFlags) resolveClient(ctx context.Context) (*controlplane.Client, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := f.validateMutualExclusion(); err != nil {
		return nil, err
	}

	url := firstNonEmpty(strings.TrimSpace(f.url), strings.TrimSpace(os.Getenv("PLAT5_CONTROL_PLANE_URL")))

	var token string
	switch {
	case strings.TrimSpace(f.token) != "":
		token = strings.TrimSpace(f.token)
	case strings.TrimSpace(f.tokenFile) != "":
		t, err := auth.ReadTokenFile(strings.TrimSpace(f.tokenFile))
		if err != nil {
			return nil, err
		}
		token = t
	case strings.TrimSpace(f.tokenCmd) != "":
		cmdCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		t, err := auth.ExecTokenCmd(cmdCtx, strings.TrimSpace(f.tokenCmd))
		cancel()
		if err != nil {
			return nil, err
		}
		token = t
	default:
		if v := strings.TrimSpace(os.Getenv("PLAT5_TOKEN")); v != "" {
			token = v
		} else if v := strings.TrimSpace(os.Getenv("PLAT5_TOKEN_FILE")); v != "" {
			t, err := auth.ReadTokenFile(v)
			if err != nil {
				return nil, err
			}
			token = t
		} else if v := strings.TrimSpace(os.Getenv("PLAT5_TOKEN_CMD")); v != "" {
			cmdCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
			t, err := auth.ExecTokenCmd(cmdCtx, v)
			cancel()
			if err != nil {
				return nil, err
			}
			token = t
		}
	}

	var localCfg *config.Resolved
	if url == "" {
		cfg, err := loadLocalProjectIfPresent("")
		if err != nil {
			return nil, err
		}
		localCfg = cfg
		if localCfg != nil && localCfg.ControlPlaneURL != "" {
			url = localCfg.ControlPlaneURL
		}
	}
	url = strings.TrimRight(firstNonEmpty(url, defaultControlPlaneURL), "/")
	isLoopback := config.IsLoopbackURL(url)

	if token == "" {
		store, err := auth.DefaultStore()
		if err != nil {
			if !isLoopback {
				return nil, fmt.Errorf("load credential store for %s: %w", url, err)
			}
		} else {
			cred, err := store.Update(url, func(cur *auth.StoredCredential) (*auth.StoredCredential, bool, error) {
				if cur == nil {
					return nil, false, nil
				}
				if !cur.Expired(time.Now()) {
					return cur, false, nil
				}
				if cur.RefreshToken == "" {
					return nil, false, fmt.Errorf("cached session for %s expired; run \"plat5 login\"", url)
				}
				refreshCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
				refreshed, rerr := auth.RefreshToken(refreshCtx, nil, cur)
				cancel()
				if rerr != nil {
					return nil, false, fmt.Errorf("cached session for %s expired and refresh failed (%w); run \"plat5 login\"", url, rerr)
				}
				return refreshed, true, nil
			})
			if err != nil {
				return nil, err
			}
			if cred != nil {
				token = cred.ActiveToken()
			}
		}
	}

	if token == "" {
		aud := firstNonEmpty(strings.TrimSpace(f.oidcAudience), strings.TrimSpace(os.Getenv("PLAT5_OIDC_AUDIENCE")), url)
		ghCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		ghTok, err := auth.FetchGitHubOIDC(ghCtx, nil, aud)
		cancel()
		if err != nil {
			return nil, err
		}
		if ghTok != "" {
			token = ghTok
		} else if glTok := auth.GitLabOIDCToken(); glTok != "" {
			token = glTok
		}
	}

	if token == "" {
		if !isLoopback {
			return nil, fmt.Errorf("no credentials for remote control plane %s: run \"plat5 login --control-plane-url %s\" or provide --token / PLAT5_TOKEN / --token-file / --token-cmd", url, url)
		}
		if localCfg == nil {
			cfg, err := loadLocalProjectIfPresent(url)
			if err != nil {
				return nil, err
			}
			localCfg = cfg
		}
		if localCfg != nil && localCfg.AdminToken != "" {
			token = localCfg.AdminToken
		}
		token = firstNonEmpty(token, config.DefaultAdminToken)
	}

	return controlplane.New(url, token), nil
}
