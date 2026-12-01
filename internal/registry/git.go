package registry

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/plat5dev/cli/internal/plugin"
)

// IsGitSource reports whether raw is a Git repository URL (SSH or HTTPS .git)
// that should be fetched via the user's git binary and auth (SSH agent,
// ~/.ssh/config, git credential helpers) rather than unauthenticated HTTP.
//
// Supported forms (all accept optional //subdir and @ref):
//   - git@host:owner/repo[.git][//subdir][@ref]
//   - ssh://[user@]host[:port]/owner/repo[.git][//subdir][@ref]
//   - git+https://... / git+http://... / git+ssh://... / git+file://...
//   - https://host/owner/repo.git[//subdir][@ref]
//   - http://host/owner/repo.git[//subdir][@ref]
//   - file:///path/to/repo.git[//subdir][@ref]
func IsGitSource(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" {
		return false
	}
	for _, pfx := range []string{"git@", "ssh://", "git+https://", "git+http://", "git+ssh://", "git+file://"} {
		if strings.HasPrefix(s, pfx) {
			return true
		}
	}
	if strings.HasPrefix(s, "https://") || strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "file://") {
		repoURL, _, _ := splitGitSource(s)
		return strings.HasSuffix(repoURL, ".git")
	}
	return false
}

// splitGitSource splits a Git source URL with optional //subdir and @ref into
// (gitURL, subdir, ref) without confusing the user@host separator or scheme://.
func splitGitSource(raw string) (gitURL, subdir, ref string) {
	s := strings.TrimSpace(raw)
	for _, pfx := range []string{"git+https://", "git+http://", "git+ssh://", "git+file://"} {
		if strings.HasPrefix(s, pfx) {
			s = strings.TrimPrefix(s, "git+")
			break
		}
	}

	// Determine where the authority (user@host[:port]) ends so we never treat
	// the "@" in "git@host" or "ssh://git@host/..." as a "@ref" suffix.
	pathStart := 0
	if schemeIdx := strings.Index(s, "://"); schemeIdx >= 0 {
		if slash := strings.IndexByte(s[schemeIdx+3:], '/'); slash >= 0 {
			pathStart = schemeIdx + 3 + slash
		} else {
			pathStart = len(s)
		}
	} else if colon := strings.IndexByte(s, ':'); colon >= 0 {
		pathStart = colon + 1
	}

	if lastAt := strings.LastIndexByte(s, '@'); lastAt >= pathStart && lastAt > 0 {
		ref = s[lastAt+1:]
		s = s[:lastAt]
	}

	// Find //subdir only after any scheme:// prefix.
	searchFrom := 0
	if schemeIdx := strings.Index(s, "://"); schemeIdx >= 0 {
		searchFrom = schemeIdx + 3
	}
	if relSub := strings.Index(s[searchFrom:], "//"); relSub >= 0 {
		idx := searchFrom + relSub
		gitURL = s[:idx]
		subdir = strings.Trim(s[idx+2:], "/")
	} else {
		gitURL = s
	}
	return gitURL, subdir, ref
}

func runGit(args ...string) error {
	if _, err := exec.LookPath("git"); err != nil {
		return fmt.Errorf("git is required to fetch Git repositories (%w)", err)
	}
	cmd := exec.Command("git", args...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(out.String())
		if msg != "" {
			return fmt.Errorf("git %s: %s", args[0], msg)
		}
		return fmt.Errorf("git %s: %w", args[0], err)
	}
	return nil
}

func cloneGitRepo(gitURL, ref, dest string) error {
	if ref == "" {
		return runGit("clone", "--depth", "1", "--", gitURL, dest)
	}
	// Fast path: ref is a branch or tag name.
	if err := runGit("clone", "--depth", "1", "--branch", ref, "--", gitURL, dest); err == nil {
		return nil
	}
	// Fallback: ref may be a commit SHA or non-branch refspec.
	_ = os.RemoveAll(dest)
	if err := runGit("clone", "--no-checkout", "--", gitURL, dest); err != nil {
		return err
	}
	return runGit("-C", dest, "checkout", "--force", ref)
}

