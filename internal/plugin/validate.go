package plugin

import (
	"fmt"
	"net/mail"
	"net/url"
	"path"
	"regexp"
	"strings"
	"time"

	"github.com/plat5dev/cli/internal/config"
	"github.com/plat5dev/cli/internal/fsutil"
)

var (
	hostnameRE = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?(\.[a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?)*$`)
	slugRE     = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)
)

var knownValidateRules = map[string]bool{
	"":         true,
	"nonempty": true,
	"url":      true,
	"http_url": true,
	"origin":   true,
	"hostname": true,
	"slug":     true,
	"email":    true,
}

// Validate checks manifest invariants and plugin trust-boundary rules (C4-4).
func (m Manifest) Validate() error {
	if m.Schema != 1 {
		return fmt.Errorf("schema must be 1 (got %d)", m.Schema)
	}
	if !nameRE.MatchString(m.Name) {
		return fmt.Errorf("name %q: must match [a-z][a-z0-9-]* (max 64)", m.Name)
	}
	if !validTypes[m.Type] {
		return fmt.Errorf("type %q: unknown plugin type", m.Type)
	}
	if strings.TrimSpace(m.Description) == "" {
		return fmt.Errorf("description is required")
	}
	if m.CLI != "" && !config.IsValidCLIConstraint(m.CLI) {
		return fmt.Errorf("cli %q: invalid CLI version constraint", m.CLI)
	}
	if m.ServiceName != "" && !nameRE.MatchString(m.ServiceName) {
		return fmt.Errorf("service_name %q: must match [a-z][a-z0-9-]* (max 64)", m.ServiceName)
	}
	if m.Target != "" {
		if err := validateSafeRelPath("target", m.Target, AllowsDotGitHub(m.Type), true); err != nil {
			return err
		}
	}
	if m.Fragments.Compose != "" {
		if err := validateSafeRelPath("fragments.compose", m.Fragments.Compose, false, false); err != nil {
			return err
		}
	}
	if m.Fragments.InfraCompose != "" {
		if err := validateSafeRelPath("fragments.infra_compose", m.Fragments.InfraCompose, false, false); err != nil {
			return err
		}
	}
	for i, sf := range m.Fragments.Services {
		if err := validateSafeRelPath(fmt.Sprintf("fragments.services[%d].src", i), sf.Src, false, false); err != nil {
			return err
		}
		if err := validateSafeRelPath(fmt.Sprintf("fragments.services[%d].dest", i), sf.Dest, false, false); err != nil {
			return err
		}
	}
	if m.Capabilities.PermissionSeparator != "" && !strings.Contains(m.Capabilities.PermissionSeparator, "[[") {
		if err := config.ValidatePermissionSeparator(m.Capabilities.PermissionSeparator); err != nil {
			return fmt.Errorf("capabilities.%w", err)
		}
	}
	if m.Type == TypeCustomerConsole || m.Type == TypeOperatorConsole {
		if m.Fragments.Compose == "" || m.App.Web == "" {
			return fmt.Errorf("%s requires fragments.compose and app.web", m.Type)
		}
	}
	if m.Verify != nil {
		hasGet := strings.TrimSpace(m.Verify.HTTPGet) != ""
		hasHead := strings.TrimSpace(m.Verify.HTTPHead) != ""
		if hasGet == hasHead {
			return fmt.Errorf("verify: must set exactly one of http_get or http_head")
		}
		if m.Verify.ExpectStatus != 0 && (m.Verify.ExpectStatus < 100 || m.Verify.ExpectStatus > 599) {
			return fmt.Errorf("verify.expect_status: %d out of HTTP status range", m.Verify.ExpectStatus)
		}
		if m.Verify.Timeout != "" {
			d, err := time.ParseDuration(m.Verify.Timeout)
			if err != nil || d <= 0 {
				return fmt.Errorf("verify.timeout %q: must be a positive duration", m.Verify.Timeout)
			}
		}
	}
	seenKeys := map[string]bool{}
	for _, p := range m.Prompts {
		if !promptKeyRE.MatchString(p.Key) {
			return fmt.Errorf("prompts.%q: invalid key", p.Key)
		}
		if seenKeys[p.Key] {
			return fmt.Errorf("prompts.%q: duplicate key", p.Key)
		}
		seenKeys[p.Key] = true
		switch p.Type {
		case "input", "secret", "select", "confirm":
		default:
			return fmt.Errorf("prompts.%s: unknown type %q", p.Key, p.Type)
		}
		if !knownValidateRules[strings.TrimSpace(p.Validate)] {
			return fmt.Errorf("prompts.%s: unknown validate rule %q", p.Key, p.Validate)
		}
		if p.Type == "select" {
			if len(p.Options) == 0 {
				return fmt.Errorf("prompts.%s: select prompt requires options", p.Key)
			}
			for _, opt := range p.Options {
				if strings.TrimSpace(opt.Value) == "" {
					return fmt.Errorf("prompts.%s: select option has empty value", p.Key)
				}
			}
		}
		if p.Type == "confirm" && p.Default != "" && !strings.Contains(p.Default, "[[") {
			low := strings.ToLower(strings.TrimSpace(p.Default))
			if low != "true" && low != "false" {
				return fmt.Errorf("prompts.%s: confirm default must be true or false (got %q)", p.Key, p.Default)
			}
		}
	}
	for _, e := range m.Fragments.Env {
		if !strings.Contains(e.Name, "[[") && !envVarRE.MatchString(e.Name) {
			return fmt.Errorf("fragments.env: invalid env name %q", e.Name)
		}
	}
	return nil
}

// ValidateSafeRelPath validates a manifest-supplied relative path (allowing
// template placeholders when present), rejecting absolute paths, backslashes,
// ".." traversal, ".git", and ".github" when disallowed.
func ValidateSafeRelPath(field, raw string, allowDotGitHub, allowDot bool) error {
	return validateSafeRelPath(field, raw, allowDotGitHub, allowDot)
}

func validateSafeRelPath(field, raw string, allowDotGitHub, allowDot bool) error {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return fmt.Errorf("%s: path is empty", field)
	}
	if strings.ContainsRune(raw, '\\') || strings.ContainsRune(raw, 0) {
		return fmt.Errorf("%s: invalid path %q", field, raw)
	}
	if strings.HasPrefix(raw, "/") || (len(raw) >= 2 && raw[1] == ':') {
		return fmt.Errorf("%s: path %q must be relative", field, raw)
	}
	clean := path.Clean(raw)
	if clean == ".." || strings.HasPrefix(clean, "../") {
		return fmt.Errorf("%s: path %q must not traverse parent directories", field, raw)
	}
	if clean == "." && !allowDot {
		return fmt.Errorf("%s: path %q must name a file", field, raw)
	}
	for _, seg := range strings.Split(clean, "/") {
		if fsutil.IsGitSegment(seg) {
			return fmt.Errorf("%s: path %q must not target .git", field, raw)
		}
		if fsutil.IsDotGitHubSegment(seg) && (!allowDotGitHub || seg != ".github") {
			return fmt.Errorf("%s: path %q must not target .github", field, raw)
		}
		if strings.ContainsRune(seg, ':') {
			return fmt.Errorf("%s: path %q must not contain ':'", field, raw)
		}
	}
	return nil
}

// ValidatePrompt checks val against prompt p's validation rule and redacts the
// value in error messages when p.Type == "secret".
func ValidatePrompt(p Prompt, val string) error {
	err := validatePromptValue(p.Validate, val, p.Type == "secret")
	if err != nil {
		return err
	}
	if p.Type == "select" && strings.TrimSpace(val) != "" {
		for _, opt := range p.Options {
			if opt.Value == val {
				return nil
			}
		}
		var allowed []string
		for _, opt := range p.Options {
			allowed = append(allowed, opt.Value)
		}
		return fmt.Errorf("must be one of [%s]", strings.Join(allowed, ", "))
	}
	return nil
}

// ValidatePromptValue checks val against a declarative prompt validate rule
// (nonempty, url, http_url, hostname, origin, slug, email).
func ValidatePromptValue(rule, val string) error {
	return validatePromptValue(rule, val, false)
}

func validatePromptValue(rule, val string, secret bool) error {
	rule = strings.TrimSpace(rule)
	val = strings.TrimSpace(val)
	if rule == "" {
		return nil
	}
	if val == "" {
		if rule == "nonempty" {
			return fmt.Errorf("value is required")
		}
		return nil
	}
	gotSuffix := func() string {
		if secret {
			return " (value redacted)"
		}
		return fmt.Sprintf(" (got %q)", val)
	}
	switch rule {
	case "nonempty":
		return nil
	case "url":
		u, err := url.Parse(val)
		if err != nil || u.Scheme == "" || u.Host == "" {
			return fmt.Errorf("must be a valid URL%s", gotSuffix())
		}
		return nil
	case "http_url":
		u, err := url.Parse(val)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("must be an http:// or https:// URL%s", gotSuffix())
		}
		return nil
	case "origin":
		if _, err := config.ParseOrigin(val); err != nil {
			return fmt.Errorf("must be an origin like https://app.example.com%s", gotSuffix())
		}
		return nil
	case "hostname":
		if strings.Contains(val, "://") || strings.Contains(val, "/") || !hostnameRE.MatchString(val) {
			return fmt.Errorf("must be a valid hostname without scheme or path%s", gotSuffix())
		}
		return nil
	case "slug":
		if !slugRE.MatchString(val) {
			return fmt.Errorf("must be lowercase letters, digits, and hyphens%s", gotSuffix())
		}
		return nil
	case "email":
		addr, err := mail.ParseAddress(val)
		if err != nil || addr.Address != val {
			return fmt.Errorf("must be a valid email address%s", gotSuffix())
		}
		return nil
	default:
		return fmt.Errorf("unknown validation rule %q", rule)
	}
}

// EvalWhen evaluates a prompt's declarative `when:` condition against previously
// collected prompt values.
func EvalWhen(expr string, values map[string]string) bool {
	expr = strings.TrimSpace(expr)
	if expr == "" {
		return true
	}
	unquote := func(s string) string {
		s = strings.TrimSpace(s)
		if len(s) >= 2 && ((s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'')) {
			return s[1 : len(s)-1]
		}
		return s
	}
	if k, rhs, ok := strings.Cut(expr, "!="); ok {
		return strings.TrimSpace(values[strings.TrimSpace(k)]) != unquote(rhs)
	}
	if k, rhs, ok := strings.Cut(expr, "=="); ok {
		return strings.TrimSpace(values[strings.TrimSpace(k)]) == unquote(rhs)
	}
	if strings.HasPrefix(expr, "!") {
		v := strings.TrimSpace(values[strings.TrimSpace(expr[1:])])
		return v == "" || strings.EqualFold(v, "false")
	}
	v := strings.TrimSpace(values[expr])
	return v != "" && !strings.EqualFold(v, "false")
}
