package stack

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/plat5dev/cli/internal/bundle"
	"github.com/plat5dev/cli/internal/compose"
	"github.com/plat5dev/cli/internal/config"
	"github.com/plat5dev/cli/internal/fsutil"
	"github.com/plat5dev/cli/internal/ports"
	"gopkg.in/yaml.v3"
)

type composeVolumeMount struct {
	Type     string `yaml:"type"`
	Source   string `yaml:"source"`
	Target   string `yaml:"target"`
	ReadOnly bool   `yaml:"read_only,omitempty"`
}

type composeBuild struct {
	Context            string            `yaml:"context"`
	Target             string            `yaml:"target,omitempty"`
	AdditionalContexts map[string]string `yaml:"additional_contexts,omitempty"`
}

type composeServiceOverride struct {
	Environment map[string]string    `yaml:"environment,omitempty"`
	Labels      map[string]string    `yaml:"labels,omitempty"`
	Volumes     []composeVolumeMount `yaml:"volumes,omitempty"`
	ExtraHosts  []string             `yaml:"extra_hosts,omitempty"`
	Image       string               `yaml:"image,omitempty"`
	Build       *composeBuild        `yaml:"build,omitempty"`
	PullPolicy  string               `yaml:"pull_policy,omitempty"`
}

type composeOverrideFile struct {
	Services map[string]*composeServiceOverride `yaml:"services"`
}

// svcOverride accumulates per-service compose override settings before marshaling via yaml.v3.
type svcOverride struct {
	env         map[string]string
	labels      map[string]string
	volumes     []composeVolumeMount
	extraHosts  bool
	hostAliases []string
	build       *sourceBuild
}

