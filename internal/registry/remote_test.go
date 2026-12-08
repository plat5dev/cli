package registry

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/plat5dev/cli/internal/plugin"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func makeTarGz(t *testing.T, files map[string]string) ([]byte, string) {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, body := range files {
		hdr := &tar.Header{
			Name: name,
			Mode: 0o644,
			Size: int64(len(body)),
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(buf.Bytes())
	return buf.Bytes(), hex.EncodeToString(sum[:])
}

func TestRemoteRegistryETagSubdirAndOfflineFallback(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("GITHUB_TOKEN", "ghp_should_never_be_sent")
	t.Setenv("GH_TOKEN", "ghp_should_never_be_sent")

	tarBytes, tarSHA := makeTarGz(t, map[string]string{
		"repo-v1.0.0/idp/custom-sso/plat5.plugin.yml": `schema: 1
name: custom-sso
type: idp
description: Custom SSO
`,
	})

	indexYML := `schema: 1
name: acme
entries:
  - id: custom-sso
    type: idp
    description: Custom SSO
    versions:
      - version: 1.0.0
        cli: ">=0.18.0"
        source: acme-corp/public-plugins//idp/custom-sso@v1.0.0
        sha256: ` + tarSHA + "\n"

	var sawAuthHeader string
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if a := req.Header.Get("Authorization"); a != "" {
			sawAuthHeader = a
		}
		switch {
		case strings.HasSuffix(req.URL.Path, "/registry.yml"):
			if req.Header.Get("If-None-Match") == `"etag-v1"` {
				return &http.Response{StatusCode: http.StatusNotModified, Body: io.NopCloser(strings.NewReader(""))}, nil
			}
			hdr := make(http.Header)
			hdr.Set("ETag", `"etag-v1"`)
			return &http.Response{StatusCode: http.StatusOK, Header: hdr, Body: io.NopCloser(strings.NewReader(indexYML))}, nil
		case strings.HasSuffix(req.URL.Path, "/archive/v1.0.0.tar.gz"):
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(tarBytes))}, nil
		default:
			return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader("not found"))}, nil
		}
	})}

	// Register 3rd-party registry "acme" in XDG_CONFIG_HOME.
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Registries = append(cfg.Registries, RegistryRef{Name: "acme", Source: "acme-corp/plat5-registry"})
	if err := SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}

	res := &Resolver{
		GitHubBase: "https://gh.test",
		HTTPClient: client,
		CLIVersion: "0.18.0",
	}

	// Resolve qualified 3rd-party entry → exercises subdir extraction and sha256 verification with zero auth headers.
	p, err := res.Resolve("acme/custom-sso")
	if err != nil {
		t.Fatalf("Resolve(acme/custom-sso): %v", err)
	}
	defer p.Close()
	if p.Manifest.Name != "custom-sso" || p.Manifest.Type != plugin.TypeIdP {
		t.Fatalf("unexpected plugin: %+v", p.Manifest)
	}
	if sawAuthHeader != "" {
		t.Fatalf("HTTP requests must not send Authorization headers, got %q", sawAuthHeader)
	}

	// Direct monorepo subpath without registry lookup.
	p2, err := res.Resolve("acme-corp/public-plugins//idp/custom-sso@v1.0.0")
	if err != nil {
		t.Fatalf("Resolve(direct subdir): %v", err)
	}
	p2.Close()

	// 404 on GitHub shorthand returns a helpful hint to use a Git/SSH URL for private repos.
	if _, err := res.Resolve("acme-corp/private-repo@v9.9.9"); err == nil || !strings.Contains(err.Error(), "git@github.com") {
		t.Fatalf("expected private repo Git URL hint on 404, got %v", err)
	}

	// Offline error without cache: returns the network error directly (no embedded fallback snapshot).
	offlineRes := &Resolver{
		GitHubBase: "https://gh.test",
		HTTPClient: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return nil, errors.New("network unreachable")
		})},
		CLIVersion: "0.18.0",
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	if _, err := offlineRes.Search("auth0", plugin.TypeIdP); err == nil || !strings.Contains(err.Error(), "network unreachable") {
		t.Fatalf("offline without cache should fail cleanly, got %v", err)
	}
}

