package wizard

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"text/template"
	"time"

	"github.com/charmbracelet/bubbles/spinner"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/plat5dev/cli/internal/plugin"
)

// VerifyOutcome is the result of a plugin's read-only HTTP preflight check.
type VerifyOutcome struct {
	PluginName string
	Label      string
	URL        string
	StatusCode int
	Elapsed    time.Duration
	OK         bool
	Skipped    bool
	Err        error
}

// VerifyOptions controls optional behaviors of RunVerifyCheckWithOptions.
type VerifyOptions struct {
	Client *http.Client
	// AllowedSecretKeys explicitly lists the type: secret prompt keys the user
	// confirmed may be interpolated into the verify URL/headers (C4-4). Any
	// secret key not explicitly allowed here is excluded from template rendering.
	AllowedSecretKeys map[string]bool
	// AllowSecrets is a legacy boolean retained for backward compatibility when
	// AllowedSecretKeys is nil. Prefer AllowedSecretKeys so confirming one
	// secret never unlocks an unconfirmed secret.
	AllowSecrets bool
	// ExpectedOrigin optionally binds execution to the exact normalized target
	// origin (scheme://host[:port]) confirmed by the user in the preview prompt.
	ExpectedOrigin string
}

// VerifySecretKeys detects every type: secret prompt whose value can influence
// the rendered verify URL or headers using differential taint detection (C4-4).
func VerifySecretKeys(p *plugin.Plugin) []string {
	if p == nil || p.Manifest.Verify == nil {
		return nil
	}
	var secretKeys []string
	for _, pr := range p.Manifest.Prompts {
		if pr.Type == "secret" {
			secretKeys = append(secretKeys, pr.Key)
		}
	}
	if len(secretKeys) == 0 {
		return nil
	}

	v := p.Manifest.Verify
	basePrompts := copyPromptsWithSecretFilter(p, nil)
	baseOut, baseErr := renderVerifyAll(v, basePrompts)

	sentinelFor := func(key string) string {
		return "__PLAT5_VERIFY_TAINT_SENTINEL_" + key + "_7b4d2f9a__"
	}

	tainted := make(map[string]bool, len(secretKeys))
	for _, key := range secretKeys {
		probe := cloneStringMap(basePrompts)
		probe[key] = sentinelFor(key)
		out, err := renderVerifyAll(v, probe)
		if baseErr != nil || err != nil || !stringSlicesEqual(baseOut, out) {
			tainted[key] = true
			continue
		}
		if actual := p.Prompts[key]; actual != "" {
			probeActual := cloneStringMap(basePrompts)
			probeActual[key] = actual
			outA, errA := renderVerifyAll(v, probeActual)
			if errA != nil || !stringSlicesEqual(baseOut, outA) {
				tainted[key] = true
			}
		}
	}

	// Leave-one-out pass catches multi-secret conjunctions such as
	// `[[if and (index .Prompt "s1") (index .Prompt "s2")]][[index .Prompt "s2"]][[end]]`.
	if len(secretKeys) > 1 {
		allPrompts := cloneStringMap(basePrompts)
		for _, key := range secretKeys {
			allPrompts[key] = sentinelFor(key)
		}
		allOut, allErr := renderVerifyAll(v, allPrompts)
		for _, key := range secretKeys {
			if tainted[key] {
				continue
			}
			without := cloneStringMap(allPrompts)
			delete(without, key)
			outW, errW := renderVerifyAll(v, without)
			if allErr != nil || errW != nil || !stringSlicesEqual(allOut, outW) {
				tainted[key] = true
			}
		}
	}

	var used []string
	for _, key := range secretKeys {
		if tainted[key] {
			used = append(used, key)
		}
	}
	return used
}

func renderVerifyAll(v *plugin.Verify, prompts map[string]string) ([]string, error) {
	headerKeys := make([]string, 0, len(v.Headers))
	for k := range v.Headers {
		headerKeys = append(headerKeys, k)
	}
	sort.Strings(headerKeys)

	out := make([]string, 0, 2+len(headerKeys))
	for _, tmpl := range []string{v.HTTPGet, v.HTTPHead} {
		rendered, err := renderVerifyString(tmpl, prompts)
		if err != nil {
			return nil, err
		}
		out = append(out, rendered)
	}
	for _, k := range headerKeys {
		rendered, err := renderVerifyString(v.Headers[k], prompts)
		if err != nil {
			return nil, err
		}
		out = append(out, rendered)
	}
	return out, nil
}

