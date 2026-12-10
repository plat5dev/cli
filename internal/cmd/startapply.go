package cmd

import (
	"context"
	"fmt"
	"io"
	"net/url"
	"os"
	"sort"
	"strings"

	"github.com/plat5dev/cli/internal/config"
	"github.com/plat5dev/cli/internal/controlplane"
	"github.com/plat5dev/cli/internal/devseed"
	plat5auth "github.com/plat5dev/plat5/pkg/config/auth"
	plat5proj "github.com/plat5dev/plat5/pkg/config/project"
	"gopkg.in/yaml.v3"
)

// applyForStart applies an already-loaded plat5.yml as plat5 apply does,
// without the prompt: start is not interactive. The first apply, against
// revision 0, prints only the summary: the whole config is new. A blocked plan
// is printed and refused. Then it reports where gateway and identity replicas stand.
func applyForStart(ctx context.Context, client *controlplane.Client, cfg *plat5proj.LoadedConfig, w io.Writer) error {
	if client == nil || !config.IsLoopbackURL(client.BaseURL) {
		baseURL := ""
		if client != nil {
			baseURL = client.BaseURL
		}
		return fmt.Errorf("plat5 start refuses to apply to non-loopback control plane %q (use plat5 apply for remote deployments)", baseURL)
	}
	p, err := client.DryRunContext(ctx, cfg.Flat)
	if err != nil {
		return explain(cfg, err)
	}
	if p.IsEmpty() {
		_, _ = fmt.Fprintf(w, "  No changes: revision %d matches %s.\n", p.Revision, cfg.Path)
		return nil
	}
	if p.Revision == 0 && p.Summary.Blocked == 0 {
		s := p.Summary
		_, _ = fmt.Fprintf(w, "  First apply: %d to add.\n", s.Add)
	} else {
		printPlan(w, p)
	}
	if p.Summary.Blocked > 0 {
		return fmt.Errorf("the plan has blocked changes; nothing applied")
	}
	applied, err := client.ApplyConfigContext(ctx, applyBody(cfg.Flat, p.Revision), controlplane.ApplyOptions{})
	if err != nil {
		return explain(cfg, err)
	}
	_, _ = fmt.Fprintf(w, "  Applied revision %d.\n", applied.Revision)
	return reportGateway(ctx, client, applied.Revision, w, "  ")
}

// rootKinds is the config's root kinds, by name, with each one's collection at
// the gateway: the first piece of its path (/orgs/{organization} is orgs).
func rootKinds(flat map[string]any) []devseed.RootKind {
	tenancy, _ := flat["tenancy"].(map[string]any)
	kinds, _ := tenancy["kinds"].(map[string]any)
	var out []devseed.RootKind
	for name, raw := range kinds {
		k, _ := raw.(map[string]any)
		if parent, ok := k["parent"]; ok && parent != nil {
			if ps, ok := parent.(string); !ok || strings.TrimSpace(ps) != "" {
				continue
			}
		}
		path, _ := k["path"].(string)
		collection, _, _ := strings.Cut(strings.TrimPrefix(path, "/"), "/")
		out = append(out, devseed.RootKind{Kind: name, Collection: collection})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Kind < out[j].Kind })
	return out
}

// collectURLHosts discovers container hostnames across plat5.yml (services.*.url),
// operator.yml (services.*.url), idp_config / operator_idp_config (jwks_uri, issuer),
// and .env.local (AUTHORIZER_URL, OPERATOR_AUTHORIZER_URL, AUTH_JWKS_URI,
// OPERATOR_AUTH_JWKS_URI, otel.endpoint), sorted and deduplicated.
func collectURLHosts(flat map[string]any, cfg config.Resolved) []string {
	seen := map[string]bool{}
	var out []string
	add := func(rawURL string) {
		s := strings.TrimSpace(rawURL)
		if s == "" {
			return
		}
		if !strings.Contains(s, "://") {
			// Handle schemeless host:port values such as OTLP gRPC endpoints (collector:4317).
			s = "http://" + s
		}
		u, err := url.Parse(s)
		if err != nil || u.Hostname() == "" || seen[u.Hostname()] {
			return
		}
		seen[u.Hostname()] = true
		out = append(out, u.Hostname())
	}
	addMapURLs := func(doc map[string]any) {
		services, _ := doc["services"].(map[string]any)
		for _, raw := range services {
			svc, _ := raw.(map[string]any)
			s, _ := svc["url"].(string)
			add(s)
			if iu, _ := svc["internal_url"].(string); iu != "" {
				add(iu)
			}
		}
	}
	addMapURLs(flat)
	if cfg.OperatorConfig != "" {
		if data, err := os.ReadFile(cfg.OperatorConfig); err == nil {
			var opDoc map[string]any
			if yaml.Unmarshal(data, &opDoc) == nil {
				addMapURLs(opDoc)
			}
		}
	}
	for _, idpPath := range []string{cfg.IdPConfig, cfg.OperatorIdPConfig} {
		if idpPath == "" {
			continue
		}
		if idpCfg, err := plat5auth.LoadIDPConfigFile(idpPath); err == nil {
			for _, iss := range idpCfg.Issuers {
				add(iss.JWKSURI)
				add(iss.Issuer)
			}
		}
	}
	for _, envKey := range []string{
		"AUTHORIZER_URL", "OPERATOR_AUTHORIZER_URL",
		"AUTH_JWKS_URI", "AUTH_ISSUER",
		"OPERATOR_AUTH_JWKS_URI", "OPERATOR_AUTH_ISSUER",
	} {
		add(cfg.Env[envKey])
	}
	add(cfg.OtelEndpoint)
	sort.Strings(out)
	return out
}