func TestThirdPartyRegistryAmbiguityError(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())

	makeReg := func(name string) string {
		dir := t.TempDir()
		pDir := dir + "/idp/shared"
		_ = plugin.ManifestName
		return writeLocalReg(t, dir, name, pDir)
	}
	regA := makeReg("acme")
	regB := makeReg("beta")
	emptyOfficial := t.TempDir()
	_ = os.WriteFile(filepath.Join(emptyOfficial, IndexFileName), []byte("schema: 1\nname: official\nentries: []\n"), 0o644)

	cfg := Config{Registries: []RegistryRef{
		{Name: "acme", Source: regA},
		{Name: "beta", Source: regB},
	}}
	if err := SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	res := &Resolver{RegistryOverride: emptyOfficial, CLIVersion: "0.18.0"}
	if _, err := res.Resolve("shared"); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("expected ambiguity error, got %v", err)
	}
	p, err := res.Resolve("beta/shared")
	if err != nil {
		t.Fatalf("qualified resolve failed: %v", err)
	}
	p.Close()
}

func TestTokenNotLeakedToThirdPartyAndTarDotRoot(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())

	// Build a tar.gz starting with a "./" root directory entry (like `tar -czf out.tar.gz .`).
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: "./", Typeflag: tar.TypeDir, Mode: 0o755}); err != nil {
		t.Fatal(err)
	}
	manifest := "schema: 1\nname: third-party-idp\ntype: idp\ndescription: Third party IdP\n"
	if err := tw.WriteHeader(&tar.Header{Name: "./plat5.plugin.yml", Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(manifest))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte(manifest)); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	tarBytes := buf.Bytes()

	var leakedAuth string
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Hostname() == "thirdparty.example.com" {
			leakedAuth = req.Header.Get("Authorization")
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(tarBytes))}, nil
	})}

	res := &Resolver{
		HTTPClient: client,
		CLIVersion: "0.18.0",
	}
	p, err := res.Resolve("https://thirdparty.example.com/plugin.tar.gz")
	if err != nil {
		t.Fatalf("Resolve(thirdparty tar.gz with ./ root): %v", err)
	}
	defer p.Close()
	if leakedAuth != "" {
		t.Fatalf("GITHUB_TOKEN leaked to third-party host: Authorization=%q", leakedAuth)
	}
	if p.Manifest.Name != "third-party-idp" {
		t.Fatalf("unexpected manifest: %+v", p.Manifest)
	}
}