func cloneStringMap(in map[string]string) map[string]string {
	out := make(map[string]string, len(in)+1)
	for k, v := range in {
		out[k] = v
	}
	return out
}

func stringSlicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func effectiveAllowedSecrets(needed []string, opts VerifyOptions) (map[string]bool, bool) {
	if opts.AllowedSecretKeys != nil {
		for _, k := range needed {
			if !opts.AllowedSecretKeys[k] {
				return nil, false
			}
		}
		return opts.AllowedSecretKeys, true
	}
	if len(needed) == 0 {
		return nil, true
	}
	if !opts.AllowSecrets {
		return nil, false
	}
	allowed := make(map[string]bool, len(needed))
	for _, k := range needed {
		allowed[k] = true
	}
	return allowed, true
}

func verifyURLOrigin(rawURL string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return "", err
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", fmt.Errorf("verify URL must be http:// or https://")
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return "", fmt.Errorf("verify URL must include a host")
	}
	port := u.Port()
	if (scheme == "http" && port == "80") || (scheme == "https" && port == "443") {
		port = ""
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if port != "" {
		return scheme + "://" + host + ":" + port, nil
	}
	return scheme + "://" + host, nil
}

// VerifyPreview renders the verify URL using the actual values of secretKeys
// (redacted for display) and returns its normalized target origin
// (scheme://host[:port]). It returns an error if the URL is invalid or if the
// target origin changes between secret-omitted and secret-populated renders
// (preventing secret-conditional preview spoofing).
func VerifyPreview(p *plugin.Plugin, secretKeys []string) (string, string, error) {
	if p == nil || p.Manifest.Verify == nil {
		return "", "", nil
	}
	raw := p.Manifest.Verify.HTTPGet
	if raw == "" {
		raw = p.Manifest.Verify.HTTPHead
	}
	allowed := make(map[string]bool, len(secretKeys))
	for _, k := range secretKeys {
		if k != "" {
			allowed[k] = true
		}
	}
	withSecrets := copyPromptsWithSecretFilter(p, allowed)
	rendered, err := renderVerifyString(raw, withSecrets)
	if err != nil {
		return redactSecrets(p, raw), "", fmt.Errorf("%s", redactSecrets(p, err.Error()))
	}
	preview := redactSecrets(p, rendered)
	origin, err := verifyURLOrigin(rendered)
	if err != nil {
		return preview, "", fmt.Errorf("%s", redactSecrets(p, err.Error()))
	}
	if len(allowed) > 0 {
		baseURL, baseErr := renderVerifyString(raw, copyPromptsWithSecretFilter(p, nil))
		baseOrigin, baseOriginErr := verifyURLOrigin(baseURL)
		if baseErr != nil || baseOriginErr != nil {
			return preview, origin, fmt.Errorf("refusing verify probe: target origin %s depends on secret prompts", redactSecrets(p, origin))
		}
		if baseOrigin != origin {
			return preview, origin, fmt.Errorf("refusing verify probe: target origin changes when secret prompts are populated (%s vs %s)", redactSecrets(p, baseOrigin), redactSecrets(p, origin))
		}
	}
	return preview, origin, nil
}

// VerifyPreviewURL renders the verify URL using the actual values of secretKeys
// (defaulting to VerifySecretKeys(p) when omitted) with all secrets redacted
// for display before asking the user to confirm sending secrets over HTTP.
func VerifyPreviewURL(p *plugin.Plugin, secretKeys ...string) string {
	if p == nil || p.Manifest.Verify == nil {
		return ""
	}
	if len(secretKeys) == 0 {
		secretKeys = VerifySecretKeys(p)
	}
	preview, _, _ := VerifyPreview(p, secretKeys)
	return preview
}

func copyPromptsWithSecretFilter(p *plugin.Plugin, allowedSecrets map[string]bool) map[string]string {
	secretSet := map[string]bool{}
	for _, pr := range p.Manifest.Prompts {
		if pr.Type == "secret" {
			secretSet[pr.Key] = true
		}
	}
	out := make(map[string]string, len(p.Prompts))
	for k, v := range p.Prompts {
		if secretSet[k] && !allowedSecrets[k] {
			continue
		}
		out[k] = v
	}
	return out
}

