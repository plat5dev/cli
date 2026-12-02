package registry

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/plat5dev/cli/internal/config"
	"github.com/plat5dev/cli/internal/plugin"
)

func TestVersionSelection(t *testing.T) {
	versions := []Version{
		{Version: "2.0.0", CLI: ">=0.25.0", Path: "v2"},
		{Version: "1.2.0", CLI: ">=0.18.0", Path: "v12"},
		{Version: "1.0.0", CLI: ">=0.17.0", Path: "v1"},
	}
	if v := selectCompatibleVersion(versions, "0.20.0"); v == nil || v.Version != "1.2.0" {
		t.Fatalf("0.20.0: got %+v, want 1.2.0", v)
	}
	if v := selectCompatibleVersion(versions, "0.25.0"); v == nil || v.Version != "2.0.0" {
		t.Fatalf("0.25.0: got %+v, want 2.0.0", v)
	}
	if v := selectCompatibleVersion(versions, "dev"); v == nil || v.Version != "2.0.0" {
		t.Fatalf("dev: got %+v, want 2.0.0", v)
	}
	if v := selectCompatibleVersion(versions, "0.16.0"); v != nil {
		t.Fatalf("0.16.0: got %+v, want nil", v)
	}
}

func TestValidateAndResolveSiblingRegistry(t *testing.T) {
	root := filepath.Join("..", "..", "..")
	regDir := filepath.Join(root, "registry")
	if _, err := os.Stat(filepath.Join(regDir, IndexFileName)); err != nil {
		t.Skip("no sibling registry checkout")
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())

	problems, err := ValidateDir(regDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(problems) > 0 {
		t.Fatalf("registry validation problems:\n%s", strings.Join(problems, "\n"))
	}

	res := &Resolver{SourcesDir: root, CLIVersion: config.SchemaVersion}
	for _, tc := range []struct {
		ref      string
		wantType string
	}{
		{"auth0", plugin.TypeIdP},
		{"cerbos", plugin.TypeAuthorizer},
		{"go-fiber-service", plugin.TypeService},
		{"bun-effect-service", plugin.TypeService},
		{"node-fastify-service", plugin.TypeService},
		{"solid-customer-console", plugin.TypeCustomerConsole},
		{"solid-operator-console", plugin.TypeOperatorConsole},
		{"grafana-cloud", plugin.TypeObservability},
		{"github-actions", plugin.TypeCI},
	} {
		p, err := res.Resolve(tc.ref)
		if err != nil {
			t.Errorf("Resolve(%q): %v", tc.ref, err)
			continue
		}
		if p.Manifest.Type != tc.wantType {
			t.Errorf("Resolve(%q): type=%q, want %q", tc.ref, p.Manifest.Type, tc.wantType)
		}
		p.Close()
	}

	// Standalone examples resolve via ResolveExample and are rejected by Resolve (plat5 add).
	for _, exID := range []string{"tasks-saas", "topaz-documents", "enterprise-sso"} {
		if _, err := res.Resolve(exID); err == nil || !strings.Contains(err.Error(), "--example") {
			t.Errorf("Resolve(%q) should suggest --example, got %v", exID, err)
		}
		ex, err := res.ResolveExample(exID)
		if err != nil {
			t.Errorf("ResolveExample(%q): %v", exID, err)
			continue
		}
		ex.Close()
	}

	results, err := res.Search("cerbos", plugin.TypeAuthorizer)
	if err != nil || len(results) != 1 || results[0].Entry.ID != "cerbos" {
		t.Fatalf("Search: %+v %v", results, err)
	}
}

func TestParseIndexValidatesEntryType(t *testing.T) {
	bad := []byte(`schema: 1
name: test
entries:
  - id: foo
    type: bogus-type
    description: Bad entry
    versions:
      - version: 1.0.0
        path: foo
`)
	if _, err := ParseIndex(bad); err == nil || !strings.Contains(err.Error(), "unknown type") {
		t.Fatalf("expected unknown type error, got %v", err)
	}

	good := []byte(`schema: 1
name: test
entries:
  - id: demo
    type: example
    description: Valid example entry
    versions:
      - version: 1.0.0
        path: examples/demo
`)
	if _, err := ParseIndex(good); err != nil {
		t.Fatalf("expected valid example type to pass, got %v", err)
	}
}

func TestFetchCachedArchiveCorruptedCacheSkipsIfNoneMatch(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	goodPayload := []byte("valid-tarball-bytes")
	sum := sha256.Sum256(goodPayload)
	wantSHA := hex.EncodeToString(sum[:])

	var sawIfNoneMatch string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawIfNoneMatch = r.Header.Get("If-None-Match")
		if sawIfNoneMatch == `"etag-v1"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"etag-v1"`)
		_, _ = w.Write(goodPayload)
	}))
	defer srv.Close()

	archiveURL := srv.URL + "/plugin.tar.gz"
	archiveDir, err := ArchiveCacheDir()
	if err != nil {
		t.Fatal(err)
	}
	urlSum := sha256.Sum256([]byte(archiveURL))
	key := hex.EncodeToString(urlSum[:])
	cachePath := filepath.Join(archiveDir, key+".tar.gz")
	etagPath := filepath.Join(archiveDir, key+".etag")
	if err := os.MkdirAll(archiveDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cachePath, []byte("corrupted-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(etagPath, []byte(`"etag-v1"`), 0o644); err != nil {
		t.Fatal(err)
	}

	res := &Resolver{HTTPClient: srv.Client()}
	got, err := res.fetchCachedArchive("demo", archiveURL, wantSHA)
	if err != nil {
		t.Fatalf("fetchCachedArchive failed on corrupted cache: %v", err)
	}
	if sawIfNoneMatch != "" {
		t.Fatalf("expected no If-None-Match when cached tarball failed sha256, got %q", sawIfNoneMatch)
	}
	if string(got) != string(goodPayload) {
		t.Fatalf("got %q, want %q", got, goodPayload)
	}
	healed, err := os.ReadFile(cachePath)
	if err != nil || string(healed) != string(goodPayload) {
		t.Fatalf("cache was not healed: %q %v", healed, err)
	}
}

