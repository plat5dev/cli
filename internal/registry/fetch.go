package registry

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/plat5dev/cli/internal/fsutil"
	"github.com/plat5dev/cli/internal/plugin"
)

func (r *Resolver) loadOneRegistry(ref RegistryRef, forceRefresh bool) (loadedRegistry, error) {
	if err := ValidateRegistryName(ref.Name); err != nil {
		return loadedRegistry{}, err
	}
	// Check local path or --sources checkout first.
	if localDir := r.localCheckout(ref.Source); localDir != "" {
		data, err := os.ReadFile(filepath.Join(localDir, IndexFileName))
		if err != nil {
			return loadedRegistry{}, err
		}
		idx, err := ParseIndex(data)
		if err != nil {
			return loadedRegistry{}, err
		}
		return loadedRegistry{Ref: ref, Index: idx, LocalDir: localDir, Remote: false}, nil
	}

	// Git URL registry (SSH / HTTPS .git / explicit local file://).
	if IsGitSource(ref.Source) {
		dir, err := r.syncGitRegistry(ref.Name, ref.Source, forceRefresh)
		if err != nil {
			return loadedRegistry{}, err
		}
		data, err := os.ReadFile(filepath.Join(dir, IndexFileName))
		if err != nil {
			return loadedRegistry{}, err
		}
		idx, err := ParseIndex(data)
		if err != nil {
			return loadedRegistry{}, err
		}
		return loadedRegistry{Ref: ref, Index: idx, LocalDir: dir, Remote: !isFileURL(ref.Source)}, nil
	}

	// Public HTTP(S) registry: fetch, validate BEFORE caching, with ETag caching.
	indexURL, err := r.registryIndexURL(ref.Source)
	if err != nil {
		return loadedRegistry{}, err
	}
	idx, err := r.fetchCachedIndex(ref.Name, indexURL, forceRefresh)
	if err != nil {
		return loadedRegistry{}, err
	}
	return loadedRegistry{Ref: ref, Index: idx, Remote: true}, nil
}

func (r *Resolver) localCheckout(src string) string {
	if strings.HasPrefix(src, ".") || strings.HasPrefix(src, "/") || strings.HasPrefix(src, "~/") {
		p := expandHome(src)
		if fi, err := os.Stat(p); err == nil && fi.IsDir() {
			return p
		}
		return ""
	}
	if r.SourcesDir != "" {
		repo, _, _ := splitRepoSubdirRef(src)
		if rest, ok := strings.CutPrefix(repo, "plat5dev/"); ok && isSafeLocalRepoName(rest) {
			if cand, err := fsutil.EnsureWithin(r.SourcesDir, rest); err == nil {
				if fi, err := os.Stat(cand); err == nil && fi.IsDir() {
					return cand
				}
			}
		}
	}
	return ""
}

func (r *Resolver) registryIndexURL(src string) (string, error) {
	if strings.HasPrefix(src, "https://") || strings.HasPrefix(src, "http://") {
		if strings.HasSuffix(src, ".yml") || strings.HasSuffix(src, ".yaml") {
			return src, nil
		}
		return strings.TrimRight(src, "/") + "/" + IndexFileName, nil
	}
	repo, subdir, ref := splitRepoSubdirRef(src)
	if !ownerRepoRE.MatchString(repo) {
		return "", fmt.Errorf("invalid registry source %q", src)
	}
	if subdir != "" {
		if err := plugin.ValidateSafeRelPath("subdir", subdir, false, false); err != nil {
			return "", err
		}
	}
	if ref == "" {
		ref = r.defaultRef()
	}
	if err := validateGitHubArchiveRef(ref); err != nil {
		return "", fmt.Errorf("registry source %q: %w", src, err)
	}
	idxPath := IndexFileName
	if subdir != "" {
		idxPath = strings.Trim(subdir, "/") + "/" + IndexFileName
	}
	if r.GitHubBase != "" {
		return fmt.Sprintf("%s/%s/raw/%s/%s", r.githubBase(), repo, url.PathEscape(ref), idxPath), nil
	}
	return fmt.Sprintf("https://raw.githubusercontent.com/%s/%s/%s", repo, url.PathEscape(ref), idxPath), nil
}

