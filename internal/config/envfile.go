package config

import (
	"bufio"
	"fmt"
	"os"
	"strings"

	"github.com/plat5dev/cli/internal/fsutil"
)

// DefaultEnvFile is the local secrets file loaded beside plat5.local.yml when present.
const DefaultEnvFile = ".env.local"

const maxEnvLineBytes = 1 << 20 // 1 MiB

// LoadEnvFile parses a .env file (KEY=VALUE lines, comments, optional export
// prefix, single- or double-quoted values).
func LoadEnvFile(path string) (map[string]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()

	out := map[string]string{}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), maxEnvLineBytes)
	lineNum := 0
	for sc.Scan() {
		lineNum++
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if rest, ok := trimExportPrefix(line); ok {
			line = rest
		}
		key, raw, ok := strings.Cut(line, "=")
		if !ok {
			return nil, fmt.Errorf("%s:%d: expected KEY=VALUE", path, lineNum)
		}
		key = strings.TrimSpace(key)
		if !IsValidEnvKey(key) {
			return nil, fmt.Errorf("%s:%d: invalid env key %q", path, lineNum, key)
		}
		val, err := parseEnvValue(raw)
		if err != nil {
			return nil, fmt.Errorf("%s:%d: %w", path, lineNum, err)
		}
		out[key] = val
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func trimExportPrefix(line string) (string, bool) {
	if len(line) > 6 && strings.HasPrefix(line, "export") && (line[6] == ' ' || line[6] == '\t') {
		return strings.TrimSpace(line[6:]), true
	}
	return line, false
}

// IsValidEnvKey reports whether k is a valid POSIX shell variable name.
func IsValidEnvKey(k string) bool {
	if k == "" {
		return false
	}
	for i, c := range k {
		letter := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '_'
		digit := i > 0 && c >= '0' && c <= '9'
		if !letter && !digit {
			return false
		}
	}
	return true
}

func parseEnvValue(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", nil
	}
	if s[0] == '\'' {
		end := strings.IndexByte(s[1:], '\'')
		if end < 0 {
			return "", fmt.Errorf("unterminated single-quoted value")
		}
		rest := strings.TrimSpace(s[2+end:])
		if rest != "" && !strings.HasPrefix(rest, "#") {
			return "", fmt.Errorf("unexpected trailing characters after single-quoted value: %q", rest)
		}
		return s[1 : 1+end], nil
	}
	if s[0] == '"' {
		var b strings.Builder
		escaped := false
		for i := 1; i < len(s); i++ {
			c := s[i]
			if escaped {
				switch c {
				case 'n':
					b.WriteByte('\n')
				case 'r':
					b.WriteByte('\r')
				case 't':
					b.WriteByte('\t')
				case '"', '\\', '$':
					b.WriteByte(c)
				default:
					b.WriteByte('\\')
					b.WriteByte(c)
				}
				escaped = false
				continue
			}
			if c == '\\' {
				escaped = true
				continue
			}
			if c == '"' {
				rest := strings.TrimSpace(s[i+1:])
				if rest != "" && !strings.HasPrefix(rest, "#") {
					return "", fmt.Errorf("unexpected trailing characters after double-quoted value: %q", rest)
				}
				return b.String(), nil
			}
			b.WriteByte(c)
		}
		return "", fmt.Errorf("unterminated double-quoted value")
	}
	// Unquoted: strip trailing inline comment preceded by whitespace.
	for i := 0; i < len(s); i++ {
		if s[i] == '#' && i > 0 && (s[i-1] == ' ' || s[i-1] == '\t') {
			return strings.TrimRight(s[:i], " \t"), nil
		}
	}
	return s, nil
}

// FormatEnvValue formats a value safely for a .env file, rejecting newlines and
// NUL bytes and double-quoting values containing whitespace, quotes, #, $, or \.
func FormatEnvValue(val string) (string, error) {
	if strings.ContainsAny(val, "\r\n\x00") {
		return "", fmt.Errorf("env value must not contain newlines or NUL bytes")
	}
	if val == "" {
		return "", nil
	}
	needsQuote := strings.ContainsAny(val, " \t#\"'\\$`")
	if !needsQuote {
		return val, nil
	}
	var b strings.Builder
	b.WriteByte('"')
	for i := 0; i < len(val); i++ {
		switch val[i] {
		case '\\', '"', '$':
			b.WriteByte('\\')
			b.WriteByte(val[i])
		default:
			b.WriteByte(val[i])
		}
	}
	b.WriteByte('"')
	return b.String(), nil
}

