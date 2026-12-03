package stack

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/plat5dev/cli/internal/config"
	"github.com/plat5dev/cli/internal/ports"
)

// Env is the compose interpolation env for the Plat5 core/module stack files.
// Secrets such as UPSTREAM_SIGNING_KEY, OPERATOR_UPSTREAM_SIGNING_KEY, and
// OTEL_EXPORTER_OTLP_HEADERS flow strictly through this runtime env (never
// written in plaintext to override.yml).
func (s *Stack) Env() []string {
	c := s.Config
	env := mergedFileAndProcessEnv(c)
	if strings.TrimSpace(env["SECRET_BRAND"]) == "" {
		env["SECRET_BRAND"] = config.DefaultSecretBrand
	}

	// Pass OTEL_EXPORTER_OTLP_HEADERS only when not routing through local Alloy.
	otelHeaders := ""
	if !s.Has(config.ModuleObservability) {
		otelHeaders = c.OtelHeadersEnv()
	}

	// When len(c.AuthClients()) > 1, auth uses AUTH_CLIENTS_FILE mounted via
	// override.yml, so flat AUTH_CLIENTS / AUTH_REDIRECT_URIS are cleared (C4-1).
	authClients := strings.Join(c.AuthClients(), ",")
	authRedirects := strings.Join(c.AuthRedirectURIs(), ",")
	if s.UsesMultiClientAuthFile() {
		authClients = ""
		authRedirects = ""
	}

	// Alloy Docker log discovery regex strictly scoped to this project's stacks (C4-2).
	logProjects := fmt.Sprintf("^(%s|%s|%s)$",
		regexp.QuoteMeta(c.ComposeProject),
		regexp.QuoteMeta(c.AppComposeProject),
		regexp.QuoteMeta(c.InfraComposeProject),
	)

	for k, v := range map[string]string{
		"ADMIN_TOKEN":                 c.AdminToken,
		"OTEL_EXPORTER_OTLP_ENDPOINT": s.OtelEndpoint(),
		"OTEL_EXPORTER_OTLP_HEADERS":  otelHeaders,
		"PLAT5_LOG_PROJECTS":          logProjects,

		"AUTH_DISPLAY_NAME":  s.authTitle(),
		"AUTH_CLIENTS":       authClients,
		"AUTH_ORIGINS":       strings.Join(c.AuthOrigins(), ","),
		"AUTH_REDIRECT_URIS": authRedirects,
		"AUTH_DEV_USERS":     config.DevEmail + ":" + config.DevPassword,

		"OPERATOR_AUTH_DISPLAY_NAME": s.operatorAuthTitle(),
		"OPERATOR_ORIGINS":           strings.Join(c.OperatorOrigins(), ","),
		"OPERATOR_REDIRECT_URIS":     strings.Join(c.OperatorRedirectURIs(), ","),
		"OPERATOR_DEV_USERS":         config.OperatorEmail + ":" + config.DevPassword,

		"CORS_ALLOWED_ORIGINS": strings.Join(c.GatewayCORSOrigins(), ","),
	} {
		env[k] = v
	}

	// Wire per-plane upstream signing keys and optional key IDs (S-2).
	if v, ok := c.EnvValue("UPSTREAM_SIGNING_KEY"); ok {
		env["UPSTREAM_SIGNING_KEY"] = strings.TrimSpace(v)
	}
	if v, ok := c.EnvValue("UPSTREAM_SIGNING_KEY_ID"); ok {
		env["UPSTREAM_SIGNING_KEY_ID"] = strings.TrimSpace(v)
	}
	if v, ok := c.EnvValue("OPERATOR_UPSTREAM_SIGNING_KEY"); ok {
		env["OPERATOR_UPSTREAM_SIGNING_KEY"] = strings.TrimSpace(v)
	}
	if v, ok := c.EnvValue("OPERATOR_UPSTREAM_SIGNING_KEY_ID"); ok {
		env["OPERATOR_UPSTREAM_SIGNING_KEY_ID"] = strings.TrimSpace(v)
	}

	// Remote OTLP endpoint and headers for alloy-only mode.
	if s.Has(config.ModuleObservability) && c.ObservabilityMode == config.ObservabilityAlloyOnly {
		env["REMOTE_OTLP_ENDPOINT"] = c.OtelEndpoint
		remoteHeaders := map[string]string{}
		for k, v := range c.OtelHeaders {
			remoteHeaders[k] = v
		}
		if raw, err := json.Marshal(remoteHeaders); err == nil {
			env["REMOTE_OTLP_HEADERS_JSON"] = string(raw)
		}
	}

	for key, name := range map[string]string{
		config.VersionPlat5:    "PLAT5_VERSION",
		config.VersionAuth:     "AUTH_VERSION",
		config.VersionOperator: "OPERATOR_VERSION",
	} {
		v := c.Versions[key]
		if c.Source[key] != "" {
			v = "source"
		}
		env[name] = v
	}
	for _, n := range ports.Names() {
		env[strings.ToUpper(string(n))+"_PORT"] = fmt.Sprint(c.Ports[n])
	}
	return sortedEnv(env)
}

