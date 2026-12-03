package registry

import (
	"fmt"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/plat5dev/cli/internal/config"
	"github.com/plat5dev/cli/internal/fsutil"
	"github.com/plat5dev/cli/internal/plugin"
)

var ownerRepoRE = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)

// resolvedDir is the unified intermediate result shared by Resolve and ResolveExample.
type resolvedDir struct {
	dir          string
	origin       string
	id           string
	registryType string
	registryName string
	cleanup      func()
}

// Resolve loads a plugin by registry ID, reg/id[@ver], owner/repo[//subdir][@ref],
// .tar.gz URL, Git URL, or local directory path.
func (r *Resolver) Resolve(ref string) (*plugin.Plugin, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return nil, fmt.Errorf("empty plugin reference")
	}
	rd, err := r.resolveDirectory(ref, "")
	if err != nil {
		return nil, err
	}
	p, err := plugin.LoadDir(rd.dir)
	if err != nil {
		if rd.cleanup != nil {
			rd.cleanup()
		}
		return nil, fmt.Errorf("%s: %w", rd.origin, err)
	}
	if rd.registryType != "" && p.Manifest.Type != rd.registryType {
		p.Close()
		if rd.cleanup != nil {
			rd.cleanup()
		}
		return nil, fmt.Errorf("%s/%s: registry says type %q, manifest says %q", rd.registryName, rd.id, rd.registryType, p.Manifest.Type)
	}
	p.Origin = rd.origin
	if rd.cleanup != nil {
		p.SetCleanup(rd.cleanup)
	}
	return p, nil
}

// ResolveExample loads a standalone example project directory.
func (r *Resolver) ResolveExample(ref string) (*Example, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return nil, fmt.Errorf("empty example reference")
	}
	rd, err := r.resolveDirectory(ref, plugin.TypeExample)
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(filepath.Join(rd.dir, config.ConfigFileName)); err != nil {
		if rd.cleanup != nil {
			rd.cleanup()
		}
		return nil, fmt.Errorf("example %s (%s): missing %s", ref, rd.origin, config.ConfigFileName)
	}
	return &Example{ID: rd.id, Dir: rd.dir, Origin: rd.origin, cleanup: rd.cleanup}, nil
}

func (r *Resolver) resolveDirectory(ref, wantType string) (*resolvedDir, error) {
	// 1. Explicit local path.
	if strings.HasPrefix(ref, ".") || strings.HasPrefix(ref, "/") || strings.HasPrefix(ref, "~/") {
		p := expandHome(ref)
		fi, err := os.Stat(p)
		if err != nil || !fi.IsDir() {
			return nil, fmt.Errorf("no directory at %s", p)
		}
		return &resolvedDir{dir: p, origin: p, id: filepath.Base(p)}, nil
	}

	// 2. Direct Git URL (local file:// allowed only on direct CLI refs, never remote registries).
	if IsGitSource(ref) {
		fd, err := r.fetchGitDir(ref, true)
		if err != nil {
			return nil, err
		}
		return &resolvedDir{dir: fd.dir, origin: fd.origin, id: filepath.Base(fd.dir), cleanup: fd.cleanup}, nil
	}

	// 3. Direct archive URL.
	if strings.HasPrefix(ref, "https://") || strings.HasPrefix(ref, "http://") {
		d, clean, err := r.fetchArchiveDir(ref, ref, "", "")
		if err != nil {
			return nil, err
		}
		return &resolvedDir{dir: d, origin: ref, id: filepath.Base(d), cleanup: clean}, nil
	}

	// 4. Direct monorepo subpath (owner/repo//subdir[@ref]).
	if strings.Contains(ref, "//") {
		d, orig, clean, err := r.resolveSourceDir(ref, "", true)
		if err != nil {
			return nil, err
		}
		return &resolvedDir{dir: d, origin: orig, id: filepath.Base(d), cleanup: clean}, nil
	}

	// 5. Qualified reg/id[@ver] or GitHub owner/repo[@ref].
	idPart, pinnedVer, hasPin := strings.Cut(ref, "@")
	if regName, entryID, hasSlash := strings.Cut(idPart, "/"); hasSlash {
		// Fail loudly on corrupt registries.yml instead of falling back to GitHub (prevents dependency confusion).
		refs, err := r.ListRegistries()
		if err != nil {
			return nil, fmt.Errorf("load registries: %w", err)
		}
		for _, regRef := range refs {
			if regRef.Name == regName {
				lr, err := r.loadOneRegistry(regRef, false)
				if err != nil {
					return nil, fmt.Errorf("registry %s (%s): %w", regRef.Name, regRef.Source, err)
				}
				return r.resolveFromRegistryDir(lr, entryID, pinnedVer, hasPin, wantType)
			}
		}
		d, orig, clean, err := r.resolveSourceDir(ref, "", true)
		if err != nil {
			return nil, err
		}
		return &resolvedDir{dir: d, origin: orig, id: filepath.Base(d), cleanup: clean}, nil
	}

	// 6. Bare ID: search default registry first, then third-party registries.
	regs, err := r.loadRegistries()
	if err != nil {
		return nil, err
	}
	var matches []loadedRegistry
	for _, lr := range regs {
		for _, e := range lr.Index.Entries {
			if e.ID == idPart {
				if lr.Ref.Default || lr.Ref.Name == DefaultRegistryName {
					return r.resolveFromRegistryDir(lr, idPart, pinnedVer, hasPin, wantType)
				}
				matches = append(matches, lr)
			}
		}
	}
	if len(matches) == 1 {
		return r.resolveFromRegistryDir(matches[0], idPart, pinnedVer, hasPin, wantType)
	}
	if len(matches) > 1 {
		var names []string
		for _, m := range matches {
			names = append(names, m.Ref.Name+"/"+idPart)
		}
		label := "plugin"
		if wantType != "" {
			label = wantType
		}
		return nil, fmt.Errorf("ambiguous %s %q (matches %s); qualify with <registry>/<id>", label, idPart, strings.Join(names, ", "))
	}
	if wantType == plugin.TypeExample {
		return nil, fmt.Errorf("unknown example %q (run `plat5 registry search --type example` to list available entries)", ref)
	}
	return nil, fmt.Errorf("unknown plugin %q (run `plat5 registry search` to list available plugins)", ref)
}

