package config

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/plat5dev/cli/internal/ports"
)

func loadEnvInto(r *Resolved, f *File, dir string, preloadedEnv map[string]string) error {
	if preloadedEnv != nil {
		for k, v := range preloadedEnv {
			r.Env[k] = v
		}
		return nil
	}
	if envPath := strings.TrimSpace(f.EnvFile); envPath != "" {
		abs := resolveAgainst(dir, envPath)
		loaded, err := LoadEnvFile(abs)
		if err != nil {
			return fmt.Errorf("env_file: %w", err)
		}
		r.EnvFile = abs
		r.Env = loaded
		return nil
	}
	defPath := filepath.Join(dir, DefaultEnvFile)
	loaded, err := LoadEnvFile(defPath)
	if err == nil {
		r.EnvFile = defPath
		r.Env = loaded
		return nil
	}
	if !os.IsNotExist(err) {
		return fmt.Errorf("%s: %w", DefaultEnvFile, err)
	}
	return nil
}

func resolveProjectIdentity(r *Resolved, f *File, dir string) error {
	r.ProjectID = sanitizeProjectID(firstNonEmpty(f.ProjectID, filepath.Base(dir)))
	if r.ProjectID == "" {
		return fmt.Errorf("project_id: invalid")
	}
	r.ComposeProject = "plat5-" + r.ProjectID
	r.InfraComposeProject = r.ProjectID + "-infra"
	r.AppComposeProject = r.ProjectID
	return nil
}

func resolveModulesAndVersions(r *Resolved, f *File, dir string) error {
	for k, v := range f.Modules {
		if k == ModuleObservability {
			return fmt.Errorf("modules.observability was removed; use observability.mode: local | alloy-only | off")
		}
		if !contains(LocalModules, k) {
			return fmt.Errorf("modules.%s: unknown module (want %s)", k, strings.Join(LocalModules, ", "))
		}
		r.Modules[k] = v
	}
	for _, m := range LocalModules {
		if _, set := r.Modules[m]; !set {
			r.Modules[m] = true
		}
	}
	obsMode := strings.TrimSpace(f.Observability.Mode)
	switch obsMode {
	case "":
		obsMode = ObservabilityLocal
	case ObservabilityLocal, ObservabilityAlloyOnly, ObservabilityOff:
	default:
		return fmt.Errorf("observability.mode: %q (want local, alloy-only, or off)", obsMode)
	}
	r.ObservabilityMode = obsMode
	r.Modules[ModuleObservability] = obsMode != ObservabilityOff

	for k, v := range f.Source {
		if !contains(Sources, k) {
			return fmt.Errorf("source.%s: unknown (want %s)", k, strings.Join(Sources, ", "))
		}
		if v = strings.TrimSpace(v); v != "" {
			r.Source[k] = resolveAgainst(dir, v)
		}
	}
	for k, v := range f.Versions {
		if _, known := VersionRepos[k]; !known {
			return fmt.Errorf("versions.%s: unknown (want %s)", k, strings.Join(sortedKeys(VersionRepos), ", "))
		}
		r.Versions[k] = strings.TrimSpace(v)
	}
	return nil
}