// override builds override.yml using gopkg.in/yaml.v3 (escaping literal "$" -> "$$",
// using long-syntax bind mounts, and keeping secrets out of the generated YAML).
func (s *Stack) override() (string, error) {
	c := s.Config
	svcs := map[string]*svcOverride{}
	get := func(name string) *svcOverride {
		if svcs[name] == nil {
			svcs[name] = &svcOverride{env: map[string]string{}, labels: map[string]string{}}
		}
		return svcs[name]
	}
	mountRO := func(name, host, container string) {
		o := get(name)
		o.volumes = append(o.volumes, composeVolumeMount{
			Type:     "bind",
			Source:   host,
			Target:   container,
			ReadOnly: true,
		})
	}

	// Gateway & local Auth wiring.
	if s.Has(config.ModuleAuth) {
		theme := c.Auth.ThemeFile
		if theme == "" {
			theme = filepath.Join(s.Dir, "auth-theme.json")
		}
		authSvc := get("auth")
		authSvc.env["AUTH_THEME_FILE"] = themeContainerPath
		mountRO("auth", theme, themeContainerPath)

		if s.UsesMultiClientAuthFile() {
			clientsPath := filepath.Join(s.Dir, "auth-clients.json")
			authSvc.env["AUTH_CLIENTS_FILE"] = authClientsContainerPath
			mountRO("auth", clientsPath, authClientsContainerPath)
		}

		gw := get("gateway")
		gw.env["AUTH_ISSUER"] = c.URL(ports.Auth)
		gw.env["AUTH_JWKS_URI"] = "http://auth:5000/.well-known/jwks.json"
		gw.env["AUTH_ALLOWED_AUDIENCES"] = strings.Join(c.AuthClients(), ",")
		gw.env["AUTH_SUBJECT_CLAIM"] = "sub"
		gw.env["AUTH_NAME_CLAIMS"] = config.DefaultIdPNameClaims
		if v, ok := c.EnvValue("AUTH_SCOPE_CLAIM"); ok && strings.TrimSpace(v) != "" {
			gw.env["AUTH_SCOPE_CLAIM"] = strings.TrimSpace(v)
		}
	} else if c.IdPConfig != "" {
		mountRO("gateway", c.IdPConfig, idpConfigContainerPath)
		get("gateway").env["IDP_CONFIG_FILE"] = idpConfigContainerPath
		if data, err := os.ReadFile(c.IdPConfig); err == nil {
			get("gateway").labels["dev.plat5.idp-config-sha256"] = fmt.Sprintf("%x", sha256.Sum256(data))
		}
	} else {
		gw := get("gateway")
		for _, k := range []string{
			"AUTH_ISSUER", "AUTH_JWKS_URI", "AUTH_ALLOWED_AUDIENCES",
			"AUTH_SUBJECT_CLAIM", "AUTH_NAME_CLAIMS",
			"AUTH_EMAIL_CLAIM", "AUTH_EMAIL_VERIFIED_CLAIM", "AUTH_TRUST_EMAIL_CLAIM",
			"AUTH_SCOPE_CLAIM", "AUTH_ALLOWED_TYP",
		} {
			if v, ok := c.EnvValue(k); ok && strings.TrimSpace(v) != "" {
				gw.env[k] = v
			}
		}
	}

	if s.Has(config.ModuleOperator) {
		op := get("operator")
		if s.HasLocalOperatorAuth() {
			get("operator-auth").env["AUTH_THEME_FILE"] = themeContainerPath
			mountRO("operator-auth", filepath.Join(s.Dir, "operator-auth-theme.json"), themeContainerPath)

			op.env["AUTH_ISSUER"] = c.URL(ports.OperatorAuth)
			op.env["AUTH_JWKS_URI"] = "http://operator-auth:5000/.well-known/jwks.json"
			op.env["AUTH_ALLOWED_AUDIENCES"] = config.OperatorClient
			op.env["AUTH_OPERATOR_ID_CLAIM"] = "sub"
			op.env["AUTH_OPERATOR_EMAIL_CLAIM"] = "email"
		} else if c.OperatorIdPConfig != "" {
			mountRO("operator", c.OperatorIdPConfig, idpConfigContainerPath)
			op.env["IDP_CONFIG_FILE"] = idpConfigContainerPath
			if data, err := os.ReadFile(c.OperatorIdPConfig); err == nil {
				op.labels["dev.plat5.operator-idp-config-sha256"] = fmt.Sprintf("%x", sha256.Sum256(data))
			}
		} else {
			for envKey, containerKey := range map[string]string{
				"OPERATOR_AUTH_ISSUER":            "AUTH_ISSUER",
				"OPERATOR_AUTH_JWKS_URI":          "AUTH_JWKS_URI",
				"OPERATOR_AUTH_AUDIENCES":         "AUTH_ALLOWED_AUDIENCES",
				"OPERATOR_AUTH_ID_CLAIM":          "AUTH_OPERATOR_ID_CLAIM",
				"OPERATOR_AUTH_EMAIL_CLAIM":       "AUTH_OPERATOR_EMAIL_CLAIM",
				"OPERATOR_AUTH_ALLOWED_TYP":       "AUTH_OPERATOR_ALLOWED_TYP",
				"OPERATOR_AUTH_TRUST_EMAIL_CLAIM": "AUTH_OPERATOR_TRUST_EMAIL_CLAIM",
			} {
				if v, ok := c.EnvValue(envKey); ok && strings.TrimSpace(v) != "" {
					op.env[containerKey] = strings.TrimSpace(v)
				}
			}
		}

		if c.OperatorConfig != "" {
			mountRO("operator", c.OperatorConfig, operatorConfigPath)
			if data, err := os.ReadFile(c.OperatorConfig); err == nil {
				op.labels["dev.plat5.operator-config-sha256"] = fmt.Sprintf("%x", sha256.Sum256(data))
			}
		}
	}

	// NOTE: UPSTREAM_SIGNING_KEY, OPERATOR_UPSTREAM_SIGNING_KEY, and
	// OTEL_EXPORTER_OTLP_HEADERS are passed exclusively via compose env
	// interpolation in core.yml / operator.yml / auth.yml (never plaintext here).

	// The app on your machine (-x app): its compose service names reach the host.
	if len(s.OnHost) > 0 {
		get("gateway").hostAliases = append([]string(nil), s.OnHost...)
		sort.Strings(get("gateway").hostAliases)
		if s.Has(config.ModuleOperator) {
			get("operator").hostAliases = append([]string(nil), s.OnHost...)
			sort.Strings(get("operator").hostAliases)
		}
	}

	// Host gateway entries when services talk to host-bound collectors/PDPs/IdPs.
	if config.NeedsHostGateway(c.OtelEndpoint) {
		for _, name := range s.services() {
			get(name).extraHosts = true
		}
	}
	if v, _ := c.EnvValue("AUTHORIZER_URL"); config.NeedsHostGateway(v) {
		get("gateway").extraHosts = true
		get("identity").extraHosts = true
	}
	if s.Has(config.ModuleOperator) {
		opAuthz, _ := c.EnvValue("OPERATOR_AUTHORIZER_URL")
		opIss, _ := c.EnvValue("OPERATOR_AUTH_ISSUER")
		opJWKS, _ := c.EnvValue("OPERATOR_AUTH_JWKS_URI")
		if config.NeedsHostGateway(opAuthz) || config.NeedsHostGateway(opIss) || config.NeedsHostGateway(opJWKS) {
			get("operator").extraHosts = true
		} else if opCfg, err := c.LoadOperatorIdPConfig(); err == nil && opCfg != nil {
			for _, iss := range opCfg.Issuers {
				if config.NeedsHostGateway(iss.Issuer) || config.NeedsHostGateway(iss.JWKSURI) {
					get("operator").extraHosts = true
					break
				}
			}
		}
	}
	for _, sb := range s.sourceBuilds() {
		sb := sb
		get(sb.service).build = &sb
	}

	doc := composeOverrideFile{Services: map[string]*composeServiceOverride{}}
	for name, o := range svcs {
		entry := &composeServiceOverride{}
		if len(o.env) > 0 {
			entry.Environment = make(map[string]string, len(o.env))
			for k, v := range o.env {
				entry.Environment[k] = escapeComposeDollar(v)
			}
		}
		if len(o.labels) > 0 {
			entry.Labels = make(map[string]string, len(o.labels))
			for k, v := range o.labels {
				entry.Labels[k] = escapeComposeDollar(v)
			}
		}
		if len(o.volumes) > 0 {
			entry.Volumes = make([]composeVolumeMount, len(o.volumes))
			for i, vol := range o.volumes {
				vol.Source = escapeComposeDollar(vol.Source)
				vol.Target = escapeComposeDollar(vol.Target)
				entry.Volumes[i] = vol
			}
		}
		if o.extraHosts || len(o.hostAliases) > 0 {
			hosts := []string{"host.docker.internal:host-gateway"}
			for _, h := range o.hostAliases {
				hosts = append(hosts, h+":host-gateway")
			}
			entry.ExtraHosts = hosts
		}
		if sb := o.build; sb != nil {
			entry.Image = fmt.Sprintf("plat5-source/%s:%s", sb.service, c.ProjectID)
			b := &composeBuild{
				Context: escapeComposeDollar(sb.context),
				Target:  sb.target,
			}
			if sb.plat5 != "" {
				b.AdditionalContexts = map[string]string{"plat5": escapeComposeDollar(sb.plat5)}
			}
			entry.Build = b
			if s.NoBuild {
				entry.PullPolicy = "never"
			} else {
				entry.PullPolicy = "build"
			}
		}
		doc.Services[name] = entry
	}

	raw, err := yaml.Marshal(doc)
	if err != nil {
		return "", err
	}
	return "# Generated by plat5 start. Do not edit.\n" + string(raw), nil
}