func (r *Resolver) resolveFromRegistryDir(lr loadedRegistry, entryID, pinnedVer string, hasPin bool, wantType string) (*resolvedDir, error) {
	var entry *Entry
	for i := range lr.Index.Entries {
		if lr.Index.Entries[i].ID == entryID {
			entry = &lr.Index.Entries[i]
			break
		}
	}
	if entry == nil {
		return nil, fmt.Errorf("%q not found in registry %s", entryID, lr.Ref.Name)
	}
	if wantType == "" && entry.Type == plugin.TypeExample {
		return nil, fmt.Errorf("%s is a standalone example; run: plat5 init <dir> --example %s", entryID, entryID)
	}
	if wantType != "" && entry.Type != wantType {
		return nil, fmt.Errorf("%s/%s is type %q, want %q", lr.Ref.Name, entryID, entry.Type, wantType)
	}

	var chosen *Version
	if hasPin {
		for i := range entry.Versions {
			if entry.Versions[i].Version == pinnedVer {
				chosen = &entry.Versions[i]
				break
			}
		}
		if chosen == nil {
			return nil, fmt.Errorf("%s/%s@%s: version not found", lr.Ref.Name, entryID, pinnedVer)
		}
		if !matchesCLIConstraint(r.cliVersion(), chosen.CLI) {
			return nil, fmt.Errorf("%s@%s requires plat5 CLI %s (running %s; upgrade: %s)", entryID, chosen.Version, chosen.CLI, r.cliVersion(), config.UpgradeHint)
		}
	} else {
		chosen = selectCompatibleVersion(entry.Versions, r.cliVersion())
		if chosen == nil {
			return nil, fmt.Errorf("%s requires a newer plat5 CLI (latest requires %s; running %s; upgrade: %s)", entryID, entry.Versions[0].CLI, r.cliVersion(), config.UpgradeHint)
		}
	}

	if chosen.Path != "" {
		if lr.LocalDir != "" {
			dir, err := fsutil.EnsureWithin(lr.LocalDir, filepath.FromSlash(chosen.Path))
			if err != nil {
				return nil, fmt.Errorf("%s/%s@%s: %w", lr.Ref.Name, entryID, chosen.Version, err)
			}
			return &resolvedDir{
				dir:          dir,
				origin:       fmt.Sprintf("%s/%s@%s (%s)", lr.Ref.Name, entryID, chosen.Version, dir),
				id:           entryID,
				registryType: entry.Type,
				registryName: lr.Ref.Name,
			}, nil
		}
		// Remote registry inline path: preserve any registry subdir or HTTP base URL.
		if strings.HasPrefix(lr.Ref.Source, "https://") || strings.HasPrefix(lr.Ref.Source, "http://") {
			u, err := joinHTTPRegistryPath(lr.Ref.Source, chosen.Path)
			if err != nil {
				return nil, err
			}
			d, clean, err := r.fetchArchiveDir(u, u, "", chosen.SHA256)
			if err != nil {
				return nil, err
			}
			return &resolvedDir{
				dir:          d,
				origin:       fmt.Sprintf("%s/%s@%s (%s)", lr.Ref.Name, entryID, chosen.Version, u),
				id:           entryID,
				registryType: entry.Type,
				registryName: lr.Ref.Name,
				cleanup:      clean,
			}, nil
		}
		repo, regSubdir, ref := splitRepoSubdirRef(lr.Ref.Source)
		combined := chosen.Path
		if regSubdir != "" {
			combined = path.Clean(regSubdir + "/" + chosen.Path)
		}
		src := repo + "//" + combined
		if ref != "" {
			src += "@" + ref
		}
		d, _, clean, err := r.resolveSourceDir(src, chosen.SHA256, !lr.Remote)
		if err != nil {
			return nil, err
		}
		return &resolvedDir{
			dir:          d,
			origin:       fmt.Sprintf("%s/%s@%s (%s)", lr.Ref.Name, entryID, chosen.Version, src),
			id:           entryID,
			registryType: entry.Type,
			registryName: lr.Ref.Name,
			cleanup:      clean,
		}, nil
	}

	// Remote registries must never redirect to file:// sources (C4-4).
	d, _, clean, err := r.resolveSourceDir(chosen.Source, chosen.SHA256, !lr.Remote)
	if err != nil {
		return nil, err
	}
	return &resolvedDir{
		dir:          d,
		origin:       fmt.Sprintf("%s/%s@%s (%s)", lr.Ref.Name, entryID, chosen.Version, chosen.Source),
		id:           entryID,
		registryType: entry.Type,
		registryName: lr.Ref.Name,
		cleanup:      clean,
	}, nil
}

