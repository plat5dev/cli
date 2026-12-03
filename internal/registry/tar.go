package registry

import (
	"archive/tar"
	"compress/gzip"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/plat5dev/cli/internal/fsutil"
)

// extractTarGz safely extracts a gzipped tar archive into dest:
//   - enforces entry count and total extracted byte caps
//   - rejects path traversal, absolute paths, symlinks, hardlinks, and device nodes
//   - skips .git entries unconditionally
//   - masks file modes to safe owner-writable permissions ((mode & 0755) | 0600)
func extractTarGz(r io.Reader, dest string) error {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return err
	}
	defer func() { _ = gz.Close() }()
	tr := tar.NewReader(gz)
	var (
		totalWritten int64
		entries      int
	)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if hdr.Typeflag == tar.TypeXGlobalHeader || hdr.Typeflag == tar.TypeXHeader {
			continue
		}
		entries++
		if entries > maxArchiveEntries {
			return fmt.Errorf("archive exceeds %d entry safety limit", maxArchiveEntries)
		}
		if strings.ContainsRune(hdr.Name, '\\') || strings.ContainsRune(hdr.Name, 0) {
			return fmt.Errorf("tar path contains invalid characters: %q", hdr.Name)
		}
		cleanSlash := path.Clean(strings.TrimPrefix(hdr.Name, "./"))
		if cleanSlash == "." {
			if hdr.Typeflag == tar.TypeDir {
				continue
			}
			return fmt.Errorf("tar path escapes archive: %s", hdr.Name)
		}
		if strings.HasPrefix(cleanSlash, "/") || cleanSlash == ".." || strings.HasPrefix(cleanSlash, "../") {
			return fmt.Errorf("tar path escapes archive: %s", hdr.Name)
		}
		// Never extract .git metadata from untrusted tarballs.
		skipGit := false
		for _, seg := range strings.Split(cleanSlash, "/") {
			if seg == ".git" {
				skipGit = true
				break
			}
		}
		if skipGit {
			continue
		}

		target, err := fsutil.EnsureWithin(dest, filepath.FromSlash(cleanSlash))
		if err != nil {
			return fmt.Errorf("tar path escapes archive: %w", err)
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			perm := fsutil.SafeFilePerm(hdr.FileInfo().Mode())
			out, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, perm)
			if err != nil {
				return err
			}
			remaining := maxExtractedBytes - totalWritten
			n, err := io.Copy(out, io.LimitReader(tr, remaining+1))
			if err != nil {
				_ = out.Close()
				return err
			}
			totalWritten += n
			if totalWritten > maxExtractedBytes {
				_ = out.Close()
				return fmt.Errorf("archive exceeds %d byte extraction limit", maxExtractedBytes)
			}
			if err := out.Close(); err != nil {
				return err
			}
		case tar.TypeSymlink, tar.TypeLink:
			// Ignore or refuse links inside downloaded plugin archives to prevent symlink escapes.
			return fmt.Errorf("tar archive contains unsupported link entry %q", hdr.Name)
		default:
			return fmt.Errorf("tar archive contains unsupported entry type %q for %q", hdr.Typeflag, hdr.Name)
		}
	}
}
