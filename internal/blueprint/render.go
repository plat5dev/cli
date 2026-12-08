package blueprint

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"strings"
	"text/template"
	"text/template/parse"

	"github.com/plat5dev/cli/internal/config"
	"github.com/plat5dev/cli/internal/plugin"
	"gopkg.in/yaml.v3"
)

// TemplateContext is the typed context exposed to [[ ]] templates.
type TemplateContext struct {
	ProjectID           string
	ServiceName         string
	TargetDir           string
	SecretBrand         string
	PermissionSeparator string
	Prompt              map[string]string
	Slot                string
	Selected            map[string]string
	Services            []string
	HasOperator         bool
	HasCustomerConsole  bool
	Kinds               []KindInfo
	KindNames           []string
	RootKind            KindInfo
	HasAuthorizer       bool
	ManagesRoles        bool
}

// Perm joins permission segments using the active PermissionSeparator.
func (c *TemplateContext) Perm(parts ...string) string {
	return strings.Join(parts, c.PermissionSeparator)
}

func templateContext(spec Spec, p *plugin.Plugin, permSep string, selected map[string]string, services []string, hasOperator, hasCustomerConsole bool, kinds []KindInfo, kindNames []string, rootKind KindInfo, hasAuthorizer, managesRoles bool) *TemplateContext {
	return &TemplateContext{
		ProjectID:           spec.ProjectID,
		ServiceName:         p.ServiceName,
		SecretBrand:         spec.SecretBrand,
		PermissionSeparator: permSep,
		Prompt:              map[string]string{},
		Slot:                p.Slot,
		Selected:            selected,
		Services:            services,
		HasOperator:         hasOperator,
		HasCustomerConsole:  hasCustomerConsole,
		Kinds:               kinds,
		KindNames:           kindNames,
		RootKind:            rootKind,
		HasAuthorizer:       hasAuthorizer,
		ManagesRoles:        managesRoles,
	}
}

func resolvePrompts(p *plugin.Plugin, ctx *TemplateContext) (map[string]string, error) {
	secretKeys := map[string]bool{}
	for _, pr := range p.Manifest.Prompts {
		if pr.Type == "secret" {
			secretKeys[pr.Key] = true
		}
	}
	out := map[string]string{}
	ctx.Prompt = out
	for _, pr := range p.Manifest.Prompts {
		if !plugin.EvalWhen(pr.When, out) {
			out[pr.Key] = ""
			continue
		}
		val := strings.TrimSpace(p.Prompts[pr.Key])
		if val == "" && pr.Default != "" {
			cp := *ctx
			filtered := make(map[string]string, len(out))
			for k, v := range out {
				if !secretKeys[k] {
					filtered[k] = v
				}
			}
			cp.Prompt = filtered
			rendered, err := renderString(p.Manifest.Name+":prompt."+pr.Key, pr.Default, &cp)
			if err != nil {
				return nil, err
			}
			val = rendered
		}
		if val == "" && pr.IsRequired() {
			return nil, fmt.Errorf("missing required prompt %s.%s (%s); pass --set %s.%s=<value>", p.Manifest.Name, pr.Key, pr.Title, p.Manifest.Name, pr.Key)
		}
		if err := plugin.ValidatePrompt(pr, val); err != nil {
			return nil, fmt.Errorf("prompt %s.%s: %w", p.Manifest.Name, pr.Key, err)
		}
		out[pr.Key] = val
	}
	return out, nil
}

// RenderPromptDefault resolves a prompt's default string using already-answered
// prompts (so interactive prompts and verify probes get templated defaults like
// custom-oidc's jwks_uri!).
func RenderPromptDefault(pluginName, key, defaultTmpl string, answered map[string]string) (string, error) {
	if !strings.Contains(defaultTmpl, "[[") {
		return defaultTmpl, nil
	}
	ctx := &TemplateContext{Prompt: answered}
	return renderString(pluginName+":prompt."+key, defaultTmpl, ctx)
}

func templateFuncs(ctx *TemplateContext) template.FuncMap {
	return template.FuncMap{
		"lower":      strings.ToLower,
		"upper":      strings.ToUpper,
		"trimSuffix": strings.TrimSuffix,
		"trimPrefix": strings.TrimPrefix,
		"join":       strings.Join,
		"perm":       ctx.Perm,
		"base64":     func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) },
	}
}

func renderString(name, src string, ctx *TemplateContext) (string, error) {
	if !strings.Contains(src, "[[") {
		return src, nil
	}
	t, err := template.New(name).Delims("[[", "]]").Funcs(templateFuncs(ctx)).Option("missingkey=zero").Parse(src)
	if err != nil {
		return "", fmt.Errorf("template %s: %w", name, err)
	}
	var buf bytes.Buffer
	if err := t.Execute(&buf, ctx); err != nil {
		return "", fmt.Errorf("template %s: %w", name, err)
	}
	return buf.String(), nil
}

