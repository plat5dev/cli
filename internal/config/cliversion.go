package config

import (
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// SchemaVersion is the oldest CLI that reads every key plat5 init writes today.
// plat5 init records it as plat5.local.yml's cli: ">=…". Raise it with a release that
// adds a key to plat5.local.yml, so an older CLI says to upgrade instead of failing on
// the key.
const SchemaVersion = "0.20.0"

// CLIVersion is the running CLI's version (cmd sets it). "dev", or anything
// that isn't X.Y.Z, is a dev build: it passes every cli: floor and says so once
// on Notices.
var CLIVersion = "dev"

// Notices is where the dev build's one line goes.
var Notices io.Writer = os.Stderr

var devNoticeSaid bool

// UpgradeHint is how to get a newer CLI.
const UpgradeHint = "brew upgrade plat5, or curl -fsSL https://plat5.com/install.sh | sh"

var semverRE = regexp.MustCompile(`^v?(\d+)\.(\d+)\.(\d+)`)

func parseSemver(v string) ([3]int, bool) {
	m := semverRE.FindStringSubmatch(strings.TrimSpace(v))
	if m == nil {
		return [3]int{}, false
	}
	var out [3]int
	for i := range out {
		out[i], _ = strconv.Atoi(m[i+1])
	}
	return out, true
}

func semverLess(a, b [3]int) bool {
	for i := range a {
		if a[i] != b[i] {
			return a[i] < b[i]
		}
	}
	return false
}

// checkCLI reads plat5.local.yml's cli: before anything else, so a CLI too old for
// the file says so, rather than failing on a key it doesn't know.
func checkCLI(data []byte) error {
	var head struct {
		CLI string `yaml:"cli"`
	}
	if yaml.Unmarshal(data, &head) != nil || strings.TrimSpace(head.CLI) == "" {
		return nil
	}
	req := strings.TrimSpace(head.CLI)
	return CheckMinVersion(req, "this project")
}

// CheckMinVersion checks whether CLIVersion satisfies a ">=X.Y.Z" constraint.
// Non-release builds ("dev") pass every constraint and print a one-time notice.
func CheckMinVersion(req, source string) error {
	req = strings.TrimSpace(req)
	if req == "" {
		return nil
	}
	min, ok := parseSemver(strings.TrimSpace(strings.TrimPrefix(req, ">=")))
	if !strings.HasPrefix(req, ">=") || !ok {
		return fmt.Errorf("cli: %q: want \">=X.Y.Z\", the oldest plat5 CLI %s works with", req, source)
	}
	label := source + " cli"
	noticeLabel := source + "'s cli"
	if source == "this project" {
		label = "plat5.local.yml cli"
		noticeLabel = "plat5.local.yml's cli"
	}
	have, ok := parseSemver(CLIVersion)
	if !ok {
		if !devNoticeSaid {
			devNoticeSaid = true
			fmt.Fprintf(Notices, "plat5: a dev build (no release version), so %s: %s is not checked\n", noticeLabel, req)
		}
		return nil
	}
	if semverLess(have, min) {
		return fmt.Errorf("%s needs plat5 %d.%d.%d or newer (%s: %s), and this is plat5 %s. Upgrade: %s",
			source, min[0], min[1], min[2], label, req, strings.TrimPrefix(CLIVersion, "v"), UpgradeHint)
	}
	return nil
}

// unknownKeyHint is said after an unknown key: a newer CLI may know it.
func unknownKeyHint() string {
	v := strings.TrimPrefix(CLIVersion, "v")
	if _, ok := parseSemver(v); !ok {
		return "a newer plat5 may know it"
	}
	return fmt.Sprintf("this is plat5 %s; a newer one may know it: %s", v, UpgradeHint)
}
