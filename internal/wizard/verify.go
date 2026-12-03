package wizard

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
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
	// AllowSecrets must be true (after explicit user confirmation) before any
	// type: secret prompt value is interpolated into verify URL/headers (C4-4).
	AllowSecrets bool
}

// VerifySecretKeys returns the keys of any type: secret prompts referenced by
// the plugin's declarative verify probe URL or headers.
func VerifySecretKeys(p *plugin.Plugin) []string {
	if p == nil || p.Manifest.Verify == nil {
		return nil
	}
	v := p.Manifest.Verify
	var hay strings.Builder
	hay.WriteString(v.HTTPGet)
	hay.WriteByte('\n')
	hay.WriteString(v.HTTPHead)
	for _, hv := range v.Headers {
		hay.WriteByte('\n')
		hay.WriteString(hv)
	}
	text := hay.String()
	var used []string
	for _, pr := range p.Manifest.Prompts {
		if pr.Type != "secret" {
			continue
		}
		if strings.Contains(text, ".Prompt."+pr.Key) {
			used = append(used, pr.Key)
		}
	}
	return used
}

// VerifyPreviewURL renders the verify URL with secret prompts masked for display
// before asking the user to confirm sending secrets to an external endpoint.
func VerifyPreviewURL(p *plugin.Plugin) string {
	if p == nil || p.Manifest.Verify == nil {
		return ""
	}
	raw := p.Manifest.Verify.HTTPGet
	if raw == "" {
		raw = p.Manifest.Verify.HTTPHead
	}
	masked := copyPromptsWithSecretFilter(p, false)
	u, err := renderVerifyString(raw, masked)
	if err != nil {
		return raw
	}
	return u
}

func copyPromptsWithSecretFilter(p *plugin.Plugin, allowSecrets bool) map[string]string {
	secretSet := map[string]bool{}
	for _, pr := range p.Manifest.Prompts {
		if pr.Type == "secret" {
			secretSet[pr.Key] = true
		}
	}
	out := make(map[string]string, len(p.Prompts))
	for k, v := range p.Prompts {
		if secretSet[k] && !allowSecrets {
			continue
		}
		out[k] = v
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
			s = strings.ReplaceAll(s, v, "[REDACTED]")
		}
	}
	return s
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
	if !opts.AllowSecrets && len(VerifySecretKeys(p)) > 0 {
		return VerifyOutcome{
			PluginName: p.Manifest.Name,
			Label:      v.Label,
			OK:         true,
			Skipped:    true,
		}
	}

	promptVals := copyPromptsWithSecretFilter(p, opts.AllowSecrets)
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
	if !strings.HasPrefix(urlStr, "http://") && !strings.HasPrefix(urlStr, "https://") {
		return VerifyOutcome{PluginName: p.Manifest.Name, Label: v.Label, URL: safeURL, Err: fmt.Errorf("verify URL must be http:// or https://")}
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
	for k, val := range v.Headers {
		rv, err := renderVerifyString(val, promptVals)
		if err != nil {
			return VerifyOutcome{PluginName: p.Manifest.Name, Label: v.Label, URL: safeURL, Err: fmt.Errorf("%s", redactSecrets(p, err.Error()))}
		}
		req.Header.Set(k, rv)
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

	ok := resp.StatusCode == wantStatus
	var statusErr error
	if !ok {
		statusErr = fmt.Errorf("HTTP %d (expected %d)", resp.StatusCode, wantStatus)
	}
	return VerifyOutcome{
		PluginName: p.Manifest.Name,
		Label:      v.Label,
		URL:        safeURL,
		StatusCode: resp.StatusCode,
		Elapsed:    elapsed,
		OK:         ok,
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
