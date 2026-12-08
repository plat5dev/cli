package registry

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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

	res := &Resolver{SourcesDir: root, CLIVersion: "0.23.0"}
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

func TestValidateDirWithSourcesOffline(t *testing.T) {
	ws := t.TempDir()
	regDir := filepath.Join(ws, "registry")
	tmplSvcDir := filepath.Join(ws, "templates", "services", "demo-svc")
	if err := os.MkdirAll(regDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(tmplSvcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	regYML := `schema: 1
name: test
entries:
  - id: demo-svc
    type: service
    description: Demo service
    versions:
      - version: 1.0.0
        cli: ">=0.21.0"
        source: plat5dev/templates//services/demo-svc@v0.1.0
  - id: third-party
    type: service
    description: Remote third-party entry skipped offline
    versions:
      - version: 1.0.0
        cli: ">=0.21.0"
        source: acme/plugins//services/foo@v1.0.0
`
	if err := os.WriteFile(filepath.Join(regDir, IndexFileName), []byte(regYML), 0o644); err != nil {
		t.Fatal(err)
	}
	svcManifest := `schema: 1
name: demo-svc
type: service
description: Demo service
cli: ">=0.21.0"
`
	if err := os.WriteFile(filepath.Join(tmplSvcDir, plugin.ManifestName), []byte(svcManifest), 0o644); err != nil {
		t.Fatal(err)
	}

	// Valid sibling checkout passes offline (and third-party remote source is skipped without network).
	problems, err := ValidateDirWithSources(regDir, ws)
	if err != nil || len(problems) > 0 {
		t.Fatalf("ValidateDirWithSources(valid): err=%v problems=%v", err, problems)
	}

	// Corrupting the sibling template manifest is caught offline when sourcesDir is supplied.
	if err := os.WriteFile(filepath.Join(tmplSvcDir, plugin.ManifestName), []byte("schema: 1\nname: wrong-name\ntype: service\ndescription: x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	problems, err = ValidateDirWithSources(regDir, ws)
	if err != nil || len(problems) != 1 || !strings.Contains(problems[0], "registry id") {
		t.Fatalf("expected manifest name mismatch problem, got err=%v problems=%v", err, problems)
	}

	// Without sourcesDir, external entries are cleanly skipped offline.
	problems, err = ValidateDir(regDir)
	if err != nil || len(problems) > 0 {
		t.Fatalf("ValidateDir(no sources): err=%v problems=%v", err, problems)
	}
}

func TestResolveLocalSourceDirAndLocalCheckoutRejectTraversal(t *testing.T) {
	parent := t.TempDir()
	sourcesDir := filepath.Join(parent, "ws")
	validSub := filepath.Join(sourcesDir, "templates", "services", "demo-svc")
	outsideFoo := filepath.Join(parent, "foo")
	outsideOther := filepath.Join(parent, "other")
	for _, d := range []string{validSub, outsideFoo, outsideOther} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(outsideOther, filepath.Join(sourcesDir, "escape-link")); err != nil {
		t.Fatal(err)
	}

	// Valid plat5dev/<repo>//<subdir> resolves cleanly inside sourcesDir.
	got, found, err := ResolveLocalSourceDir(sourcesDir, "plat5dev/templates//services/demo-svc@v1.0.0")
	if err != nil || !found || got == "" {
		t.Fatalf("expected valid local source resolution, got dir=%q found=%v err=%v", got, found, err)
	}

	res := &Resolver{SourcesDir: sourcesDir}
	if lc := res.localCheckout("plat5dev/templates"); lc == "" {
		t.Fatal("expected localCheckout(plat5dev/templates) to succeed")
	}

	badSources := []string{
		"plat5dev/..",
		"plat5dev/.",
		"plat5dev/..//foo",
		`plat5dev/..\other`,
		"plat5dev/",
		"plat5dev/escape-link",
		"plat5dev/bad$name",
	}
	for _, src := range badSources {
		t.Run(src, func(t *testing.T) {
			dir, _, err := ResolveLocalSourceDir(sourcesDir, src)
			if err == nil || dir != "" {
				t.Fatalf("ResolveLocalSourceDir(%q) = (%q, err=%v), want error and empty dir", src, dir, err)
			}
			if lc := res.localCheckout(src); lc != "" {
				t.Fatalf("localCheckout(%q) = %q, want empty string", src, lc)
			}
		})
	}
}

func TestExtractTarGzRejectsPAXFloodAndDecompressedBomb(t *testing.T) {
	// 1. PAX global header flooding (> maxArchiveEntries) must fail the entry limit.
	t.Run("pax-global-header-flood", func(t *testing.T) {
		var buf bytes.Buffer
		gz := gzip.NewWriter(&buf)
		tw := tar.NewWriter(gz)
		for i := 0; i < maxArchiveEntries+1; i++ {
			if err := tw.WriteHeader(&tar.Header{
				Typeflag:   tar.TypeXGlobalHeader,
				PAXRecords: map[string]string{"comment": "flood"},
			}); err != nil {
				t.Fatal(err)
			}
		}
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
		if err := gz.Close(); err != nil {
			t.Fatal(err)
		}
		err := extractTarGz(bytes.NewReader(buf.Bytes()), t.TempDir())
		if err == nil || !strings.Contains(err.Error(), "entry safety limit") {
			t.Fatalf("expected entry safety limit error for PAX flood, got %v", err)
		}
	})

	// 2. Decompressed stream exceeding maxDecompressedBytes (e.g. bloated PAX TypeXHeader)
	// must fail the decompressed safety limit even when extracted file bytes are tiny.
	t.Run("pax-xheader-decompressed-bomb", func(t *testing.T) {
		var buf bytes.Buffer
		gz := gzip.NewWriter(&buf)
		tw := tar.NewWriter(gz)
		bigComment := strings.Repeat("A", 32*1024)
		for i := 0; i < 4; i++ {
			if err := tw.WriteHeader(&tar.Header{
				Name:       "pkg/file.txt",
				Typeflag:   tar.TypeReg,
				Mode:       0o644,
				Size:       2,
				Format:     tar.FormatPAX,
				PAXRecords: map[string]string{"comment": bigComment},
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := tw.Write([]byte("ok")); err != nil {
				t.Fatal(err)
			}
		}
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
		if err := gz.Close(); err != nil {
			t.Fatal(err)
		}
		// Total extracted bytes = 8, total entries = 4, but decompressed tar stream > 128 KiB.
		err := extractTarGzWithLimits(bytes.NewReader(buf.Bytes()), t.TempDir(), 100, 1<<20, 64*1024)
		if err == nil || !strings.Contains(err.Error(), "decompressed safety limit") {
			t.Fatalf("expected decompressed safety limit error, got %v", err)
		}
	})
}