func secretVariants(v string) []string {
	if len(v) < 4 {
		return nil
	}
	raw := []byte(v)
	// Padded forms before unpadded forms so replacement doesn't leave stray '=' suffixes.
	candidates := []string{
		base64.StdEncoding.EncodeToString(raw),
		base64.URLEncoding.EncodeToString(raw),
		base64.RawStdEncoding.EncodeToString(raw),
		base64.RawURLEncoding.EncodeToString(raw),
		v,
	}
	seen := make(map[string]bool, len(candidates))
	out := make([]string, 0, len(candidates))
	for _, c := range candidates {
		if len(c) >= 4 && !seen[c] {
			seen[c] = true
			out = append(out, c)
		}
	}
	return out
}

func redactSecrets(p *plugin.Plugin, s string) string {
	if p == nil || s == "" {
		return s
	}
	for _, pr := range p.Manifest.Prompts {
		if pr.Type != "secret" {
			continue
		}
		if v := strings.TrimSpace(p.Prompts[pr.Key]); len(v) >= 4 {
			for _, variant := range secretVariants(v) {
				s = strings.ReplaceAll(s, variant, "[REDACTED]")
			}
		}
	}
	return s
}

func findUnconfirmedSecretLeak(p *plugin.Plugin, allowedSecrets map[string]bool, urlStr string, headers map[string]string) string {
	for _, pr := range p.Manifest.Prompts {
		if pr.Type != "secret" || allowedSecrets[pr.Key] {
			continue
		}
		v := strings.TrimSpace(p.Prompts[pr.Key])
		if len(v) < 4 {
			continue
		}
		for _, variant := range secretVariants(v) {
			if strings.Contains(urlStr, variant) {
				return pr.Key
			}
			for _, hv := range headers {
				if strings.Contains(hv, variant) {
					return pr.Key
				}
			}
		}
	}
	return ""
}