// renderValue renders a YAML fragment scalar string, additionally supporting
// the `list` helper so fragments can emit dynamic YAML sequences of arbitrary
// length (for example `bindable_at: '[[list .KindNames]]'` or inside `[[range]]`).
func renderValue(name, src string, ctx *TemplateContext) (any, error) {
	if !strings.Contains(src, "[[") {
		return src, nil
	}
	captured := make([]any, 0)
	hasCaptured := false
	funcs := templateFuncs(ctx)
	funcs["list"] = func(items ...any) string {
		hasCaptured = true
		for _, item := range items {
			switch v := item.(type) {
			case []string:
				for _, s := range v {
					captured = append(captured, s)
				}
			case []any:
				captured = append(captured, v...)
			default:
				captured = append(captured, v)
			}
		}
		return ""
	}
	t, err := template.New(name).Delims("[[", "]]").Funcs(funcs).Option("missingkey=zero").Parse(src)
	if err != nil {
		return nil, fmt.Errorf("template %s: %w", name, err)
	}
	var buf bytes.Buffer
	if err := t.Execute(&buf, ctx); err != nil {
		return nil, fmt.Errorf("template %s: %w", name, err)
	}
	if hasCaptured {
		if strings.TrimSpace(buf.String()) != "" {
			return nil, fmt.Errorf("template %s: list helper cannot be combined with surrounding text", name)
		}
		return captured, nil
	}
	if strings.TrimSpace(buf.String()) == "" && t.Tree != nil && templateCallsFunc(t.Root, "list") {
		return []any{}, nil
	}
	return buf.String(), nil
}

func templateCallsFunc(node parse.Node, fn string) bool {
	if node == nil {
		return false
	}
	switch n := node.(type) {
	case *parse.ListNode:
		if n == nil {
			return false
		}
		for _, child := range n.Nodes {
			if templateCallsFunc(child, fn) {
				return true
			}
		}
	case *parse.ActionNode:
		return templateCallsFunc(n.Pipe, fn)
	case *parse.PipeNode:
		if n == nil {
			return false
		}
		for _, cmd := range n.Cmds {
			if templateCallsFunc(cmd, fn) {
				return true
			}
		}
	case *parse.CommandNode:
		if n == nil {
			return false
		}
		for _, arg := range n.Args {
			if id, ok := arg.(*parse.IdentifierNode); ok && id.Ident == fn {
				return true
			}
			if templateCallsFunc(arg, fn) {
				return true
			}
		}
	case *parse.ChainNode:
		return templateCallsFunc(n.Node, fn)
	case *parse.IfNode:
		return templateCallsFunc(n.Pipe, fn) || templateCallsFunc(n.List, fn) || templateCallsFunc(n.ElseList, fn)
	case *parse.RangeNode:
		return templateCallsFunc(n.Pipe, fn) || templateCallsFunc(n.List, fn) || templateCallsFunc(n.ElseList, fn)
	case *parse.WithNode:
		return templateCallsFunc(n.Pipe, fn) || templateCallsFunc(n.List, fn) || templateCallsFunc(n.ElseList, fn)
	case *parse.TemplateNode:
		return templateCallsFunc(n.Pipe, fn)
	}
	return false
}

func renderAny(name string, v any, ctx *TemplateContext) (any, error) {
	switch t := v.(type) {
	case string:
		return renderValue(name, t, ctx)
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, val := range t {
			rk, err := renderString(name+".key", k, ctx)
			if err != nil {
				return nil, err
			}
			if strings.Contains(k, "[[") && strings.TrimSpace(rk) == "" {
				continue
			}
			rv, err := renderAny(name+"."+rk, val, ctx)
			if err != nil {
				return nil, err
			}
			out[rk] = rv
		}
		return out, nil
	case []any:
		out := make([]any, 0, len(t))
		for _, item := range t {
			rv, err := renderAny(name, item, ctx)
			if err != nil {
				return nil, err
			}
			if _, wasString := item.(string); wasString {
				if expanded, ok := rv.([]any); ok {
					out = append(out, expanded...)
					continue
				}
			}
			out = append(out, rv)
		}
		return out, nil
	default:
		return v, nil
	}
}

