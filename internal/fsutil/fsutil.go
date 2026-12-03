// Package fsutil provides atomic file writing and path containment helpers
// shared across CLI state, auth credentials, config output, and blueprint apply.
package fsutil

import (
	"fmt"
	"os"
	"path/filepath"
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

// CheckNoSymlinkTarget fails if path itself exists as a symlink or any existing
// ancestor under baseDir is a symlink escaping baseDir.
func CheckNoSymlinkTarget(baseDir, target string) error {
	if _, err := EnsureWithin(baseDir, target); err != nil {
		return err
	}
	if fi, err := os.Lstat(target); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing to write through symlink %q", target)
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	return nil
}

// SafeFilePerm masks archive/source file permissions to safe owner-writable
// modes: strips setuid/setgid/sticky and world/group write bits, ensuring 0600+.
func SafeFilePerm(mode os.FileMode) os.FileMode {
	return (mode.Perm() & 0o755) | 0o600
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