// InfraEnv is the compose interpolation env for project-owned local infra
// (AuthZEN PDPs, local IdPs). Separate from AppEnv so infra containers receive
// platform-facing wiring while keeping app containers isolated (C4-5).
func (s *Stack) InfraEnv() []string {
	env := s.baseExternalEnv()
	// Infra containers never receive Plat5 private signing keys or control-plane admin tokens.
	stripPlatformSecrets(env)
	return sortedEnv(env)
}

// AppEnv is what the app's compose file can use: where Plat5 is, for the browser
// and for containers. Strips UPSTREAM_SIGNING_KEY, OPERATOR_UPSTREAM_SIGNING_KEY,
// and ADMIN_TOKEN so application containers only receive public verification keys (C4-5).
func (s *Stack) AppEnv() []string {
	env := s.baseExternalEnv()
	stripPlatformSecrets(env)
	return sortedEnv(env)
}

func (s *Stack) baseExternalEnv() map[string]string {
	c := s.Config
	env := mergedFileAndProcessEnv(c)
	setDefault := func(k, v string) {
		if strings.TrimSpace(env[k]) == "" {
			env[k] = v
		}
	}

	otel := c.OtelEndpoint
	otelHeaders := c.OtelHeadersEnv()
	if s.Has(config.ModuleObservability) {
		otel = fmt.Sprintf("http://host.docker.internal:%d", c.Ports[ports.OTLPHTTP])
		otelHeaders = ""
	}
	env["PLAT5_GATEWAY_URL"] = c.GatewayURL()
	env["OTEL_EXPORTER_OTLP_ENDPOINT"] = otel
	env["OTEL_EXPORTER_OTLP_HEADERS"] = otelHeaders
	env["PLAT5_OPERATOR_URL"] = c.URL(ports.Operator)

	if s.Has(config.ModuleAuth) {
		env["PLAT5_AUTH_URL"] = c.URL(ports.Auth)
		env["PLAT5_AUTH_CLIENT_ID"] = config.DefaultAuthClient
		env["PLAT5_AUTH_AUDIENCE"] = ""
		env["PLAT5_AUTH_SUBJECT_CLAIM"] = "sub"
	} else {
		var issuer, aud, subClaim string
		if idpCfg, err := c.LoadIdPConfig(); err == nil && idpCfg != nil && len(idpCfg.Issuers) > 0 {
			iss := idpCfg.Issuers[0]
			issuer = iss.Issuer
			aud = firstNonWildcard(iss.Audiences)
			subClaim = iss.EffectiveSubjectClaim()
		} else {
			issVal, _ := c.EnvValue("AUTH_ISSUER")
			audVal, _ := c.EnvValue("AUTH_ALLOWED_AUDIENCES")
			subVal, _ := c.EnvValue("AUTH_SUBJECT_CLAIM")
			issuer = strings.TrimSpace(issVal)
			aud = firstNonWildcard(splitCSV(audVal))
			subClaim = firstNonEmpty(strings.TrimSpace(subVal), "sub")
		}
		setDefault("PLAT5_AUTH_URL", issuer)
		setDefault("PLAT5_AUTH_CLIENT_ID", "")
		setDefault("PLAT5_AUTH_AUDIENCE", aud)
		setDefault("PLAT5_AUTH_SUBJECT_CLAIM", subClaim)
	}

	if s.HasLocalOperatorAuth() {
		env["PLAT5_OPERATOR_AUTH_URL"] = c.URL(ports.OperatorAuth)
		env["PLAT5_OPERATOR_CLIENT_ID"] = config.OperatorClient
		env["PLAT5_OPERATOR_AUDIENCE"] = ""
	} else if s.Has(config.ModuleOperator) {
		var issuer, aud string
		if opCfg, err := c.LoadOperatorIdPConfig(); err == nil && opCfg != nil && len(opCfg.Issuers) > 0 {
			iss := opCfg.Issuers[0]
			issuer = iss.Issuer
			aud = firstNonWildcard(iss.Audiences)
		} else {
			issVal, _ := c.EnvValue("OPERATOR_AUTH_ISSUER")
			audVal, _ := c.EnvValue("OPERATOR_AUTH_AUDIENCES")
			issuer = strings.TrimSpace(issVal)
			aud = firstNonWildcard(splitCSV(audVal))
		}
		setDefault("PLAT5_OPERATOR_AUTH_URL", issuer)
		setDefault("PLAT5_OPERATOR_CLIENT_ID", "")
		setDefault("PLAT5_OPERATOR_AUDIENCE", aud)
	} else {
		env["PLAT5_OPERATOR_AUTH_URL"] = ""
		env["PLAT5_OPERATOR_CLIENT_ID"] = ""
		env["PLAT5_OPERATOR_AUDIENCE"] = ""
	}

	if seed, _ := c.EnvValue("UPSTREAM_SIGNING_KEY"); strings.TrimSpace(seed) != "" {
		if pub := deriveEd25519Pub(seed); pub != "" {
			setDefault("PLAT5_UPSTREAM_SIGNING_PUBLIC_KEY", pub)
			setDefault("UPSTREAM_SIGNING_PUBLIC_KEYS", formatPublicKeyEntry(c, "UPSTREAM_SIGNING_KEY_ID", pub))
		}
	}
	if seed, _ := c.EnvValue("OPERATOR_UPSTREAM_SIGNING_KEY"); strings.TrimSpace(seed) != "" {
		if pub := deriveEd25519Pub(seed); pub != "" {
			setDefault("PLAT5_OPERATOR_SIGNING_PUBLIC_KEY", pub)
			setDefault("OPERATOR_SIGNING_PUBLIC_KEYS", formatPublicKeyEntry(c, "OPERATOR_UPSTREAM_SIGNING_KEY_ID", pub))
		}
	}
	return env
}

