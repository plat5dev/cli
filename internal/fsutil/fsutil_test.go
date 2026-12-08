package fsutil

import (
	"os"
	"path/filepath"
	"testing"
)

func TestNormalizeAndGitSegmentADSAndNTFS83Hash(t *testing.T) {
	if got := NormalizePathSegment(".git::$INDEX_ALLOCATION"); got != ".git" {
		t.Fatalf("NormalizePathSegment(.git::$INDEX_ALLOCATION) = %q, want .git", got)
	}
	if got := NormalizePathSegment(".github::$INDEX_ALLOCATION"); got != ".github" {
		t.Fatalf("NormalizePathSegment(.github::$INDEX_ALLOCATION) = %q, want .github", got)
	}
	if got := NormalizePathSegment(".Git .::$DATA"); got != ".git" {
		t.Fatalf("NormalizePathSegment(.Git .::$DATA) = %q, want .git", got)
	}

	gitSegments := []string{
		".git",
		".GIT",
		".git.",
		".git::$INDEX_ALLOCATION",
		"git~1",
		".git~1",
		"github~1",
		"gi7d4f~1",
		"GI0A1B~9",
		"gi1234~0::$INDEX_ALLOCATION",
	}
	for _, seg := range gitSegments {
		if !IsGitSegment(seg) {
			t.Errorf("IsGitSegment(%q) = false, want true", seg)
		}
	}

	nonGitSegments := []string{
		".gitignore",
		"github-actions",
		"gin.go",
		"gi123g~1", // 'g' is not hex
		"gi12345~1",
	}
	for _, seg := range nonGitSegments {
		if IsGitSegment(seg) {
			t.Errorf("IsGitSegment(%q) = true, want false", seg)
		}
	}

	for _, seg := range []string{".github", ".GitHub", ".github.", ".github::$INDEX_ALLOCATION"} {
		if !IsDotGitHubSegment(seg) {
			t.Errorf("IsDotGitHubSegment(%q) = false, want true", seg)
		}
	}
}

func TestResolveNoSymlinkTarget(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(".git", filepath.Join(dir, "sub")); err != nil {
		t.Fatal(err)
	}
	_, rel, err := ResolveNoSymlinkTarget(dir, filepath.Join(dir, "sub", "hooks", "pre-commit"))
	if err != nil {
		t.Fatalf("ResolveNoSymlinkTarget(in-tree symlink): %v", err)
	}
	if rel != ".git/hooks/pre-commit" {
		t.Fatalf("resolved rel = %q, want .git/hooks/pre-commit", rel)
	}

	// Dangling symlink ancestor must fail cleanly.
	if err := os.Symlink("nonexistent-target", filepath.Join(dir, "dangling")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ResolveNoSymlinkTarget(dir, filepath.Join(dir, "dangling", "file.txt")); err == nil {
		t.Fatal("expected error for dangling symlink ancestor")
	}
}