func resolveIdPAndOperator(r *Resolved, f *File, dir string) error {
	r.OperatorConfig = resolveAgainst(dir, strings.TrimSpace(f.Operator.Config))
	r.OperatorConsole = resolveAgainst(dir, strings.TrimSpace(f.Operator.Console.Compose))
	if web := strings.TrimSpace(f.Operator.Console.Web); web != "" {
		web, err := expandValue("operator.console.web", web, r.Env)
		if err != nil {
			return err
		}
		origin, err := ParseOrigin(web)
		if err != nil {
			return fmt.Errorf("operator.console.web: %w", err)
		}
		r.OperatorWeb = origin
	}
	opOrigins, err := expandSlice("operator.origins", f.Operator.Origins, r.Env)
	if err != nil {
		return err
	}
	r.OperatorExtraOrigins, err = validateOrigins("operator.origins", opOrigins)
	if err != nil {
		return err
	}

	r.OperatorLocalAuth = true
	if f.Operator.Auth != nil {
		r.OperatorLocalAuth = *f.Operator.Auth
	}

	r.IdPConfig = resolveAgainst(dir, strings.TrimSpace(f.IdPConfig))
	r.OperatorIdPConfig = resolveAgainst(dir, strings.TrimSpace(f.OperatorIdPConfig))

	if r.Modules[ModuleAuth] && r.IdPConfig != "" {
		return fmt.Errorf("idp_config: is for external IdP(s); turn modules.auth off to use it")
	}
	if !r.Modules[ModuleAuth] && r.IdPConfig == "" {
		issVal, _ := r.EnvValue("AUTH_ISSUER")
		audVal, _ := r.EnvValue("AUTH_ALLOWED_AUDIENCES")
		iss := strings.TrimSpace(issVal)
		auds := splitCSV(audVal)
		if iss == "" || len(auds) == 0 {
			return fmt.Errorf("modules.auth is off: set idp_config: in %s (or AUTH_ISSUER and AUTH_ALLOWED_AUDIENCES in %s)", FileName, DefaultEnvFile)
		}
		for _, a := range auds {
			if a == "*" {
				return fmt.Errorf("AUTH_ALLOWED_AUDIENCES: wildcard \"*\" is not allowed")
			}
		}
	}

	if r.OperatorIdPConfig != "" {
		if f.Operator.Auth != nil && *f.Operator.Auth {
			return fmt.Errorf("operator_idp_config: is for external IdP(s); turn operator.auth off to use it")
		}
		r.OperatorLocalAuth = false
	} else if r.Modules[ModuleOperator] && !r.OperatorLocalAuth {
		issVal, _ := r.EnvValue("OPERATOR_AUTH_ISSUER")
		audVal, _ := r.EnvValue("OPERATOR_AUTH_AUDIENCES")
		iss := strings.TrimSpace(issVal)
		auds := splitCSV(audVal)
		if iss == "" || len(auds) == 0 {
			return fmt.Errorf("operator.auth is off: set operator_idp_config: in %s (or OPERATOR_AUTH_ISSUER and OPERATOR_AUTH_AUDIENCES in %s)", FileName, DefaultEnvFile)
		}
		for _, a := range auds {
			if a == "*" {
				return fmt.Errorf("OPERATOR_AUTH_AUDIENCES: wildcard \"*\" is not allowed")
			}
		}
	}
	return nil
}

func resolveAppAndPorts(r *Resolved, f *File, dir string, o Overrides) error {
	r.InfraCompose = resolveAgainst(dir, strings.TrimSpace(f.Infra.Compose))
	r.AppCompose = resolveAgainst(dir, strings.TrimSpace(f.App.Compose))
	for _, raw := range f.ComposeOverrides {
		if p := strings.TrimSpace(raw); p != "" {
			r.ComposeOverrides = append(r.ComposeOverrides, resolveAgainst(dir, p))
		}
	}
	if web := strings.TrimSpace(f.App.Web); web != "" {
		web, err := expandValue("app.web", web, r.Env)
		if err != nil {
			return err
		}
		origin, err := ParseOrigin(web)
		if err != nil {
			return fmt.Errorf("app.web: %w", err)
		}
		r.AppWeb = origin
	}
	for _, k := range r.NeededVersions() {
		if r.Versions[k] == "" && r.Source[k] == "" {
			hint := ""
			if k == VersionOperator {
				hint = ", or turn modules.operator off"
			}
			return fmt.Errorf("versions.%s is required (plat5 init writes the latest tag%s)", k, hint)
		}
	}

	r.PortPins = ports.Set{}
	for k, v := range f.Ports {
		n := ports.Name(k)
		if _, known := ports.Defaults[n]; !known {
			return fmt.Errorf("ports.%s: unknown port", k)
		}
		r.PortPins[n] = v
	}
	r.Ports = ports.With(r.PortPins)
	if err := ports.Validate(r.Ports); err != nil {
		return err
	}

	if f.AdminToken != "" {
		tok, err := expandValue("admin_token", f.AdminToken, r.Env)
		if err != nil {
			return err
		}
		if strings.TrimSpace(tok) == "" {
			return fmt.Errorf("admin_token: expanded value is empty")
		}
		r.AdminToken = strings.TrimSpace(tok)
	}
	// Local stack resolution never inherits remote PLAT5_CONTROL_PLANE_URL or
	// PLAT5_TOKEN from the shell environment; remote control-plane commands
	// resolve those separately in internal/cmd/client.go.
	r.ControlPlaneURL = r.URL(ports.ControlPlane)
	if v := strings.TrimSpace(o.ControlPlaneURL); v != "" {
		r.ControlPlaneURL = strings.TrimRight(v, "/")
		r.ControlPlaneExplicit = true
	}
	if v := strings.TrimSpace(o.Token); v != "" {
		r.AdminToken = v
		r.AdminTokenFromFlag = true
	}

	authClients, err := expandSlice("auth.clients", f.Auth.Clients, r.Env)
	if err != nil {
		return err
	}
	authRedirects, err := expandSlice("auth.redirect_uris", f.Auth.RedirectURIs, r.Env)
	if err != nil {
		return err
	}
	authOrigins, err := expandSlice("auth.origins", f.Auth.Origins, r.Env)
	if err != nil {
		return err
	}
	validatedAuthOrigins, err := validateOrigins("auth.origins", authOrigins)
	if err != nil {
		return err
	}
	r.Auth = AuthBlock{
		Clients:      trimNonEmpty(authClients),
		RedirectURIs: trimNonEmpty(authRedirects),
		Origins:      validatedAuthOrigins,
		ThemeFile:    resolveAgainst(dir, strings.TrimSpace(f.Auth.ThemeFile)),
	}

	if rawCORS, ok := r.EnvValue("CORS_ALLOWED_ORIGINS"); ok && strings.TrimSpace(rawCORS) != "" {
		if _, err := validateOrigins("CORS_ALLOWED_ORIGINS", splitCSV(rawCORS)); err != nil {
			return err
		}
	}
	return nil
}