// syncGitRegistry clones or updates a cached Git registry under
// $XDG_CACHE_HOME/plat5/registries/<name>/repo and returns the directory
// containing registry.yml.
func (r *Resolver) syncGitRegistry(name, source string, forceRefresh bool) (string, error) {
	gitURL, subdir, ref := splitGitSource(source)
	cacheBase, err := CacheDir()
	if err != nil {
		return "", err
	}
	regCacheDir := filepath.Join(cacheBase, name)
	repoDir := filepath.Join(regCacheDir, "repo")
	stampPath := filepath.Join(regCacheDir, ".fetched")

	hasClone := false
	if st, err := os.Stat(filepath.Join(repoDir, ".git")); err == nil && st.IsDir() {
		hasClone = true
	}

	if hasClone && !forceRefresh {
		if st, err := os.Stat(stampPath); err == nil && time.Since(st.ModTime()) < 15*time.Minute {
			return resolveSubdir(repoDir, subdir)
		}
	}

	if err := os.MkdirAll(regCacheDir, 0o755); err != nil {
		return "", err
	}

	if hasClone {
		fetchArgs := []string{"-C", repoDir, "fetch", "--depth", "1", "origin"}
		if ref != "" {
			fetchArgs = append(fetchArgs, ref)
		}
		if err := runGit(fetchArgs...); err != nil {
			if !forceRefresh {
				// Offline fallback: reuse the existing cached clone.
				return resolveSubdir(repoDir, subdir)
			}
			return "", err
		}
		if err := runGit("-C", repoDir, "checkout", "--force", "FETCH_HEAD"); err != nil {
			return "", err
		}
		_ = os.WriteFile(stampPath, []byte(time.Now().UTC().Format(time.RFC3339)+"\n"), 0o644)
		return resolveSubdir(repoDir, subdir)
	}

	tmpDir := repoDir + ".tmp"
	_ = os.RemoveAll(tmpDir)
	if err := cloneGitRepo(gitURL, ref, tmpDir); err != nil {
		_ = os.RemoveAll(tmpDir)
		return "", err
	}
	_ = os.RemoveAll(repoDir)
	if err := os.Rename(tmpDir, repoDir); err != nil {
		_ = os.RemoveAll(tmpDir)
		return "", err
	}
	_ = os.WriteFile(stampPath, []byte(time.Now().UTC().Format(time.RFC3339)+"\n"), 0o644)
	return resolveSubdir(repoDir, subdir)
}

type fetchedDir struct {
	dir     string
	origin  string
	cleanup func()
}

func (r *Resolver) fetchGitDir(raw string) (*fetchedDir, error) {
	gitURL, subdir, ref := splitGitSource(raw)
	tmp, err := os.MkdirTemp("", "plat5-pkg-*")
	if err != nil {
		return nil, err
	}
	cleanup := func() { _ = os.RemoveAll(tmp) }

	repoDir := filepath.Join(tmp, "repo")
	if err := cloneGitRepo(gitURL, ref, repoDir); err != nil {
		cleanup()
		return nil, fmt.Errorf("clone %s: %w", raw, err)
	}
	root, err := resolveSubdir(repoDir, subdir)
	if err != nil {
		cleanup()
		return nil, fmt.Errorf("%s: %w", raw, err)
	}
	return &fetchedDir{dir: root, origin: raw, cleanup: cleanup}, nil
}

func (r *Resolver) fetchGitPlugin(raw string) (*plugin.Plugin, error) {
	fd, err := r.fetchGitDir(raw)
	if err != nil {
		return nil, err
	}
	p, err := plugin.LoadDir(fd.dir)
	if err != nil {
		fd.cleanup()
		return nil, fmt.Errorf("%s: %w", raw, err)
	}
	p.Origin = fd.origin
	p.SetCleanup(fd.cleanup)
	return p, nil
}

func resolveSubdir(base, subdir string) (string, error) {
	if subdir == "" {
		return base, nil
	}
	clean := filepath.Clean(filepath.FromSlash(subdir))
	if filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("invalid subdir %q", subdir)
	}
	return filepath.Join(base, clean), nil
}
