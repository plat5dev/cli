package config

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/plat5dev/cli/internal/ports"
	plat5auth "github.com/plat5dev/plat5/pkg/config/auth"
)

// EnvValue returns a runtime setting using unified CLI precedence:
// process environment overrides values loaded from .env.local.
func (r Resolved) EnvValue(name string) (string, bool) {
	return LookupEnv(name, r.Env)
}

// NeededVersions is the image pins the enabled modules need. The local operator
// IdP is Plat5 Auth at the auth pin, unless operator.auth is off or
// operator_idp_config points at an external IdP.
func (r Resolved) NeededVersions() []string {
	need := []string{VersionPlat5}
	if r.Modules[ModuleAuth] || (r.Modules[ModuleOperator] && r.OperatorLocalAuth) {
		need = append(need, VersionAuth)
	}
	if r.Modules[ModuleOperator] {
		need = append(need, VersionOperator)
	}
	return need
}

// LoadIdPConfig loads and validates idp_config (IDP_CONFIG_FILE) if configured.
func (r Resolved) LoadIdPConfig() (*plat5auth.IDPConfig, error) {
	if r.IdPConfig == "" {
		return nil, nil
	}
	return plat5auth.LoadIDPConfigFile(r.IdPConfig)
}

// LoadOperatorIdPConfig loads and validates operator_idp_config (IDP_CONFIG_FILE) if configured.
func (r Resolved) LoadOperatorIdPConfig() (*plat5auth.IDPConfig, error) {
	if r.OperatorIdPConfig == "" {
		return nil, nil
	}
	return plat5auth.LoadIDPConfigFile(r.OperatorIdPConfig)
}

// HasExternalIdP reports whether an external customer IdP is configured (via
// idp_config or AUTH_ISSUER in .env.local / process env).
func (r Resolved) HasExternalIdP() bool {
	if r.IdPConfig != "" {
		return true
	}
	iss, _ := r.EnvValue("AUTH_ISSUER")
	auds, _ := r.EnvValue("AUTH_ALLOWED_AUDIENCES")
	return strings.TrimSpace(iss) != "" && len(splitCSV(auds)) > 0
}

// OtelHeadersEnv serializes otel.headers to OTLP OTEL_EXPORTER_OTLP_HEADERS
// format (sorted "k=v,k2=v2" with RFC 3986 percent-encoding for values
// containing delimiters or whitespace). Empty when no headers are set.
func (r Resolved) OtelHeadersEnv() string {
	if len(r.OtelHeaders) == 0 {
		return ""
	}
	keys := sortedKeys(r.OtelHeaders)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+percentEncodeOtelValue(r.OtelHeaders[k]))
	}
	return strings.Join(parts, ",")
}

// percentEncodeOtelValue encodes characters that break W3C/OTLP comma-separated
// key=value header lists (%, ,, =, ;, whitespace, and control bytes).
func percentEncodeOtelValue(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c <= 0x20 || c >= 0x7f || c == '%' || c == ',' || c == '=' || c == ';' {
			fmt.Fprintf(&b, "%%%02X", c)
			continue
		}
		b.WriteByte(c)
	}
	return b.String()
}

// URL is the local URL of a published port.
func (r Resolved) URL(n ports.Name) string {
	return fmt.Sprintf("http://localhost:%d", r.Ports[n])
}

// GatewayURL is where clients call the deployment.
func (r Resolved) GatewayURL() string { return r.URL(ports.Gateway) }

// AuthClients is local Auth's client ids, which are also the gateway's audiences
// (Plat5 Auth puts the client id in the token's aud).
func (r Resolved) AuthClients() []string {
	return uniq(append([]string{DefaultAuthClient}, r.Auth.Clients...))
}

// AuthOrigins is the browser origins local Auth allows: the app's, and any extra.
func (r Resolved) AuthOrigins() []string {
	var out []string
	if r.AppWeb != "" {
		out = append(out, r.AppWeb)
	}
	return uniq(append(out, r.Auth.Origins...))
}

// GatewayCORSOrigins is CORS_ALLOWED_ORIGINS for the local gateway:
// CORS_ALLOWED_ORIGINS from process env/.env.local when set, otherwise app.web and auth.origins.
func (r Resolved) GatewayCORSOrigins() []string {
	if raw, ok := r.EnvValue("CORS_ALLOWED_ORIGINS"); ok && strings.TrimSpace(raw) != "" {
		return uniq(trimOrigins(splitCSV(raw)))
	}
	return r.AuthOrigins()
}

// AuthRedirectURIs is <origin>/callback for each allowed origin, and any extra.
func (r Resolved) AuthRedirectURIs() []string {
	var out []string
	for _, o := range r.AuthOrigins() {
		out = append(out, o+"/callback")
	}
	return uniq(append(out, r.Auth.RedirectURIs...))
}

// OperatorOrigins is the browser origins the operator IdP and the operator
// gateway allow: the operator console's, and any extra.
func (r Resolved) OperatorOrigins() []string {
	var out []string
	if r.OperatorWeb != "" {
		out = append(out, r.OperatorWeb)
	}
	return uniq(append(out, r.OperatorExtraOrigins...))
}

// OperatorRedirectURIs is <origin>/callback for each operator origin.
func (r Resolved) OperatorRedirectURIs() []string {
	var out []string
	for _, o := range r.OperatorOrigins() {
		out = append(out, o+"/callback")
	}
	return out
}

// CheckFile fails if a configured file is missing or a directory. Empty is fine.
func CheckFile(key, path string) error {
	if path == "" {
		return nil
	}
	st, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("%s: file not found: %s", key, path)
		}
		return fmt.Errorf("%s: %w", key, err)
	}
	if st.IsDir() {
		return fmt.Errorf("%s: not a file: %s", key, path)
	}
	return nil
}

// NeedsHostGateway reports whether endpoint targets host.docker.internal.
func NeedsHostGateway(endpoint string) bool {
	u, err := url.Parse(strings.TrimSpace(endpoint))
	return err == nil && strings.EqualFold(u.Hostname(), "host.docker.internal")
}

// IsLoopbackURL reports whether raw parses as an http(s) URL pointing at
// localhost, 127.0.0.0/8, or ::1 (C4-3).
func IsLoopbackURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return false
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return false
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host == "localhost" {
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

// SanitizeProjectID is the project id plat5 makes of a name.
func SanitizeProjectID(id string) string { return sanitizeProjectID(id) }

// sanitizeProjectID is docker compose's normalisation of a project name
// (lowercased, without other characters, without a leading - or _), at most 63.
func sanitizeProjectID(id string) string {
	id = projectIDInvalid.ReplaceAllString(strings.ToLower(id), "")
	id = strings.TrimLeft(id, "_-")
	if len(id) > 63 {
		id = id[:63]
	}
	return id
}

func resolveAgainst(base, p string) string {
	if p == "" {
		return ""
	}
	if strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			p = filepath.Join(home, p[2:])
		}
	}
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	return filepath.Clean(filepath.Join(base, p))
}

func splitCSV(raw string) []string {
	var out []string
	for _, part := range strings.Split(raw, ",") {
		if s := strings.TrimSpace(part); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func trimOrigins(in []string) []string {
	out := trimNonEmpty(in)
	for i, o := range out {
		out[i] = strings.TrimRight(o, "/")
	}
	return out
}

func trimNonEmpty(in []string) []string {
	var out []string
	for _, s := range in {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func uniq(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v = strings.TrimSpace(v); v != "" {
			return v
		}
	}
	return ""
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