func resolveOtel(r *Resolved, f *File) error {
	otelEndpoint, err := expandValue("otel.endpoint", strings.TrimSpace(f.Otel.Endpoint), r.Env)
	if err != nil {
		return err
	}
	r.OtelEndpoint = strings.TrimSpace(otelEndpoint)
	for k, v := range f.Otel.Headers {
		k = strings.TrimSpace(k)
		if k == "" {
			return fmt.Errorf("otel.headers: empty header name")
		}
		if strings.ContainsAny(k, "\r\n=,; \t") {
			return fmt.Errorf("otel.headers: invalid header name %q", k)
		}
		ev, err := expandValue("otel.headers."+k, strings.TrimSpace(v), r.Env)
		if err != nil {
			return err
		}
		if strings.ContainsAny(ev, "\r\n") {
			return fmt.Errorf("otel.headers.%s: value must not contain newlines", k)
		}
		r.OtelHeaders[k] = ev
	}
	return nil
}

func validateCrossFields(r *Resolved) error {
	if r.ObservabilityMode == ObservabilityAlloyOnly && r.OtelEndpoint == "" {
		return fmt.Errorf("observability.mode: alloy-only requires otel.endpoint")
	}
	return nil
}

// ParseOrigin validates a browser origin (scheme://host[:port], no userinfo,
// path, query, or fragment) and returns its normalized form without trailing slash.
func ParseOrigin(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if strings.ContainsAny(trimmed, " \t\r\n") {
		return "", fmt.Errorf("%q is not an origin (scheme://host[:port])", raw)
	}
	trimmed = strings.TrimRight(trimmed, "/")
	u, err := url.Parse(trimmed)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("%q is not an origin (scheme://host[:port])", raw)
	}
	if u.Hostname() == "" {
		return "", fmt.Errorf("%q is not an origin (scheme://host[:port])", raw)
	}
	if p := u.Port(); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil || n < 1 || n > 65535 {
			return "", fmt.Errorf("%q has invalid port %q", raw, p)
		}
	}
	return u.Scheme + "://" + u.Host, nil
}

func validateOrigins(field string, raw []string) ([]string, error) {
	var out []string
	for _, entry := range trimNonEmpty(raw) {
		o, err := ParseOrigin(entry)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", field, err)
		}
		out = append(out, o)
	}
	return out, nil
}
