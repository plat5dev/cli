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

	// Wire per-plane upstream signing keys, optional key IDs, derived public
	// verification keys (for identity, audit, operator-audit), and optional
	// signing/authorizer overrides (S-2).
	for _, key := range []string{
		"UPSTREAM_SIGNING_KEY",
		"UPSTREAM_SIGNING_KEY_ID",
		"OPERATOR_UPSTREAM_SIGNING_KEY",
		"OPERATOR_UPSTREAM_SIGNING_KEY_ID",
		"UPSTREAM_SIGNING_AUTHORITIES",
		"REQUIRE_UPSTREAM_SIGNATURE",
		"AUTHORIZER_AUTH_SCHEME",
		"OPERATOR_AUTHORIZER_AUTH_SCHEME",
	} {
		if v, ok := c.EnvValue(key); ok {
			env[key] = strings.TrimSpace(v)
		}
	}
	setDerivedPublicSigningKeys(c, env, false)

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
// platform-facing wiring (such as AUTHORIZER_TOKEN / OPERATOR_AUTHORIZER_TOKEN
// when an infra PDP validates gateway tokens) while stripping private signing
// keys, admin/CLI tokens, and OTLP auth secrets (C4-5).
func (s *Stack) InfraEnv() []string {
	env := s.baseExternalEnv()
	// Infra containers never receive Plat5 private signing keys, admin tokens, or OTLP auth secrets.
	stripKeys(env, corePlatformSecrets)
	return sortedEnv(env)
}

// AppEnv is what the app's compose file can use: where Plat5 is, for the browser
// and for containers. Strips UPSTREAM_SIGNING_KEY, OPERATOR_UPSTREAM_SIGNING_KEY,
// ADMIN_TOKEN, PLAT5_TOKEN, AUTH_KEY_ENCRYPTION_KEY, GRAFANA_CLOUD_OTLP_AUTH,
// AUTHORIZER_TOKEN, and OPERATOR_AUTHORIZER_TOKEN so application containers
// only receive public verification keys (C4-5).
func (s *Stack) AppEnv() []string {
	env := s.baseExternalEnv()
	stripKeys(env, corePlatformSecrets)
	stripKeys(env, appOnlyStrippedSecrets)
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

	setDerivedPublicSigningKeys(c, env, true)
	return env
}

// setDerivedPublicSigningKeys derives UPSTREAM_SIGNING_PUBLIC_KEYS and
// OPERATOR_SIGNING_PUBLIC_KEYS (and, when includeSingleKeyVars is true for
// app/infra compose envs, PLAT5_*_SIGNING_PUBLIC_KEY) from the corresponding
// private seeds while preserving any explicit *_PUBLIC_KEYS override (e.g.
// during multi-key rotation).
func setDerivedPublicSigningKeys(c config.Resolved, env map[string]string, includeSingleKeyVars bool) {
	setDefault := func(k, v string) {
		if existing, ok := c.EnvValue(k); ok && strings.TrimSpace(existing) != "" {
			env[k] = strings.TrimSpace(existing)
			return
		}
		if strings.TrimSpace(env[k]) == "" {
			env[k] = v
		}
	}
	if seed, _ := c.EnvValue("UPSTREAM_SIGNING_KEY"); strings.TrimSpace(seed) != "" {
		if pub := deriveEd25519Pub(seed); pub != "" {
			if includeSingleKeyVars {
				setDefault("PLAT5_UPSTREAM_SIGNING_PUBLIC_KEY", pub)
			}
			setDefault("UPSTREAM_SIGNING_PUBLIC_KEYS", formatPublicKeyEntry(c, "UPSTREAM_SIGNING_KEY_ID", pub))
		}
	} else if v, ok := c.EnvValue("UPSTREAM_SIGNING_PUBLIC_KEYS"); ok && strings.TrimSpace(v) != "" {
		env["UPSTREAM_SIGNING_PUBLIC_KEYS"] = strings.TrimSpace(v)
	}
	if seed, _ := c.EnvValue("OPERATOR_UPSTREAM_SIGNING_KEY"); strings.TrimSpace(seed) != "" {
		if pub := deriveEd25519Pub(seed); pub != "" {
			if includeSingleKeyVars {
				setDefault("PLAT5_OPERATOR_SIGNING_PUBLIC_KEY", pub)
			}
			setDefault("OPERATOR_SIGNING_PUBLIC_KEYS", formatPublicKeyEntry(c, "OPERATOR_UPSTREAM_SIGNING_KEY_ID", pub))
		}
	} else if v, ok := c.EnvValue("OPERATOR_SIGNING_PUBLIC_KEYS"); ok && strings.TrimSpace(v) != "" {
		env["OPERATOR_SIGNING_PUBLIC_KEYS"] = strings.TrimSpace(v)
	}
}

func formatPublicKeyEntry(c config.Resolved, kidEnv, pub string) string {
	if kid, ok := c.EnvValue(kidEnv); ok && strings.TrimSpace(kid) != "" {
		return strings.TrimSpace(kid) + "=" + pub
	}
	return pub
}

// corePlatformSecrets are private platform secrets that must be stripped from
// both infra.compose and app.compose containers (including from os.Environ()).
var corePlatformSecrets = []string{
	"UPSTREAM_SIGNING_KEY",
	"OPERATOR_UPSTREAM_SIGNING_KEY",
	"ADMIN_TOKEN",
	"PLAT5_TOKEN",
	"AUTH_KEY_ENCRYPTION_KEY",
	"GRAFANA_CLOUD_OTLP_AUTH",
}

// appOnlyStrippedSecrets are platform integration secrets stripped from
// app.compose containers (while infra.compose PDPs may still validate them).
var appOnlyStrippedSecrets = []string{
	"AUTHORIZER_TOKEN",
	"OPERATOR_AUTHORIZER_TOKEN",
}

// InfraStrippedSecrets returns the env var names stripped from infra.compose
// invocations (including from inherited os.Environ()).
func InfraStrippedSecrets() []string {
	return append([]string(nil), corePlatformSecrets...)
}

// AppStrippedSecrets returns the env var names stripped from app.compose
// invocations (including from inherited os.Environ()).
func AppStrippedSecrets() []string {
	out := make([]string, 0, len(corePlatformSecrets)+len(appOnlyStrippedSecrets))
	out = append(out, corePlatformSecrets...)
	out = append(out, appOnlyStrippedSecrets...)
	return out
}

func stripKeys(env map[string]string, keys []string) {
	for _, k := range keys {
		delete(env, k)
	}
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