// fetchCachedIndex fetches and validates registry.yml BEFORE writing to cache
// (preventing pre-validation cache poisoning), and retries unconditionally if
// HTTP 304 arrives when the cached file is missing or invalid.
func (r *Resolver) fetchCachedIndex(name, rawURL string, forceRefresh bool) (Index, error) {
	if err := ValidateRegistryName(name); err != nil {
		return Index{}, err
	}
	cacheBase, _ := CacheDir()
	var cachePath, etagPath string
	if cacheBase != "" {
		dir, err := fsutil.EnsureWithin(cacheBase, name)
		if err != nil {
			return Index{}, err
		}
		cachePath = filepath.Join(dir, IndexFileName)
		etagPath = filepath.Join(dir, IndexFileName+".etag")
		if !forceRefresh {
			if st, err := os.Stat(cachePath); err == nil && time.Since(st.ModTime()) < 15*time.Minute {
				if data, err := os.ReadFile(cachePath); err == nil {
					if idx, perr := ParseIndex(data); perr == nil {
						return idx, nil
					}
				}
			}
		}
	}

	doFetch := func(useETag bool) (*http.Response, error) {
		req, err := http.NewRequest(http.MethodGet, rawURL, nil)
		if err != nil {
			return nil, err
		}
		if useETag && etagPath != "" && cachePath != "" {
			if _, statErr := os.Stat(cachePath); statErr == nil {
				if etag, err := os.ReadFile(etagPath); err == nil && len(bytes.TrimSpace(etag)) > 0 {
					req.Header.Set("If-None-Match", strings.TrimSpace(string(etag)))
				}
			}
		}
		return r.client().Do(req)
	}

	resp, err := doFetch(!forceRefresh)
	if err != nil {
		if cachePath != "" {
			if data, rerr := os.ReadFile(cachePath); rerr == nil {
				if idx, perr := ParseIndex(data); perr == nil {
					return idx, nil
				}
			}
		}
		return Index{}, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusNotModified {
		if cachePath != "" {
			if data, rerr := os.ReadFile(cachePath); rerr == nil {
				if idx, perr := ParseIndex(data); perr == nil {
					_ = os.Chtimes(cachePath, time.Now(), time.Now())
					return idx, nil
				}
			}
		}
		// Cache vanished or was corrupt on 304: re-fetch unconditionally without If-None-Match.
		_ = resp.Body.Close()
		resp, err = doFetch(false)
		if err != nil {
			return Index{}, err
		}
		defer func() { _ = resp.Body.Close() }()
	}

	if resp.StatusCode != http.StatusOK {
		if resp.StatusCode == http.StatusNotFound && strings.Contains(rawURL, "githubusercontent.com") {
			return Index{}, fmt.Errorf("fetch %s: HTTP 404 (for private repos, use a Git URL such as git@github.com:owner/repo.git)", rawURL)
		}
		return Index{}, fmt.Errorf("fetch %s: HTTP %d", rawURL, resp.StatusCode)
	}
	data, err := readAllLimited(resp.Body, maxIndexBytes)
	if err != nil {
		return Index{}, err
	}
	// Validate index strictly BEFORE writing to cache (prevents cache poisoning).
	idx, err := ParseIndex(data)
	if err != nil {
		return Index{}, err
	}
	if cachePath != "" {
		if err := fsutil.WriteFileAtomicWithDirMode(cachePath, data, 0o644, 0o755); err == nil {
			if etag := strings.TrimSpace(resp.Header.Get("ETag")); etag != "" {
				_ = fsutil.WriteFileAtomicWithDirMode(etagPath, []byte(etag), 0o644, 0o755)
			} else {
				_ = os.Remove(etagPath)
			}
		}
	}
	return idx, nil
}

func (r *Resolver) fetchCachedArchive(display, archiveURL, wantSHA256 string) ([]byte, error) {
	wantSHA256 = strings.TrimSpace(wantSHA256)
	archiveDir, _ := ArchiveCacheDir()
	var cachePath, etagPath string
	cacheUsableForETag := false
	if archiveDir != "" {
		urlSum := sha256.Sum256([]byte(archiveURL))
		key := hex.EncodeToString(urlSum[:])
		cachePath = filepath.Join(archiveDir, key+".tar.gz")
		etagPath = filepath.Join(archiveDir, key+".etag")
		if st, err := os.Stat(cachePath); err == nil {
			if wantSHA256 != "" {
				if data, rerr := os.ReadFile(cachePath); rerr == nil && sha256Matches(data, wantSHA256) {
					return data, nil
				}
			} else {
				cacheUsableForETag = true
				if time.Since(st.ModTime()) < 15*time.Minute {
					if data, rerr := os.ReadFile(cachePath); rerr == nil {
						return data, nil
					}
				}
			}
		}
	}

	doFetch := func(useETag bool) (*http.Response, error) {
		req, err := http.NewRequest(http.MethodGet, archiveURL, nil)
		if err != nil {
			return nil, err
		}
		if useETag && etagPath != "" && cachePath != "" {
			if etag, err := os.ReadFile(etagPath); err == nil && len(bytes.TrimSpace(etag)) > 0 {
				req.Header.Set("If-None-Match", strings.TrimSpace(string(etag)))
			}
		}
		return r.client().Do(req)
	}

	resp, err := doFetch(cacheUsableForETag)
	if err != nil {
		if cachePath != "" {
			if data, rerr := os.ReadFile(cachePath); rerr == nil {
				if wantSHA256 == "" || sha256Matches(data, wantSHA256) {
					return data, nil
				}
			}
		}
		return nil, fmt.Errorf("download %s: %w", display, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusNotModified {
		if cachePath != "" {
			if data, rerr := os.ReadFile(cachePath); rerr == nil {
				if wantSHA256 != "" && !sha256Matches(data, wantSHA256) {
					sum := sha256.Sum256(data)
					return nil, fmt.Errorf("%s: sha256 mismatch (got %s, want %s)", display, hex.EncodeToString(sum[:]), wantSHA256)
				}
				_ = os.Chtimes(cachePath, time.Now(), time.Now())
				return data, nil
			}
		}
		_ = resp.Body.Close()
		resp, err = doFetch(false)
		if err != nil {
			return nil, fmt.Errorf("download %s: %w", display, err)
		}
		defer func() { _ = resp.Body.Close() }()
	}

	if resp.StatusCode != http.StatusOK {
		if resp.StatusCode == http.StatusNotFound && strings.HasPrefix(archiveURL, r.githubBase()+"/") {
			return nil, fmt.Errorf("download %s: HTTP 404 (for private repos, use a Git URL such as git@github.com:owner/repo.git)", display)
		}
		return nil, fmt.Errorf("download %s: HTTP %d", display, resp.StatusCode)
	}
	body, err := readAllLimited(resp.Body, maxArchiveBytes)
	if err != nil {
		return nil, fmt.Errorf("download %s: %w", display, err)
	}
	if wantSHA256 != "" {
		sum := sha256.Sum256(body)
		got := hex.EncodeToString(sum[:])
		if !strings.EqualFold(got, wantSHA256) {
			return nil, fmt.Errorf("%s: sha256 mismatch (got %s, want %s)", display, got, wantSHA256)
		}
	}
	if cachePath != "" {
		if err := fsutil.WriteFileAtomicWithDirMode(cachePath, body, 0o644, 0o755); err == nil {
			if etag := strings.TrimSpace(resp.Header.Get("ETag")); etag != "" {
				_ = fsutil.WriteFileAtomicWithDirMode(etagPath, []byte(etag), 0o644, 0o755)
			} else {
				_ = os.Remove(etagPath)
			}
		}
	}
	return body, nil
}

func (r *Resolver) fetchArchiveDir(display, archiveURL, subdir, wantSHA256 string) (string, func(), error) {
	body, err := r.fetchCachedArchive(display, archiveURL, wantSHA256)
	if err != nil {
		return "", nil, err
	}
	tmp, err := os.MkdirTemp("", "plat5-pkg-*")
	if err != nil {
		return "", nil, err
	}
	cleanup := func() { _ = os.RemoveAll(tmp) }
	if err := extractTarGz(bytes.NewReader(body), tmp); err != nil {
		cleanup()
		return "", nil, fmt.Errorf("extract %s: %w", display, err)
	}
	root := tmp
	if entries, err := os.ReadDir(tmp); err == nil && len(entries) == 1 && entries[0].IsDir() {
		root = filepath.Join(tmp, entries[0].Name())
	}
	if subdir != "" {
		resolved, err := resolveSubdir(root, subdir)
		if err != nil {
			cleanup()
			return "", nil, fmt.Errorf("%s: %w", display, err)
		}
		root = resolved
	}
	return root, cleanup, nil
}

func sha256Matches(data []byte, want string) bool {
	sum := sha256.Sum256(data)
	return strings.EqualFold(hex.EncodeToString(sum[:]), strings.TrimSpace(want))
}

func readAllLimited(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("response exceeds %d byte safety limit", limit)
	}
	return data, nil
}
