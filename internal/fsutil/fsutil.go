// Package fsutil provides atomic file writing and path containment helpers
// shared across CLI state, auth credentials, config output, and blueprint apply.
package fsutil

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// WriteFileAtomic writes data to path atomically via a temporary file in the
// same directory, setting mode, fsyncing the file, and renaming into place.
func WriteFileAtomic(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return writeFileAtomicInDir(dir, path, data, mode)
}

// WriteFileAtomicWithDirMode behaves like WriteFileAtomic but creates parent
// directories with dirMode (for workspace files such as 0o755 vs state 0o700).
func WriteFileAtomicWithDirMode(path string, data []byte, mode, dirMode os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, dirMode); err != nil {
		return err
	}
	return writeFileAtomicInDir(dir, path, data, mode)
}

func writeFileAtomicInDir(dir, path string, data []byte, mode os.FileMode) error {
	tmp, err := os.CreateTemp(dir, ".plat5-tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// EnsureWithin verifies that candidate resolves inside baseDir after cleaning
// and symlink resolution of any existing ancestor path, preventing directory
// traversal and symlink escapes.
func EnsureWithin(baseDir, candidate string) (string, error) {
	absBase, err := filepath.Abs(baseDir)
	if err != nil {
		return "", fmt.Errorf("resolve base %q: %w", baseDir, err)
	}
	realBase, err := evalExistingPath(absBase)
	if err != nil {
		return "", fmt.Errorf("resolve base symlinks %q: %w", baseDir, err)
	}

	absCand := candidate
	if !filepath.IsAbs(absCand) {
		absCand = filepath.Join(absBase, candidate)
	}
	absCand = filepath.Clean(absCand)
	if !isSubpath(absBase, absCand) {
		return "", fmt.Errorf("path %q escapes %q", candidate, baseDir)
	}

	realCand, err := evalExistingPath(absCand)
	if err != nil {
		return "", fmt.Errorf("resolve path symlinks %q: %w", candidate, err)
	}
	if !isSubpath(realBase, realCand) {
		return "", fmt.Errorf("path %q escapes %q via symlink", candidate, baseDir)
	}
	return realCand, nil
}

// ResolveNoSymlinkTarget verifies target resolves inside baseDir without
// escaping via symlinks and that target itself is not a symlink. It returns
// the symlink-resolved target path and its slash-separated path relative to
// the symlink-resolved baseDir so callers can re-validate canonical targets
// (e.g., preventing an in-tree symlink `sub -> .git` from writing into `.git/`).
func ResolveNoSymlinkTarget(baseDir, target string) (string, string, error) {
	absBase, err := filepath.Abs(baseDir)
	if err != nil {
		return "", "", fmt.Errorf("resolve base %q: %w", baseDir, err)
	}
	realBase, err := evalExistingPath(absBase)
	if err != nil {
		return "", "", fmt.Errorf("resolve base symlinks %q: %w", baseDir, err)
	}
	realCand, err := EnsureWithin(baseDir, target)
	if err != nil {
		return "", "", err
	}
	if fi, err := os.Lstat(target); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 {
			return "", "", fmt.Errorf("refusing to write through symlink %q", target)
		}
	} else if !os.IsNotExist(err) {
		return "", "", err
	}
	rel, err := filepath.Rel(realBase, realCand)
	if err != nil {
		return "", "", fmt.Errorf("relative resolved path for %q: %w", target, err)
	}
	return realCand, filepath.ToSlash(rel), nil
}

// CheckNoSymlinkTarget fails if path itself exists as a symlink or any existing
// ancestor under baseDir is a symlink escaping baseDir.
func CheckNoSymlinkTarget(baseDir, target string) error {
	_, _, err := ResolveNoSymlinkTarget(baseDir, target)
	return err
}

// SafeFilePerm masks archive/source file permissions to safe owner-writable
// modes: strips setuid/setgid/sticky and world/group write bits, ensuring 0600+.
func SafeFilePerm(mode os.FileMode) os.FileMode {
	return (mode.Perm() & 0o755) | 0o600
}

var ntfsGitHashRE = regexp.MustCompile(`^gi[0-9a-f]{4}~[0-9]$`)

// NormalizePathSegment strips any NTFS Alternate Data Stream suffix (`:...`),
// trims trailing dots and spaces, and lowercases seg, matching Windows and
// case-insensitive filesystem canonicalization.
func NormalizePathSegment(seg string) string {
	if i := strings.IndexByte(seg, ':'); i >= 0 {
		seg = seg[:i]
	}
	return strings.ToLower(strings.TrimRight(seg, ". "))
}

// IsGitSegment reports whether a path segment names .git or a case, trailing
// dot/space, NTFS ADS, or Windows 8.3 short-name / collision-hash alias
// (e.g. .GIT, .git., .git::$INDEX_ALLOCATION, git~1, .git~1, github~1,
// gi7d4f~1).
func IsGitSegment(seg string) bool {
	clean := NormalizePathSegment(seg)
	if clean == ".git" {
		return true
	}
	if strings.Contains(clean, "~") && (strings.HasPrefix(clean, "git") || strings.HasPrefix(clean, ".git")) {
		return true
	}
	if ntfsGitHashRE.MatchString(clean) {
		return true
	}
	return false
}

// IsDotGitHubSegment reports whether a path segment names .github
// (case-insensitively and ignoring trailing dots/spaces).
func IsDotGitHubSegment(seg string) bool {
	return NormalizePathSegment(seg) == ".github"
}

func evalExistingPath(p string) (string, error) {
	var tail []string
	cur := filepath.Clean(p)
	for {
		real, err := filepath.EvalSymlinks(cur)
		if err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				real = filepath.Join(real, tail[i])
			}
			return real, nil
		}
		if !os.IsNotExist(err) {
			return "", err
		}
		if fi, lerr := os.Lstat(cur); lerr == nil && fi.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("dangling symlink %q", cur)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return p, nil
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

func isSubpath(base, target string) bool {
	rel, err := filepath.Rel(base, target)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
