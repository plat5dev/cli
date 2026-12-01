package config

import (
	"bytes"
	"strings"
	"testing"
)

func withCLI(t *testing.T, v string) *bytes.Buffer {
	t.Helper()
	old, oldOut := CLIVersion, Notices
	var out bytes.Buffer
	CLIVersion, Notices, devNoticeSaid = v, &out, false
	t.Cleanup(func() { CLIVersion, Notices, devNoticeSaid = old, oldOut, false })
	return &out
}

func TestCLIRequirement(t *testing.T) {
	const yml = "cli: \">=0.7.0\"\nproject_id: demo\n"
	for _, c := range []struct {
		version string
		err     string // empty: parses
	}{
		{"0.6.2", "this project needs plat5 0.7.0 or newer (plat5.local.yml cli: >=0.7.0), and this is plat5 0.6.2. Upgrade: brew upgrade plat5"},
		{"v0.6.9", "needs plat5 0.7.0 or newer"},
		{"0.7.0", ""},
		{"1.0.0", ""},
		{"dev", ""},
	} {
		withCLI(t, c.version)
		_, err := Parse([]byte(yml))
		switch {
		case c.err == "" && err != nil:
			t.Errorf("%s: %v", c.version, err)
		case c.err != "" && (err == nil || !strings.Contains(err.Error(), c.err)):
			t.Errorf("%s: got %v, want %q", c.version, err, c.err)
		}
	}
}

// A dev build passes any floor and says so in one line, once; a release says
// nothing.
func TestDevBuildPassesFloors(t *testing.T) {
	out := withCLI(t, "dev")
	for range 2 {
		if _, err := Parse([]byte("cli: \">=99.0.0\"\nproject_id: demo\n")); err != nil {
			t.Fatal(err)
		}
	}
	if got := out.String(); got != "plat5: a dev build (no release version), so plat5.local.yml's cli: >=99.0.0 is not checked\n" {
		t.Fatalf("got %q", got)
	}
	out = withCLI(t, "dev")
	if _, err := Parse([]byte("project_id: demo\n")); err != nil || out.Len() != 0 {
		t.Fatalf("no cli: key, yet %q %v", out.String(), err)
	}
	out = withCLI(t, "0.9.0")
	if _, err := Parse([]byte("cli: \">=0.9.0\"\nproject_id: demo\n")); err != nil || out.Len() != 0 {
		t.Fatalf("a release, yet %q %v", out.String(), err)
	}
}

// Too old a CLI says so before it trips on a key it doesn't know.
func TestCLIRequirementBeforeUnknownKeys(t *testing.T) {
	withCLI(t, "0.6.2")
	_, err := Parse([]byte("cli: \">=0.9.0\"\nproject_id: demo\nsomething_new: true\n"))
	if err == nil || !strings.Contains(err.Error(), "needs plat5 0.9.0 or newer") {
		t.Fatalf("got %v", err)
	}
}

func TestUnknownKeyHint(t *testing.T) {
	withCLI(t, "0.7.0")
	_, err := Parse([]byte("project_id: demo\nsomething_new: true\n"))
	if err == nil || !strings.Contains(err.Error(), `unknown key "something_new" (this is plat5 0.7.0; a newer one may know it: brew upgrade plat5`) {
		t.Fatalf("got %v", err)
	}
}

func TestCLIRequirementMalformed(t *testing.T) {
	withCLI(t, "0.7.0")
	for _, bad := range []string{"0.7", ">=0.20.0 bogus", ">=0.20.0 <bad"} {
		if _, err := Parse([]byte("cli: \"" + bad + "\"\nproject_id: demo\n")); err == nil || !strings.Contains(err.Error(), `want ">=X.Y.Z"`) {
			t.Fatalf("%q: got %v", bad, err)
		}
	}
}

func TestCLIRequirementUpperBoundAndRanges(t *testing.T) {
	for _, tc := range []struct {
		req     string
		version string
		wantErr string
	}{
		{">=0.20.0 <0.21.0", "0.19.9", "needs plat5 0.20.0 or newer"},
		{">=0.20.0 <0.21.0", "0.20.0", ""},
		{">=0.20.0 <0.21.0", "0.20.9", ""},
		{">=0.20.0 <0.21.0", "0.21.0", "requires plat5 >=0.20.0 <0.21.0"},
		{">=0.20.0 <0.21.0", "dev", ""},
		{">=0.20.0 <=0.21.0", "0.21.0", ""},
		{">=0.20.0 <=0.21.0", "0.21.1", "requires plat5 >=0.20.0 <=0.21.0"},
		{">0.20.0 <0.21.0", "0.20.0", "needs plat5 newer than 0.20.0"},
		{">0.20.0 <0.21.0", "0.20.1", ""},
	} {
		withCLI(t, tc.version)
		err := CheckMinVersion(tc.req, "plugin demo")
		switch {
		case tc.wantErr == "" && err != nil:
			t.Errorf("%q @ %s: unexpected err %v", tc.req, tc.version, err)
		case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
			t.Errorf("%q @ %s: got %v, want %q", tc.req, tc.version, err, tc.wantErr)
		}
	}

	if !MatchesCLIConstraint("0.20.5", ">=0.20.0 <0.21.0") {
		t.Fatal("0.20.5 should match >=0.20.0 <0.21.0")
	}
	if MatchesCLIConstraint("0.21.0", ">=0.20.0 <0.21.0") {
		t.Fatal("0.21.0 must not match >=0.20.0 <0.21.0")
	}
	if !MinVersionAtLeast(">=0.20.0", "0.20.0") || !MinVersionAtLeast(">=0.21.0 <1.0.0", "0.20.0") {
		t.Fatal("expected MinVersionAtLeast true")
	}
	if MinVersionAtLeast(">=0.19.0", "0.20.0") || MinVersionAtLeast("<1.0.0", "0.20.0") || MinVersionAtLeast("", "0.20.0") {
		t.Fatal("expected MinVersionAtLeast false")
	}
}
