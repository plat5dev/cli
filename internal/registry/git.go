package registry

import (
	"bytes"
	"context"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/plat5dev/cli/internal/fsutil"
)

const (
	gitTimeout       = 2 * time.Minute
	maxGitOutputSize = 64 * 1024
)

// Strict allowlist for git refs (branch, tag, or commit SHA): no leading "-",
// no whitespace/control chars, no "..", no "@{".
var (
	gitRefRE        = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,254}$`)
	githubArchiveRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
)

// IsGitSource reports whether raw is a Git repository URL (SSH or HTTPS .git)
// that should be fetched via the user's git binary and auth rather than HTTP.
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
// (gitURL, subdir, ref) without confusing user@host or scheme://.
func splitGitSource(raw string) (gitURL, subdir, ref string) {
	s := strings.TrimSpace(raw)
	for _, pfx := range []string{"git+https://", "git+http://", "git+ssh://", "git+file://"} {
		if strings.HasPrefix(s, pfx) {
			s = strings.TrimPrefix(s, "git+")
			break
		}
	}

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

func validateGitRef(ref string) error {
	if ref == "" {
		return nil
	}
	if strings.HasPrefix(ref, "-") || strings.Contains(ref, "..") || strings.Contains(ref, "@{") || strings.HasSuffix(ref, "/") || strings.HasSuffix(ref, ".lock") || !gitRefRE.MatchString(ref) {
		return fmt.Errorf("invalid git ref %q", ref)
	}
	return nil
}

func validateGitHubArchiveRef(ref string) error {
	if ref == "" {
		return nil
	}
	if strings.Contains(ref, "..") || !githubArchiveRE.MatchString(ref) {
		return fmt.Errorf("invalid git ref %q", ref)
	}
	return nil
}

// validateGitURL rejects option-injection URLs/hostnames (leading "-"),
// control bytes, ext:: transport, and file:// when disallowed.
func validateGitURL(gitURL string, allowFile bool) error {
	u := strings.TrimSpace(gitURL)
	if u == "" || strings.HasPrefix(u, "-") || strings.ContainsAny(u, "\r\n\x00 \t") {
		return fmt.Errorf("invalid git URL %q", gitURL)
	}
	low := strings.ToLower(u)
	if strings.HasPrefix(low, "ext::") || strings.Contains(low, "::") {
		return fmt.Errorf("unsupported git transport in %q", gitURL)
	}
	if strings.HasPrefix(low, "file://") {
		if !allowFile {
			return fmt.Errorf("refusing file:// git URL %q from remote registry", gitURL)
		}
		parsed, err := url.Parse(u)
		if err != nil || parsed.Path == "" || strings.HasPrefix(parsed.Path, "-") {
			return fmt.Errorf("invalid file:// git URL %q", gitURL)
		}
		return nil
	}
	if strings.HasPrefix(u, "git@") {
		rest := strings.TrimPrefix(u, "git@")
		host, repoPath, ok := strings.Cut(rest, ":")
		if !ok || host == "" || repoPath == "" || strings.HasPrefix(host, "-") || strings.HasPrefix(repoPath, "-") {
			return fmt.Errorf("invalid SSH git URL %q", gitURL)
		}
		return nil
	}
	parsed, err := url.Parse(u)
	if err != nil {
		return fmt.Errorf("invalid git URL %q: %w", gitURL, err)
	}
	switch strings.ToLower(parsed.Scheme) {
	case "https", "http", "ssh":
		host := parsed.Hostname()
		if host == "" || strings.HasPrefix(host, "-") {
			return fmt.Errorf("invalid git URL host in %q", gitURL)
		}
		return nil
	default:
		return fmt.Errorf("unsupported git URL scheme %q in %q", parsed.Scheme, gitURL)
	}
}

type limitedBuffer struct {
	buf bytes.Buffer
	max int
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	rem := l.max - l.buf.Len()
	if rem > 0 {
		if len(p) > rem {
			_, _ = l.buf.Write(p[:rem])
		} else {
			_, _ = l.buf.Write(p)
		}
	}
	return len(p), nil
}

// runGit invokes git safely with hooks/fsmonitor/symlinks/ext disabled,
// a strict timeout, non-interactive prompting, and bounded output.
func runGit(args ...string) error {
	if _, err := exec.LookPath("git"); err != nil {
		return fmt.Errorf("git is required to fetch Git repositories (%w)", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), gitTimeout)
	defer cancel()

	fullArgs := append([]string{
		"-c", "core.hooksPath=/dev/null",
		"-c", "core.fsmonitor=false",
		"-c", "core.symlinks=false",
		"-c", "protocol.ext.allow=never",
	}, args...)
	cmd := exec.CommandContext(ctx, "git", fullArgs...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_ALLOW_PROTOCOL=http:https:ssh:file")
	out := &limitedBuffer{max: maxGitOutputSize}
	cmd.Stdout = out
	cmd.Stderr = out
	if err := cmd.Run(); err != nil {
		sub := "git"
		if len(args) > 0 {
			sub = args[0]
		}
		if ctx.Err() != nil {
			return fmt.Errorf("git %s timed out after %s", sub, gitTimeout)
		}
		msg := strings.TrimSpace(out.buf.String())
		if msg != "" {
			return fmt.Errorf("git %s: %s", sub, msg)
		}
		return fmt.Errorf("git %s: %w", sub, err)
	}
	return nil
}

func cloneGitRepo(gitURL, ref, dest string, allowFile bool) error {
	if err := validateGitURL(gitURL, allowFile); err != nil {
		return err
	}
	if err := validateGitRef(ref); err != nil {
		return err
	}
	if ref == "" {
		return runGit("clone", "--depth", "1", "--", gitURL, dest)
	}
	// Fast path: ref is a branch or tag name.
	if err := runGit("clone", "--depth", "1", "--branch", ref, "--", gitURL, dest); err == nil {
		return nil
	}
	// Shallow init+fetch fallback for commit SHAs (never unshallowed full clone).
	_ = os.RemoveAll(dest)
	if err := os.MkdirAll(dest, 0o755); err != nil {
		return err
	}
	if err := runGit("-C", dest, "init", "--quiet"); err != nil {
		return err
	}
	if err := runGit("-C", dest, "remote", "add", "origin", "--", gitURL); err != nil {
		return err
	}
	if err := runGit("-C", dest, "fetch", "--depth", "1", "origin", "--", ref); err != nil {
		return err
	}
	return runGit("-C", dest, "checkout", "--detach", "--force", "FETCH_HEAD")
}

// syncGitRegistry clones or updates a cached Git registry under
// $XDG_CACHE_HOME/plat5/registries/<name>/repo and returns the directory
// containing registry.yml.
func (r *Resolver) syncGitRegistry(name, source string, forceRefresh bool) (string, error) {
	if err := ValidateRegistryName(name); err != nil {
		return "", err
	}
	gitURL, subdir, ref := splitGitSource(source)
	if err := validateGitURL(gitURL, true); err != nil {
		return "", err
	}
	if err := validateGitRef(ref); err != nil {
		return "", err
	}
	cacheBase, err := CacheDir()
	if err != nil {
		return "", err
	}
	regCacheDir, err := fsutil.EnsureWithin(cacheBase, name)
	if err != nil {
		return "", err
	}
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
			fetchArgs = append(fetchArgs, "--", ref)
		}
		if err := runGit(fetchArgs...); err != nil {
			if !forceRefresh {
				return resolveSubdir(repoDir, subdir)
			}
			return "", err
		}
		if err := runGit("-C", repoDir, "checkout", "--detach", "--force", "FETCH_HEAD"); err != nil {
			return "", err
		}
		_ = fsutil.WriteFileAtomicWithDirMode(stampPath, []byte(time.Now().UTC().Format(time.RFC3339)+"\n"), 0o644, 0o755)
		return resolveSubdir(repoDir, subdir)
	}

	tmpDir := repoDir + ".tmp"
	_ = os.RemoveAll(tmpDir)
	if err := cloneGitRepo(gitURL, ref, tmpDir, true); err != nil {
		_ = os.RemoveAll(tmpDir)
		return "", err
	}
	_ = os.RemoveAll(repoDir)
	if err := os.Rename(tmpDir, repoDir); err != nil {
		_ = os.RemoveAll(tmpDir)
		return "", err
	}
	_ = fsutil.WriteFileAtomicWithDirMode(stampPath, []byte(time.Now().UTC().Format(time.RFC3339)+"\n"), 0o644, 0o755)
	return resolveSubdir(repoDir, subdir)
}

type fetchedDir struct {
	dir     string
	origin  string
	cleanup func()
}

func (r *Resolver) fetchGitDir(raw string, allowFile bool) (*fetchedDir, error) {
	gitURL, subdir, ref := splitGitSource(raw)
	if err := validateGitURL(gitURL, allowFile); err != nil {
		return nil, err
	}
	if err := validateGitRef(ref); err != nil {
		return nil, err
	}
	tmp, err := os.MkdirTemp("", "plat5-pkg-*")
	if err != nil {
		return nil, err
	}
	cleanup := func() { _ = os.RemoveAll(tmp) }

	repoDir := filepath.Join(tmp, "repo")
	if err := cloneGitRepo(gitURL, ref, repoDir, allowFile); err != nil {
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

func resolveSubdir(base, subdir string) (string, error) {
	if subdir == "" {
		return base, nil
	}
	if strings.ContainsRune(subdir, '\\') || strings.ContainsRune(subdir, 0) {
		return "", fmt.Errorf("invalid subdir %q", subdir)
	}
	clean := filepath.Clean(filepath.FromSlash(subdir))
	if filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("invalid subdir %q", subdir)
	}
	return fsutil.EnsureWithin(base, clean)
}