func joinHTTPRegistryPath(baseSrc, relPath string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(baseSrc))
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("invalid HTTP registry source %q", baseSrc)
	}
	if strings.HasSuffix(u.Path, ".yml") || strings.HasSuffix(u.Path, ".yaml") {
		u.Path = path.Dir(u.Path)
	}
	u.Path = path.Join(u.Path, relPath)
	return u.String(), nil
}

func (r *Resolver) resolveSourceDir(src, wantSHA256 string, allowFile bool) (string, string, func(), error) {
	trimmed := strings.TrimSpace(src)
	if !allowFile && isFileURL(trimmed) {
		return "", "", nil, fmt.Errorf("refusing file:// source %q from remote registry", src)
	}
	if IsGitSource(trimmed) {
		fd, err := r.fetchGitDir(trimmed, allowFile)
		if err != nil {
			return "", "", nil, err
		}
		return fd.dir, fd.origin, fd.cleanup, nil
	}
	if strings.HasPrefix(trimmed, "https://") || strings.HasPrefix(trimmed, "http://") {
		d, clean, err := r.fetchArchiveDir(trimmed, trimmed, "", wantSHA256)
		return d, trimmed, clean, err
	}
	repo, subdir, ref := splitRepoSubdirRef(trimmed)
	if !ownerRepoRE.MatchString(repo) {
		return "", "", nil, fmt.Errorf("invalid source %q", src)
	}
	if subdir != "" {
		if err := plugin.ValidateSafeRelPath("subdir", subdir, false, false); err != nil {
			return "", "", nil, err
		}
	}
	if localRepo := r.localCheckout(repo); localRepo != "" {
		dir := localRepo
		if subdir != "" {
			var err error
			dir, err = fsutil.EnsureWithin(localRepo, filepath.FromSlash(subdir))
			if err != nil {
				return "", "", nil, err
			}
		}
		return dir, dir, nil, nil
	}
	if ref == "" {
		ref = r.defaultRef()
	}
	if err := validateGitHubArchiveRef(ref); err != nil {
		return "", "", nil, fmt.Errorf("source %q: %w", src, err)
	}
	archiveURL := fmt.Sprintf("%s/%s/archive/%s.tar.gz", r.githubBase(), repo, url.PathEscape(ref))
	display := repo
	if subdir != "" {
		display += "//" + subdir
	}
	display += "@" + ref
	d, clean, err := r.fetchArchiveDir(display, archiveURL, subdir, wantSHA256)
	return d, display, clean, err
}

func isFileURL(s string) bool {
	low := strings.ToLower(strings.TrimSpace(s))
	return strings.HasPrefix(low, "file://") || strings.HasPrefix(low, "git+file://")
}

// splitRepoSubdirRef splits "owner/repo//sub/dir@ref" into (repo, subdir, ref).
func splitRepoSubdirRef(raw string) (repo, subdir, ref string) {
	raw = strings.TrimPrefix(strings.TrimSpace(raw), "github.com/")
	if before, after, ok := strings.Cut(raw, "@"); ok {
		raw, ref = before, after
	}
	if before, after, ok := strings.Cut(raw, "//"); ok {
		repo, subdir = before, strings.Trim(after, "/")
	} else {
		repo = raw
	}
	return repo, subdir, ref
}

func expandHome(p string) string {
	if strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, p[2:])
		}
	}
	return p
}

func matchesCLIConstraint(cliVer, constraint string) bool {
	return config.MatchesCLIConstraint(cliVer, constraint)
}

func selectCompatibleVersion(versions []Version, cliVer string) *Version {
	sorted := make([]Version, len(versions))
	copy(sorted, versions)
	sort.SliceStable(sorted, func(i, j int) bool {
		cmp, ok := config.CompareSemver(sorted[i].Version, sorted[j].Version)
		if !ok {
			return sorted[i].Version > sorted[j].Version
		}
		return cmp > 0
	})
	for i := range sorted {
		if matchesCLIConstraint(cliVer, sorted[i].CLI) {
			v := sorted[i]
			return &v
		}
	}
	return nil
}
