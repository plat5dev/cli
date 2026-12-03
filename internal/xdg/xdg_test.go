package xdg

import (
	"path/filepath"
	"testing"
)

func TestStateHomeOverride(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", dir)
	got, err := Plat5StateDir()
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(dir, "plat5")
	if got != want {
		t.Fatalf("got %s want %s", got, want)
	}
	p, err := ProjectDir("demo")
	if err != nil {
		t.Fatal(err)
	}
	if p != filepath.Join(want, "projects", "demo") {
		t.Fatalf("project dir %s", p)
	}
}

func TestProjectDirRejectsTraversal(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	for _, bad := range []string{"", ".", "..", "../escape", "a/b", "-flag", "Demo", "a b", "a\\b"} {
		if _, err := ProjectDir(bad); err == nil {
			t.Errorf("ProjectDir(%q) succeeded, want error", bad)
		}
	}
}