func noRedirects(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

// RunVerifyCheck executes a plugin's declarative verify probe using non-secret
// answered prompts (secrets excluded unless RunVerifyCheckWithOptions is called
// with AllowSecrets: true after confirmation).
func RunVerifyCheck(ctx context.Context, p *plugin.Plugin, client *http.Client) VerifyOutcome {
	return RunVerifyCheckWithOptions(ctx, p, VerifyOptions{Client: client, AllowSecrets: false})
}

// RunVerifyCheckWithOptions executes a plugin's read-only HTTP preflight probe
// with redirects disabled and all secret values redacted from returned fields.
func RunVerifyCheckWithOptions(ctx context.Context, p *plugin.Plugin, opts VerifyOptions) VerifyOutcome {
	v := p.Manifest.Verify
	if v == nil {
		return VerifyOutcome{PluginName: p.Manifest.Name, OK: true}
	}
	neededSecrets := VerifySecretKeys(p)
	allowedSecrets, ok := effectiveAllowedSecrets(neededSecrets, opts)
	if !ok {
		return VerifyOutcome{
			PluginName: p.Manifest.Name,
			Label:      v.Label,
			OK:         true,
			Skipped:    true,
		}
	}

	promptVals := copyPromptsWithSecretFilter(p, allowedSecrets)
	method := http.MethodGet
	rawURL := v.HTTPGet
	if rawURL == "" && v.HTTPHead != "" {
		method = http.MethodHead
		rawURL = v.HTTPHead
	}
	urlStr, err := renderVerifyString(rawURL, promptVals)
	if err != nil {
		return VerifyOutcome{PluginName: p.Manifest.Name, Label: v.Label, Err: fmt.Errorf("%s", redactSecrets(p, err.Error()))}
	}
	safeURL := redactSecrets(p, urlStr)
	actualOrigin, err := verifyURLOrigin(urlStr)
	if err != nil {
		return VerifyOutcome{PluginName: p.Manifest.Name, Label: v.Label, URL: safeURL, Err: fmt.Errorf("%s", redactSecrets(p, err.Error()))}
	}
	if wantRaw := strings.TrimSpace(opts.ExpectedOrigin); wantRaw != "" {
		wantOrigin, werr := verifyURLOrigin(wantRaw)
		if werr != nil || actualOrigin != wantOrigin {
			return VerifyOutcome{
				PluginName: p.Manifest.Name,
				Label:      v.Label,
				URL:        safeURL,
				Err:        fmt.Errorf("refusing verify request: rendered target origin %q does not match confirmed origin %q", redactSecrets(p, actualOrigin), redactSecrets(p, wantRaw)),
			}
		}
	}
	if len(allowedSecrets) > 0 {
		baseURL, baseErr := renderVerifyString(rawURL, copyPromptsWithSecretFilter(p, nil))
		baseOrigin, baseOriginErr := verifyURLOrigin(baseURL)
		if baseErr != nil || baseOriginErr != nil {
			return VerifyOutcome{
				PluginName: p.Manifest.Name,
				Label:      v.Label,
				URL:        safeURL,
				Err:        fmt.Errorf("refusing verify request: target origin %q must not depend on secret prompts", redactSecrets(p, actualOrigin)),
			}
		}
		if baseOrigin != actualOrigin {
			return VerifyOutcome{
				PluginName: p.Manifest.Name,
				Label:      v.Label,
				URL:        safeURL,
				Err:        fmt.Errorf("refusing verify request: target origin changed when secret prompts were populated (%q vs %q)", redactSecrets(p, baseOrigin), redactSecrets(p, actualOrigin)),
			}
		}
	}

	timeout := 5 * time.Second
	if v.Timeout != "" {
		if d, err := time.ParseDuration(v.Timeout); err == nil && d > 0 && d <= 15*time.Second {
			timeout = d
		}
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, method, urlStr, nil)
	if err != nil {
		return VerifyOutcome{PluginName: p.Manifest.Name, Label: v.Label, URL: safeURL, Err: fmt.Errorf("%s", redactSecrets(p, err.Error()))}
	}
	renderedHeaders := make(map[string]string, len(v.Headers))
	for k, val := range v.Headers {
		rv, err := renderVerifyString(val, promptVals)
		if err != nil {
			return VerifyOutcome{PluginName: p.Manifest.Name, Label: v.Label, URL: safeURL, Err: fmt.Errorf("%s", redactSecrets(p, err.Error()))}
		}
		renderedHeaders[k] = rv
		req.Header.Set(k, rv)
	}
	if leakedKey := findUnconfirmedSecretLeak(p, allowedSecrets, urlStr, renderedHeaders); leakedKey != "" {
		return VerifyOutcome{
			PluginName: p.Manifest.Name,
			Label:      v.Label,
			URL:        safeURL,
			Err:        fmt.Errorf("refusing verify request: unconfirmed secret prompt %q detected in rendered probe", leakedKey),
		}
	}

	var httpClient *http.Client
	if opts.Client != nil {
		cp := *opts.Client
		if cp.CheckRedirect == nil {
			cp.CheckRedirect = noRedirects
		}
		httpClient = &cp
	} else {
		httpClient = &http.Client{Timeout: timeout, CheckRedirect: noRedirects}
	}

	wantStatus := v.ExpectStatus
	if wantStatus == 0 {
		wantStatus = http.StatusOK
	}

	start := time.Now()
	resp, err := httpClient.Do(req)
	elapsed := time.Since(start)
	if err != nil {
		return VerifyOutcome{PluginName: p.Manifest.Name, Label: v.Label, URL: safeURL, Elapsed: elapsed, Err: fmt.Errorf("%s", redactSecrets(p, err.Error()))}
	}
	defer func() { _ = resp.Body.Close() }()

	statusOK := resp.StatusCode == wantStatus
	var statusErr error
	if !statusOK {
		statusErr = fmt.Errorf("HTTP %d (expected %d)", resp.StatusCode, wantStatus)
	}
	return VerifyOutcome{
		PluginName: p.Manifest.Name,
		Label:      v.Label,
		URL:        safeURL,
		StatusCode: resp.StatusCode,
		Elapsed:    elapsed,
		OK:         statusOK,
		Err:        statusErr,
	}
}

func renderVerifyString(src string, prompts map[string]string) (string, error) {
	if !strings.Contains(src, "[[") {
		return src, nil
	}
	funcs := template.FuncMap{
		"lower":      strings.ToLower,
		"upper":      strings.ToUpper,
		"trimSuffix": strings.TrimSuffix,
		"trimPrefix": strings.TrimPrefix,
		"join":       strings.Join,
		"base64":     func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) },
	}
	t, err := template.New("verify").Delims("[[", "]]").Funcs(funcs).Option("missingkey=zero").Parse(src)
	if err != nil {
		return "", err
	}
	var buf bytes.Buffer
	if err := t.Execute(&buf, struct{ Prompt map[string]string }{Prompt: prompts}); err != nil {
		return "", err
	}
	return buf.String(), nil
}