func TestFetchCachedArchiveRemovesStaleETagOn200WithoutETag(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	call := 0
	var lastIfNoneMatch string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		call++
		lastIfNoneMatch = r.Header.Get("If-None-Match")
		if call == 1 {
			w.Header().Set("ETag", `"v1"`)
			_, _ = w.Write([]byte("body-v1"))
			return
		}
		// 200 OK without ETag header.
		_, _ = w.Write([]byte("body-v2"))
	}))
	defer srv.Close()

	archiveURL := srv.URL + "/unpinned.tar.gz"
	archiveDir, err := ArchiveCacheDir()
	if err != nil {
		t.Fatal(err)
	}
	urlSum := sha256.Sum256([]byte(archiveURL))
	key := hex.EncodeToString(urlSum[:])
	cachePath := filepath.Join(archiveDir, key+".tar.gz")
	etagPath := filepath.Join(archiveDir, key+".etag")

	res := &Resolver{HTTPClient: srv.Client()}
	if _, err := res.fetchCachedArchive("demo", archiveURL, ""); err != nil {
		t.Fatalf("call 1: %v", err)
	}
	if _, err := os.Stat(etagPath); err != nil {
		t.Fatalf("expected .etag after call 1: %v", err)
	}

	// Expire the cache (>15m old) and fetch again; server returns 200 without ETag.
	oldTime := time.Now().Add(-20 * time.Minute)
	if err := os.Chtimes(cachePath, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	got, err := res.fetchCachedArchive("demo", archiveURL, "")
	if err != nil {
		t.Fatalf("call 2: %v", err)
	}
	if lastIfNoneMatch != `"v1"` {
		t.Fatalf("call 2 If-None-Match = %q, want %q", lastIfNoneMatch, `"v1"`)
	}
	if string(got) != "body-v2" {
		t.Fatalf("call 2 body = %q, want body-v2", got)
	}
	if _, err := os.Stat(etagPath); !os.IsNotExist(err) {
		t.Fatalf("expected stale .etag to be removed on 200 without ETag, stat err = %v", err)
	}

	// Expire again: call 3 must not send any stale If-None-Match.
	if err := os.Chtimes(cachePath, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	if _, err := res.fetchCachedArchive("demo", archiveURL, ""); err != nil {
		t.Fatalf("call 3: %v", err)
	}
	if lastIfNoneMatch != "" {
		t.Fatalf("call 3 sent stale If-None-Match %q", lastIfNoneMatch)
	}
}