// escapeComposeDollar escapes literal "$" as "$$" so Docker Compose does not
// interpolate environment variable values written into override.yml.
func escapeComposeDollar(v string) string {
	return strings.ReplaceAll(v, "$", "$$")
}

// services is every Plat5-built service the stack runs.
func (s *Stack) services() []string {
	out := []string{
		"control-plane", "control-plane-migrate",
		"gateway",
		"identity", "identity-migrate",
		"audit", "audit-migrate",
	}
	if s.Has(config.ModuleAuth) {
		out = append(out, "auth", "auth-migrate")
	}
	if s.Has(config.ModuleOperator) {
		out = append(out, "operator", "operator-audit", "operator-audit-migrate")
		if s.HasLocalOperatorAuth() {
			out = append(out, "operator-auth", "operator-auth-migrate")
		}
	}
	return out
}

type sourceBuild struct {
	service, context, target string
	plat5                    string
}

func (s *Stack) sourceBuilds() []sourceBuild {
	src := s.Config.Source
	var out []sourceBuild
	if dir := src[config.VersionPlat5]; dir != "" {
		cpCtx := filepath.Join(dir, "services", "control-plane")
		idCtx := filepath.Join(dir, "services", "identity")
		auCtx := filepath.Join(dir, "services", "audit")
		out = append(out,
			sourceBuild{service: "control-plane", context: cpCtx, target: "prod", plat5: dir},
			sourceBuild{service: "control-plane-migrate", context: cpCtx, target: "prod", plat5: dir},
			sourceBuild{service: "gateway", context: filepath.Join(dir, "services", "gateway"), target: "prod"},
			sourceBuild{service: "identity", context: idCtx, target: "prod", plat5: dir},
			sourceBuild{service: "identity-migrate", context: idCtx, target: "prod", plat5: dir},
			sourceBuild{service: "audit", context: auCtx, target: "prod", plat5: dir},
			sourceBuild{service: "audit-migrate", context: auCtx, target: "prod", plat5: dir},
		)
	}
	if dir := src[config.VersionAuth]; dir != "" && s.Has(config.ModuleAuth) {
		authCtx := filepath.Join(dir, "issuer")
		out = append(out,
			sourceBuild{service: "auth", context: authCtx, target: "prod"},
			sourceBuild{service: "auth-migrate", context: authCtx, target: "prod"},
		)
	}
	if s.Has(config.ModuleOperator) {
		if dir := src[config.VersionAuth]; dir != "" && s.HasLocalOperatorAuth() {
			authCtx := filepath.Join(dir, "issuer")
			out = append(out,
				sourceBuild{service: "operator-auth", context: authCtx, target: "prod"},
				sourceBuild{service: "operator-auth-migrate", context: authCtx, target: "prod"},
			)
		}
		if dir := src[config.VersionOperator]; dir != "" {
			out = append(out,
				sourceBuild{service: "operator", context: dir, target: "prod", plat5: src[config.VersionPlat5]},
				sourceBuild{service: "operator-audit", context: dir, target: "operator-audit", plat5: src[config.VersionPlat5]},
				sourceBuild{service: "operator-audit-migrate", context: dir, target: "operator-audit", plat5: src[config.VersionPlat5]},
			)
		}
	}
	return out
}