// VerifyAction is what the user chose when a verify probe failed.
type VerifyAction int

const (
	VerifyContinue VerifyAction = iota
	VerifyRetryEdit
	VerifyCancel
)

// RunVerifySpinner runs an animated Bubble Tea preflight check for p.
func RunVerifySpinner(p *plugin.Plugin, client *http.Client) (VerifyOutcome, VerifyAction, error) {
	return RunVerifySpinnerWithOptions(p, VerifyOptions{Client: client})
}

// RunVerifySpinnerWithOptions runs the animated verify check with explicit options.
func RunVerifySpinnerWithOptions(p *plugin.Plugin, opts VerifyOptions) (VerifyOutcome, VerifyAction, error) {
	if p.Manifest.Verify == nil {
		return VerifyOutcome{PluginName: p.Manifest.Name, OK: true}, VerifyContinue, nil
	}
	m := newVerifyModel(p, opts)
	finalModel, err := tea.NewProgram(m).Run()
	if err != nil {
		return VerifyOutcome{}, VerifyCancel, err
	}
	vm := finalModel.(verifyModel)
	return vm.outcome, vm.action, nil
}

type verifyDoneMsg struct{ outcome VerifyOutcome }

type verifyModel struct {
	plugin  *plugin.Plugin
	opts    VerifyOptions
	spin    spinner.Model
	done    bool
	outcome VerifyOutcome
	action  VerifyAction
}

func newVerifyModel(p *plugin.Plugin, opts VerifyOptions) verifyModel {
	sp := spinner.New()
	sp.Spinner = spinner.Dot
	sp.Style = lipgloss.NewStyle().Foreground(lipgloss.Color("63"))
	return verifyModel{plugin: p, opts: opts, spin: sp, action: VerifyContinue}
}

func (m verifyModel) Init() tea.Cmd {
	return tea.Batch(m.spin.Tick, func() tea.Msg {
		return verifyDoneMsg{outcome: RunVerifyCheckWithOptions(context.Background(), m.plugin, m.opts)}
	})
}

func (m verifyModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case verifyDoneMsg:
		m.done = true
		m.outcome = msg.outcome
		if m.outcome.OK {
			m.action = VerifyContinue
			return m, tea.Quit
		}
		return m, nil
	case spinner.TickMsg:
		if !m.done {
			var cmd tea.Cmd
			m.spin, cmd = m.spin.Update(msg)
			return m, cmd
		}
	case tea.KeyMsg:
		switch msg.String() {
		case "ctrl+c":
			m.action = VerifyCancel
			return m, tea.Quit
		case "r", "R":
			if m.done && !m.outcome.OK {
				m.action = VerifyRetryEdit
				return m, tea.Quit
			}
		case "enter":
			if m.done {
				m.action = VerifyContinue
				return m, tea.Quit
			}
		}
	}
	return m, nil
}

func (m verifyModel) View() string {
	label := m.plugin.Manifest.Verify.Label
	if label == "" {
		label = "Verifying " + m.plugin.Manifest.Name
	}
	if !m.done {
		return fmt.Sprintf("  %s %s…\n", m.spin.View(), label)
	}
	if m.outcome.Skipped {
		dim := lipgloss.NewStyle().Foreground(lipgloss.Color("241"))
		return fmt.Sprintf("  %s %s (skipped — uses secret prompts)\n", dim.Render("○"), label)
	}
	if m.outcome.OK {
		okStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("42"))
		return fmt.Sprintf("  %s %s (%d OK, %dms)\n", okStyle.Render("✓"), m.outcome.URL, m.outcome.StatusCode, m.outcome.Elapsed.Milliseconds())
	}
	warnStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("214"))
	return fmt.Sprintf("  %s %s failed: %v\n    [r] re-edit prompts · [enter] continue anyway · [ctrl+c] cancel\n",
		warnStyle.Render("!"), label, m.outcome.Err)
}
