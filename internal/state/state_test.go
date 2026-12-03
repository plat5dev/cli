package state

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestRoundTrip(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	s, err := Load("demo")
	if err != nil || s.ProjectID != "demo" || s.Dev != nil {
		t.Fatalf("empty load: %+v %v", s, err)
	}
	s.Modules = []string{"auth"}
	s.Dev = &Dev{Email: "dev@example.com", Key: "plat5-uk-1-x"}
	if err := Save(s); err != nil {
		t.Fatal(err)
	}
	got, err := Load("demo")
	if err != nil || got.Dev == nil || got.Dev.Key != "plat5-uk-1-x" || got.Modules[0] != "auth" {
		t.Fatalf("%+v %v", got, err)
	}
	dir, _ := Dir("demo")
	st, err := os.Stat(filepath.Join(dir, "state.json"))
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("state.json must be 0600: %v %v", st.Mode(), err)
	}
	dst, err := os.Stat(dir)
	if err != nil || dst.Mode().Perm() != 0o700 {
		t.Fatalf("state dir must be 0700: %v %v", dst.Mode(), err)
	}
}

func TestCorruptStateFailsLoudly(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dir, _ := Dir("demo")
	_ = os.MkdirAll(dir, 0o700)
	p := filepath.Join(dir, "state.json")
	_ = os.WriteFile(p, []byte("{not json"), 0o600)
	_, err := Load("demo")
	if err == nil {
		t.Fatal("expected error for corrupt state.json")
	}
	if !strings.Contains(err.Error(), p) || !strings.Contains(err.Error(), "plat5 reset") {
		t.Fatalf("expected path and recovery hint in error, got: %v", err)
	}
}

func TestConcurrentAtomicSaveLoad(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				if err := Save(State{
					ProjectID: "demo",
					Owner:     fmt.Sprintf("/tmp/proj-%d-%d", id, j),
					Modules:   []string{"auth"},
				}); err != nil {
					t.Errorf("Save failed: %v", err)
					return
				}
				got, err := Load("demo")
				if err != nil {
					t.Errorf("Load saw torn/corrupt state: %v", err)
					return
				}
				if got.ProjectID != "demo" {
					t.Errorf("unexpected project id %q", got.ProjectID)
				}
			}
		}(i)
	}
	wg.Wait()
}