const (
	plat5Network  = "plat5"
	appNetworkKey = "plat5-stack"
)

// JoinApp puts the app's services that a service file names as its url host
// on the Plat5 network (skipping services using network_mode).
func (s *Stack) JoinApp(app *compose.Runner, hosts []string) ([]string, error) {
	return s.joinCompose(app, hosts, "app-override.yml", "your app")
}

// JoinInfra puts project-owned infra services on the Plat5 network.
func (s *Stack) JoinInfra(infra *compose.Runner, hosts []string) ([]string, error) {
	return s.joinCompose(infra, hosts, "infra-override.yml", "your infra")
}

func (s *Stack) joinCompose(r *compose.Runner, hosts []string, overrideFile, label string) ([]string, error) {
	networks, netModes, err := serviceNetworksAndModes(r)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", label, err)
	}
	joined, err := s.appServices(networks, netModes, hosts)
	if err != nil || len(joined) == 0 {
		return nil, err
	}
	content, err := appOverride(s.Config.ComposeProject, joined, networks)
	if err != nil {
		return nil, err
	}
	path := filepath.Join(s.Dir, overrideFile)
	if err := fsutil.WriteFileAtomic(path, []byte(content), 0o600); err != nil {
		return nil, err
	}
	r.Files = append(r.Files, path)
	return joined, nil
}