// baseLocalYML marshals the initial plat5.local.yml via yaml.v3 instead of
// string formatting so special characters in paths or IDs can never inject YAML.
func baseLocalYML(spec Spec, hasOperator bool) ([]byte, error) {
	type localDoc struct {
		ProjectID     string                    `yaml:"project_id"`
		CLI           string                    `yaml:"cli"`
		Versions      map[string]string         `yaml:"versions,omitempty"`
		Source        map[string]string         `yaml:"source,omitempty"`
		Modules       map[string]bool           `yaml:"modules"`
		Observability config.ObservabilityBlock `yaml:"observability"`
	}
	obsMode := config.ObservabilityLocal
	if spec.NoObservability {
		obsMode = config.ObservabilityOff
	}
	doc := localDoc{
		ProjectID: spec.ProjectID,
		CLI:       ">=" + config.SchemaVersion,
		Modules: map[string]bool{
			config.ModuleAuth:     !spec.NoAuth,
			config.ModuleOperator: hasOperator,
		},
		Observability: config.ObservabilityBlock{Mode: obsMode},
	}
	if len(spec.Versions) > 0 {
		doc.Versions = map[string]string{}
		for _, k := range config.Sources {
			if v := spec.Versions[k]; v != "" {
				doc.Versions[k] = v
			}
		}
	}
	if len(spec.Sources) > 0 {
		doc.Source = map[string]string{}
		for _, k := range config.Sources {
			if v := spec.Sources[k]; v != "" {
				doc.Source[k] = v
			}
		}
	}
	var buf bytes.Buffer
	buf.WriteString("# How plat5 start runs this project on your machine.\n")
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(&doc); err != nil {
		return nil, err
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// mergeEnvFile safely updates .env.example or .env.local content, rejecting
// newlines/NUL bytes and quoting unsafe values via config.FormatEnvValue.
func mergeEnvFile(existing []byte, entries []plugin.EnvEntry, includeValues bool) ([]byte, error) {
	byName := map[string]plugin.EnvEntry{}
	var order []string
	for _, e := range entries {
		if _, seen := byName[e.Name]; !seen {
			order = append(order, e.Name)
		}
		byName[e.Name] = e
	}
	formatEntry := func(e plugin.EnvEntry) (string, error) {
		val := ""
		if includeValues || !e.Secret {
			val = e.Value
		}
		fv, err := config.FormatEnvValue(val)
		if err != nil {
			return "", fmt.Errorf("%s: %w", e.Name, err)
		}
		return fmt.Sprintf("%s=%s", e.Name, fv), nil
	}

	var b strings.Builder
	updated := map[string]bool{}
	if len(existing) > 0 {
		lines := strings.Split(strings.TrimSuffix(string(existing), "\n"), "\n")
		for _, raw := range lines {
			trimmed := strings.TrimSpace(raw)
			if k, _, ok := strings.Cut(trimmed, "="); ok && !strings.HasPrefix(trimmed, "#") {
				key := strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(k, "export "), "export\t"))
				if e, match := byName[key]; match {
					line, err := formatEntry(e)
					if err != nil {
						return nil, err
					}
					b.WriteString(line + "\n")
					updated[key] = true
					continue
				}
			}
			b.WriteString(raw + "\n")
		}
	}
	for _, name := range order {
		if updated[name] {
			continue
		}
		e := byName[name]
		if e.Comment != "" {
			cleanComment := strings.ReplaceAll(strings.ReplaceAll(e.Comment, "\r", " "), "\n", " ")
			fmt.Fprintf(&b, "# %s\n", cleanComment)
		}
		line, err := formatEntry(e)
		if err != nil {
			return nil, err
		}
		b.WriteString(line + "\n")
	}
	return []byte(b.String()), nil
}

func appendLines(existing []byte, lines []string) []byte {
	var b strings.Builder
	have := map[string]bool{}
	if len(existing) > 0 {
		text := string(existing)
		b.WriteString(text)
		if !strings.HasSuffix(text, "\n") {
			b.WriteByte('\n')
		}
		for _, l := range strings.Split(text, "\n") {
			have[strings.TrimSpace(l)] = true
		}
	}
	for _, l := range lines {
		l = strings.TrimSpace(l)
		if l == "" || have[l] {
			continue
		}
		have[l] = true
		b.WriteString(l + "\n")
	}
	return []byte(b.String())
}

// buildInMemoryEnv parses existing .env.local bytes and overlays newly generated
// env entries (new entries take precedence, matching mergeEnvFile).
func buildInMemoryEnv(existing []byte, entries []plugin.EnvEntry) map[string]string {
	out := map[string]string{}
	for _, line := range strings.Split(string(existing), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "export ") || strings.HasPrefix(line, "export\t") {
			line = strings.TrimSpace(line[6:])
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if len(v) >= 2 && ((v[0] == '"' && v[len(v)-1] == '"') || (v[0] == '\'' && v[len(v)-1] == '\'')) {
			v = v[1 : len(v)-1]
		}
		if k != "" {
			out[k] = v
		}
	}
	for _, e := range entries {
		out[e.Name] = e.Value
	}
	return out
}