// MergeEnvFile updates existing (or new) .env file content with key=val entries,
// rejecting newlines/invalid keys and quoting unsafe values.
func MergeEnvFile(existing string, updates map[string]string, orderedKeys []string) (string, error) {
	for _, k := range orderedKeys {
		if !IsValidEnvKey(k) {
			return "", fmt.Errorf("invalid env key %q", k)
		}
		if _, err := FormatEnvValue(updates[k]); err != nil {
			return "", fmt.Errorf("%s: %w", k, err)
		}
	}
	lines := strings.Split(strings.TrimRight(existing, "\n"), "\n")
	if existing == "" {
		lines = nil
	}
	written := map[string]bool{}
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		check := trimmed
		if rest, ok := trimExportPrefix(check); ok {
			check = rest
		}
		k, _, ok := strings.Cut(check, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		if v, want := updates[k]; want {
			fv, err := FormatEnvValue(v)
			if err != nil {
				return "", fmt.Errorf("%s: %w", k, err)
			}
			lines[i] = k + "=" + fv
			written[k] = true
		}
	}
	for _, k := range orderedKeys {
		if written[k] {
			continue
		}
		fv, err := FormatEnvValue(updates[k])
		if err != nil {
			return "", fmt.Errorf("%s: %w", k, err)
		}
		lines = append(lines, k+"="+fv)
	}
	if len(lines) == 0 {
		return "", nil
	}
	return strings.Join(lines, "\n") + "\n", nil
}

// WriteEnvFileAtomic writes .env content atomically with mode 0600 and ensures
// existing file permissions are tightened to 0600.
func WriteEnvFileAtomic(path string, content []byte) error {
	if err := fsutil.WriteFileAtomicWithDirMode(path, content, 0o600, 0o755); err != nil {
		return err
	}
	return os.Chmod(path, 0o600)
}

// expandValue resolves ${VAR} and ${VAR:-default} expressions in s using process
// env first, then fileEnv. Unresolved ${VAR} without a default returns an error.
func expandValue(field, s string, fileEnv map[string]string) (string, error) {
	if !strings.Contains(s, "${") {
		return s, nil
	}
	var b strings.Builder
	for i := 0; i < len(s); {
		idx := strings.Index(s[i:], "${")
		if idx < 0 {
			b.WriteString(s[i:])
			break
		}
		b.WriteString(s[i : i+idx])
		start := i + idx + 2
		end := findClosingBrace(s, start)
		if end < 0 {
			return "", fmt.Errorf("%s: unterminated ${...} expression in %q", field, s)
		}
		expr := s[start:end]
		i = end + 1

		name, def, hasDefault := strings.Cut(expr, ":-")
		name = strings.TrimSpace(name)
		if !IsValidEnvKey(name) {
			return "", fmt.Errorf("%s: invalid env var %q in %q", field, name, s)
		}
		if v, ok := LookupEnv(name, fileEnv); ok && (v != "" || !hasDefault) {
			b.WriteString(v)
			continue
		}
		if hasDefault {
			expandedDef, err := expandValue(field, def, fileEnv)
			if err != nil {
				return "", err
			}
			b.WriteString(expandedDef)
			continue
		}
		return "", fmt.Errorf("%s: unresolved env var ${%s} (set it in %s or your environment)", field, name, DefaultEnvFile)
	}
	return b.String(), nil
}

func findClosingBrace(s string, start int) int {
	depth := 1
	for i := start; i < len(s); i++ {
		if s[i] == '$' && i+1 < len(s) && s[i+1] == '{' {
			depth++
			i++
			continue
		}
		if s[i] == '}' {
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

// LookupEnv resolves an environment variable with unified CLI precedence:
// process environment first, then fileEnv (.env.local).
func LookupEnv(name string, fileEnv map[string]string) (string, bool) {
	if v, ok := os.LookupEnv(name); ok {
		return v, true
	}
	if fileEnv != nil {
		if v, ok := fileEnv[name]; ok {
			return v, true
		}
	}
	return "", false
}

func expandSlice(field string, in []string, fileEnv map[string]string) ([]string, error) {
	if len(in) == 0 {
		return nil, nil
	}
	out := make([]string, len(in))
	for i, s := range in {
		v, err := expandValue(field, s, fileEnv)
		if err != nil {
			return nil, err
		}
		out[i] = v
	}
	return out, nil
}