// AppOnHost is JoinApp for plat5 start -x app.
func (s *Stack) AppOnHost(app *compose.Runner, hosts []string) ([]string, error) {
	networks, netModes, err := serviceNetworksAndModes(app)
	if err != nil {
		return nil, fmt.Errorf("your app: %w", err)
	}
	onHost, err := s.appServices(networks, netModes, hosts)
	if err != nil {
		return nil, err
	}
	s.OnHost = onHost
	return onHost, nil
}

func serviceNetworksAndModes(r *compose.Runner) (map[string][]string, map[string]string, error) {
	networks, err := r.ServiceNetworks()
	if err != nil {
		return nil, nil, err
	}
	// Detect network_mode directly from compose files if declared so we never attach networks to network_mode services.
	netModes := map[string]string{}
	for _, f := range r.Files {
		raw, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		var doc struct {
			Services map[string]struct {
				NetworkMode string `yaml:"network_mode" json:"network_mode"`
			} `yaml:"services" json:"services"`
		}
		if yaml.Unmarshal(raw, &doc) == nil || json.Unmarshal(raw, &doc) == nil {
			for name, svc := range doc.Services {
				if strings.TrimSpace(svc.NetworkMode) != "" {
					netModes[name] = strings.TrimSpace(svc.NetworkMode)
				}
			}
		}
	}
	return networks, netModes, nil
}

func (s *Stack) appServices(networks map[string][]string, netModes map[string]string, hosts []string) ([]string, error) {
	taken, err := bundle.Services()
	if err != nil {
		return nil, err
	}
	var out []string
	for _, h := range hosts {
		if _, ok := networks[h]; !ok || contains(out, h) {
			continue
		}
		if netModes[h] != "" {
			continue
		}
		if contains(taken, h) {
			return nil, fmt.Errorf("a service file's url names your app's service %q, but Plat5 has a service by that name; rename it in your compose file and the url", h)
		}
		out = append(out, h)
	}
	sort.Strings(out)
	return out, nil
}

type appOverrideDoc struct {
	Services map[string]struct {
		Networks map[string]map[string]any `yaml:"networks"`
	} `yaml:"services"`
	Networks map[string]struct {
		Name     string `yaml:"name"`
		External bool   `yaml:"external"`
	} `yaml:"networks"`
}

func appOverride(project string, joined []string, networks map[string][]string) (string, error) {
	doc := appOverrideDoc{
		Services: make(map[string]struct {
			Networks map[string]map[string]any `yaml:"networks"`
		}, len(joined)),
		Networks: map[string]struct {
			Name     string `yaml:"name"`
			External bool   `yaml:"external"`
		}{
			appNetworkKey: {
				Name:     project + "_" + plat5Network,
				External: true,
			},
		},
	}
	for _, n := range joined {
		nets := networks[n]
		if len(nets) == 0 {
			nets = []string{"default"}
		}
		netMap := make(map[string]map[string]any, len(nets)+1)
		for _, netName := range nets {
			netMap[netName] = map[string]any{}
		}
		netMap[appNetworkKey] = map[string]any{}
		doc.Services[n] = struct {
			Networks map[string]map[string]any `yaml:"networks"`
		}{Networks: netMap}
	}
	raw, err := yaml.Marshal(doc)
	if err != nil {
		return "", err
	}
	header := "# Generated by plat5 start. Do not edit.\n" +
		"# Puts the services your service files' urls name on the Plat5 network, so the\n" +
		"# gateway reaches them by service name. plat5 start -x app does not use it.\n"
	return header + string(raw), nil
}
