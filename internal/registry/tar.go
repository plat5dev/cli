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
//   - enforces total decompressed stream, entry count (including PAX headers),
//     and total extracted byte caps
//   - rejects path traversal, absolute paths, colons (NTFS ADS), symlinks,
//     hardlinks, and device nodes
//   - rejects .git entries (including case, trailing-dot/space, NTFS ADS, and
//     8.3 variants) and non-canonical .github variants unconditionally
//   - masks file modes to safe owner-writable permissions ((mode & 0755) | 0600)
func extractTarGz(r io.Reader, dest string) error {
	return extractTarGzWithLimits(r, dest, maxArchiveEntries, maxExtractedBytes, maxDecompressedBytes)
}

func extractTarGzWithLimits(r io.Reader, dest string, maxEntries int, maxExtracted, maxDecompressed int64) error {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return err
	}
	defer func() { _ = gz.Close() }()
	lr := &io.LimitedReader{R: gz, N: maxDecompressed + 1}
	tr := tar.NewReader(lr)
	var (
		totalWritten int64
		entries      int
	)
	for {
		hdr, err := tr.Next()
		if lr.N <= 0 {
			return fmt.Errorf("archive exceeds %d byte decompressed safety limit", maxDecompressed)
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		entries++
		if entries > maxEntries {
			return fmt.Errorf("archive exceeds %d entry safety limit", maxEntries)
		}
		if hdr.Typeflag == tar.TypeXGlobalHeader || hdr.Typeflag == tar.TypeXHeader {
			continue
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
		// Unconditionally reject .git metadata (including case, trailing-dot/space,
		// NTFS ADS, and Windows 8.3 short-name variants), non-canonical .github
		// variants, and any ':' path segment.
		for _, seg := range strings.Split(cleanSlash, "/") {
			if fsutil.IsGitSegment(seg) {
				return fmt.Errorf("tar path must not target .git: %q", hdr.Name)
			}
			if fsutil.IsDotGitHubSegment(seg) && seg != ".github" {
				return fmt.Errorf("tar path must not target non-canonical .github: %q", hdr.Name)
			}
			if strings.ContainsRune(seg, ':') {
				return fmt.Errorf("tar path must not contain ':': %q", hdr.Name)
			}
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
			remaining := maxExtracted - totalWritten
			n, err := io.Copy(out, io.LimitReader(tr, remaining+1))
			if lr.N <= 0 {
				_ = out.Close()
				return fmt.Errorf("archive exceeds %d byte decompressed safety limit", maxDecompressed)
			}
			if err != nil {
				_ = out.Close()
				return err
			}
			totalWritten += n
			if totalWritten > maxExtracted {
				_ = out.Close()
				return fmt.Errorf("archive exceeds %d byte extraction limit", maxExtracted)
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