func writeLocalReg(t *testing.T, dir, name, pDir string) string {
	t.Helper()
	if err := os.MkdirAll(pDir, 0o755); err != nil {
		t.Fatal(err)
	}
	regYML := "schema: 1\nname: " + name + "\nentries:\n  - id: shared\n    type: idp\n    description: shared idp\n    versions:\n      - version: 1.0.0\n        path: idp/shared\n"
	if err := os.WriteFile(filepath.Join(dir, IndexFileName), []byte(regYML), 0o644); err != nil {
		t.Fatal(err)
	}
	plugYML := "schema: 1\nname: shared\ntype: idp\ndescription: shared idp\n"
	if err := os.WriteFile(filepath.Join(pDir, plugin.ManifestName), []byte(plugYML), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestArchiveTarballCacheReuseETagAndClearOnUpdate(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())

	tarBytes, _ := makeTarGz(t, map[string]string{
		"repo-master/ci/a/plat5.plugin.yml": "schema: 1\nname: a\ntype: ci\ndescription: A\n",
		"repo-master/ci/b/plat5.plugin.yml": "schema: 1\nname: b\ntype: ci\ndescription: B\n",
	})

	archiveHits := 0
	sawIfNoneMatch := ""
	returnNotModified := false
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch {
		case strings.HasSuffix(req.URL.Path, "/archive/master.tar.gz"):
			archiveHits++
			if inm := req.Header.Get("If-None-Match"); inm != "" {
				sawIfNoneMatch = inm
			}
			if returnNotModified && req.Header.Get("If-None-Match") == `"tar-v1"` {
				return &http.Response{StatusCode: http.StatusNotModified, Body: io.NopCloser(strings.NewReader(""))}, nil
			}
			hdr := make(http.Header)
			hdr.Set("ETag", `"tar-v1"`)
			return &http.Response{StatusCode: http.StatusOK, Header: hdr, Body: io.NopCloser(bytes.NewReader(tarBytes))}, nil
		case strings.HasSuffix(req.URL.Path, "/registry.yml"):
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("schema: 1\nname: official\nentries: []\n"))}, nil
		default:
			return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader("not found"))}, nil
		}
	})}

	res1 := &Resolver{GitHubBase: "https://gh.test", HTTPClient: client, CLIVersion: "0.19.0"}
	// First resolve downloads master.tar.gz once.
	p1, err := res1.Resolve("plat5dev/registry//ci/a@master")
	if err != nil {
		t.Fatalf("first resolve: %v", err)
	}
	p1.Close()
	if archiveHits != 1 {
		t.Fatalf("archiveHits = %d, want 1", archiveHits)
	}

	// Second resolve (different subdir, fresh Resolver simulating back-to-back init --dry-run + init) hits local cache!
	res2 := &Resolver{GitHubBase: "https://gh.test", HTTPClient: client, CLIVersion: "0.19.0"}
	p2, err := res2.Resolve("plat5dev/registry//ci/b@master")
	if err != nil {
		t.Fatalf("second resolve: %v", err)
	}
	p2.Close()
	if archiveHits != 1 {
		t.Fatalf("expected cache hit with zero extra HTTP calls, got archiveHits = %d", archiveHits)
	}

	// Expire cache mtime and verify ETag 304 Not Modified reuses cached tarball.
	archiveDir, err := ArchiveCacheDir()
	if err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(archiveDir)
	if err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-30 * time.Minute)
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tar.gz") {
			if err := os.Chtimes(filepath.Join(archiveDir, e.Name()), past, past); err != nil {
				t.Fatal(err)
			}
		}
	}
	returnNotModified = true
	p3, err := res2.Resolve("plat5dev/registry//ci/a@master")
	if err != nil {
		t.Fatalf("revalidated resolve: %v", err)
	}
	p3.Close()
	if archiveHits != 2 || sawIfNoneMatch != `"tar-v1"` {
		t.Fatalf("expected ETag revalidation (hits=%d, If-None-Match=%q)", archiveHits, sawIfNoneMatch)
	}

	// Resolver.Update clears the archive cache so the next resolve downloads fresh.
	returnNotModified = false
	if err := res2.Update(""); err != nil {
		t.Fatalf("Update: %v", err)
	}
	p4, err := res2.Resolve("plat5dev/registry//ci/a@master")
	if err != nil {
		t.Fatalf("post-update resolve: %v", err)
	}
	p4.Close()
	if archiveHits != 3 {
		t.Fatalf("expected fresh download after Update, got archiveHits = %d", archiveHits)
	}
}

func TestExtractTarGzRejectsGitAndNonCanonicalGitHubVariants(t *testing.T) {
	forbidden := []string{
		".git/config",
		".GIT/hooks/pre-commit",
		".Git/config",
		".git./hooks/x",
		".git /hooks/x",
		".git::$INDEX_ALLOCATION/hooks/pre-commit",
		"sub/.GIT/hooks/post-checkout",
		"git~1/config",
		"GIT~1/hooks/pre-commit",
		".git~1/config",
		"gi7d4f~1/hooks/pre-commit",
		"GI0A1B~2/config",
		"github~1/workflows/pwn.yml",
		"GITHUB~1/workflows/pwn.yml",
		".GitHub/workflows/pwn.yml",
		".github./workflows/pwn.yml",
		".github::$INDEX_ALLOCATION/workflows/x.yml",
		"notes/file:stream.txt",
	}
	for _, entry := range forbidden {
		t.Run(entry, func(t *testing.T) {
			tarBytes, _ := makeTarGz(t, map[string]string{
				"repo-v1/" + entry: "pwned",
			})
			dest := t.TempDir()
			if err := extractTarGz(bytes.NewReader(tarBytes), dest); err == nil {
				t.Fatalf("expected extractTarGz to reject %q, but it succeeded", entry)
			}
		})
	}

	// Legitimate canonical .github workflow and .gitignore in a CI plugin archive succeed.
	okTar, _ := makeTarGz(t, map[string]string{
		"repo-v1/ci/github-actions/.github/workflows/plat5-config.yml": "name: plat5\n",
		"repo-v1/.gitignore": ".env.local\n",
	})
	dest := t.TempDir()
	if err := extractTarGz(bytes.NewReader(okTar), dest); err != nil {
		t.Fatalf("expected legitimate archive to extract cleanly, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(dest, "repo-v1", "ci", "github-actions", ".github", "workflows", "plat5-config.yml")); err != nil {
		t.Fatalf("expected extracted workflow file: %v", err)
	}
}
