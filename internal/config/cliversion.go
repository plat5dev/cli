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
const SchemaVersion = "0.21.0"

// CLIVersion is the running CLI's version (cmd sets it). "dev", or anything
// that isn't X.Y.Z, is a dev build: it passes every cli: floor and says so once
// on Notices.
var CLIVersion = "dev"

// Notices is where the dev build's one line goes.
var Notices io.Writer = os.Stderr

var devNoticeSaid bool

// UpgradeHint is how to get a newer CLI.
const UpgradeHint = "brew upgrade plat5, or curl -fsSL https://plat5.com/install.sh | sh"

var exactSemverRE = regexp.MustCompile(`^v?(\d+)\.(\d+)\.(\d+)(?:-[0-9A-Za-z.-]+)?(?:\+[0-9A-Za-z.-]+)?$`)

func parseSemver(v string) ([3]int, bool) {
	m := exactSemverRE.FindStringSubmatch(strings.TrimSpace(v))
	if m == nil {
		return [3]int{}, false
	}
	var out [3]int
	for i := range out {
		out[i], _ = strconv.Atoi(m[i+1])
	}
	return out, true
}

func cmpSemver(a, b [3]int) int {
	for i := range a {
		if a[i] < b[i] {
			return -1
		}
		if a[i] > b[i] {
			return 1
		}
	}
	return 0
}

type cliClause struct {
	op  string
	ver [3]int
}

// parseCLIConstraint parses space-separated comparator clauses such as
// ">=0.20.0" or ">=0.20.0 <1.0.0" (also tolerating a space between an
// operator and its version).
func parseCLIConstraint(req string) ([]cliClause, bool) {
	fields := strings.Fields(req)
	if len(fields) == 0 {
		return nil, true
	}
	var out []cliClause
	for i := 0; i < len(fields); i++ {
		tok := fields[i]
		var op, rest string
		switch {
		case strings.HasPrefix(tok, ">="):
			op, rest = ">=", tok[2:]
		case strings.HasPrefix(tok, "<="):
			op, rest = "<=", tok[2:]
		case strings.HasPrefix(tok, ">"):
			op, rest = ">", tok[1:]
		case strings.HasPrefix(tok, "<"):
			op, rest = "<", tok[1:]
		default:
			return nil, false
		}
		if rest == "" {
			if i+1 >= len(fields) {
				return nil, false
			}
			i++
			rest = fields[i]
		}
		ver, ok := parseSemver(rest)
		if !ok {
			return nil, false
		}
		out = append(out, cliClause{op: op, ver: ver})
	}
	return out, true
}

func (c cliClause) matches(have [3]int) bool {
	cmp := cmpSemver(have, c.ver)
	switch c.op {
	case ">=":
		return cmp >= 0
	case ">":
		return cmp > 0
	case "<=":
		return cmp <= 0
	case "<":
		return cmp < 0
	default:
		return false
	}
}

// MatchesCLIConstraint reports whether cliVer satisfies a space-separated
// semver constraint such as ">=0.20.0" or ">=0.20.0 <1.0.0".
// Empty constraints match everything; non-semver dev builds match every valid constraint.
func MatchesCLIConstraint(cliVer, constraint string) bool {
	constraint = strings.TrimSpace(constraint)
	if constraint == "" {
		return true
	}
	clauses, ok := parseCLIConstraint(constraint)
	if !ok {
		return false
	}
	have, ok := parseSemver(cliVer)
	if !ok {
		return true
	}
	for _, c := range clauses {
		if !c.matches(have) {
			return false
		}
	}
	return true
}

// IsValidCLIConstraint reports whether constraint is empty or a valid
// space-separated CLI version constraint.
func IsValidCLIConstraint(constraint string) bool {
	_, ok := parseCLIConstraint(strings.TrimSpace(constraint))
	return ok
}

// MinVersionAtLeast reports whether constraint is a valid CLI version constraint
// whose lower bound is at least floor (for example ">=0.20.0" against "0.20.0").
func MinVersionAtLeast(constraint, floor string) bool {
	clauses, ok := parseCLIConstraint(strings.TrimSpace(constraint))
	if !ok || len(clauses) == 0 {
		return false
	}
	floorVer, ok := parseSemver(floor)
	if !ok {
		return false
	}
	for _, c := range clauses {
		if (c.op == ">=" || c.op == ">") && cmpSemver(c.ver, floorVer) >= 0 {
			return true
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

// CheckMinVersion checks whether CLIVersion satisfies a constraint such as
// ">=X.Y.Z" or ">=X.Y.Z <A.B.C". Non-release builds ("dev") pass every valid
// constraint and print a one-time notice.
func CheckMinVersion(req, source string) error {
	req = strings.TrimSpace(req)
	if req == "" {
		return nil
	}
	clauses, ok := parseCLIConstraint(req)
	if !ok {
		return fmt.Errorf("cli: %q: want \">=X.Y.Z\" (or range like \">=X.Y.Z <A.B.C\"), the plat5 CLI version %s works with", req, source)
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
	for _, c := range clauses {
		if c.matches(have) {
			continue
		}
		switch c.op {
		case ">=":
			return fmt.Errorf("%s needs plat5 %d.%d.%d or newer (%s: %s), and this is plat5 %s. Upgrade: %s",
				source, c.ver[0], c.ver[1], c.ver[2], label, req, strings.TrimPrefix(CLIVersion, "v"), UpgradeHint)
		case ">":
			return fmt.Errorf("%s needs plat5 newer than %d.%d.%d (%s: %s), and this is plat5 %s. Upgrade: %s",
				source, c.ver[0], c.ver[1], c.ver[2], label, req, strings.TrimPrefix(CLIVersion, "v"), UpgradeHint)
		default:
			return fmt.Errorf("%s requires plat5 %s (%s: %s), and this is plat5 %s",
				source, req, label, req, strings.TrimPrefix(CLIVersion, "v"))
		}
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