func formatPublicKeyEntry(c config.Resolved, kidEnv, pub string) string {
	if kid, ok := c.EnvValue(kidEnv); ok && strings.TrimSpace(kid) != "" {
		return strings.TrimSpace(kid) + "=" + pub
	}
	return pub
}

func stripPlatformSecrets(env map[string]string) {
	delete(env, "UPSTREAM_SIGNING_KEY")
	delete(env, "OPERATOR_UPSTREAM_SIGNING_KEY")
	delete(env, "ADMIN_TOKEN")
	delete(env, "PLAT5_TOKEN")
	delete(env, "AUTH_KEY_ENCRYPTION_KEY")
}

func mergedFileAndProcessEnv(c config.Resolved) map[string]string {
	env := make(map[string]string, len(c.Env))
	for k := range c.Env {
		if v, ok := c.EnvValue(k); ok {
			env[k] = v
		}
	}
	return env
}

func deriveEd25519Pub(seedB64 string) string {
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(seedB64))
	if err != nil || len(raw) != ed25519.SeedSize {
		return ""
	}
	priv := ed25519.NewKeyFromSeed(raw)
	pub := priv.Public().(ed25519.PublicKey)
	return base64.RawURLEncoding.EncodeToString(pub)
}

func firstNonWildcard(list []string) string {
	for _, s := range list {
		if s != "" && s != "*" {
			return s
		}
	}
	return ""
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

func sortedEnv(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k, v := range m {
		out = append(out, k+"="+v)
	}
	sort.Strings(out)
	return out
}
