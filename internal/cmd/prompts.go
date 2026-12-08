package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/charmbracelet/huh"
	"github.com/plat5dev/cli/internal/blueprint"
	"github.com/plat5dev/cli/internal/plugin"
	"github.com/plat5dev/cli/internal/prompt"
	"github.com/plat5dev/cli/internal/wizard"
	"github.com/spf13/cobra"
)

// promptSetFlags collects --set, --set-env, and --set-file prompt overrides (C4-5).
type promptSetFlags struct {
	set     []string
	setEnv  []string
	setFile []string
}

func (f *promptSetFlags) addFlags(cmd *cobra.Command) {
	cmd.Flags().StringArrayVar(&f.set, "set", nil, "Set a prompt value: key=value, plugin.key=value, or slot.key=value (repeatable)")
	cmd.Flags().StringArrayVar(&f.setEnv, "set-env", nil, "Set a prompt from an env var: key=ENV_VAR, plugin.key=ENV_VAR, or slot.key=ENV_VAR (repeatable)")
	cmd.Flags().StringArrayVar(&f.setFile, "set-file", nil, "Set a prompt from a file: key=/path, plugin.key=/path, or slot.key=/path (repeatable)")
}

// applyPromptFlags parses --set pairs (kept as a helper for unit tests and direct callers).
func applyPromptFlags(plugins []*plugin.Plugin, pairs []string) error {
	_, err := applyAllPromptFlags(plugins, promptSetFlags{set: pairs})
	return err
}

// applyAllPromptFlags resolves --set, --set-env, and --set-file onto plugins,
// validates prompt keys exist on the target plugin, redacts values in errors,
// and returns the set of keys locked by explicit flags (preserved on re-edit).
func applyAllPromptFlags(plugins []*plugin.Plugin, flags promptSetFlags) (map[*plugin.Plugin]map[string]bool, error) {
	bySlot := map[string]*plugin.Plugin{}
	byService := map[string]*plugin.Plugin{}
	byName := map[string][]*plugin.Plugin{}
	for _, p := range plugins {
		if p.Prompts == nil {
			p.Prompts = map[string]string{}
		}
		if p.Slot != "" && p.Slot != plugin.SlotService && p.Slot != plugin.SlotCI && p.Slot != plugin.SlotDeploy {
			bySlot[p.Slot] = p
		}
		if p.Slot == plugin.SlotService && p.ServiceName != "" {
			byService[p.ServiceName] = p
		}
		byName[p.Manifest.Name] = append(byName[p.Manifest.Name], p)
	}

	locked := map[*plugin.Plugin]map[string]bool{}
	setValue := func(flagName, keySpec, val string) error {
		var target *plugin.Plugin
		var pKey string
		if prefix, rest, hasDot := strings.Cut(keySpec, "."); hasDot {
			pKey = rest
			if p, ok := bySlot[prefix]; ok {
				target = p
			} else if p, ok := byService[prefix]; ok {
				target = p
			} else {
				matches := byName[prefix]
				switch len(matches) {
				case 0:
					return fmt.Errorf("%s %q: plugin or slot %q is not selected", flagName, keySpec, prefix)
				case 1:
					target = matches[0]
				default:
					var hints []string
					for _, m := range matches {
						if m.Slot == plugin.SlotService && m.ServiceName != "" {
							hints = append(hints, m.ServiceName+"."+pKey)
						} else {
							hints = append(hints, m.Slot+"."+pKey)
						}
					}
					return fmt.Errorf("%s %q: %q is selected multiple times; disambiguate with %s", flagName, keySpec, prefix, strings.Join(hints, " or "))
				}
			}
		} else {
			if len(plugins) != 1 {
				return fmt.Errorf("%s %q: qualify with <plugin>.%s or <slot>.%s when multiple plugins are selected", flagName, keySpec, keySpec, keySpec)
			}
			target = plugins[0]
			pKey = keySpec
		}

		// Validate that pKey is declared in target's manifest prompts.
		var matched *plugin.Prompt
		var validKeys []string
		for i := range target.Manifest.Prompts {
			pr := &target.Manifest.Prompts[i]
			validKeys = append(validKeys, pr.Key)
			if pr.Key == pKey {
				matched = pr
				break
			}
		}
		if matched == nil {
			if len(validKeys) == 0 {
				return fmt.Errorf("%s %q: plugin %s declares no prompts", flagName, keySpec, target.Manifest.Name)
			}
			return fmt.Errorf("%s %q: unknown prompt key %q for %s (valid keys: %s)", flagName, keySpec, pKey, target.Manifest.Name, strings.Join(validKeys, ", "))
		}

		if err := plugin.ValidatePrompt(*matched, val); err != nil {
			return fmt.Errorf("%s %q: %w", flagName, keySpec, err)
		}

		target.Prompts[pKey] = val
		if locked[target] == nil {
			locked[target] = map[string]bool{}
		}
		locked[target][pKey] = true
		return nil
	}

	for _, raw := range flags.set {
		k, v, ok := strings.Cut(raw, "=")
		if !ok || strings.TrimSpace(k) == "" {
			// Never echo raw values in case a secret was passed.
			return nil, fmt.Errorf("--set %q: want key=value, plugin.key=value, or slot.key=value", strings.TrimSpace(k))
		}
		if err := setValue("--set", strings.TrimSpace(k), v); err != nil {
			return nil, err
		}
	}

	for _, raw := range flags.setEnv {
		k, envName, ok := strings.Cut(raw, "=")
		k = strings.TrimSpace(k)
		envName = strings.TrimSpace(envName)
		if !ok || k == "" || envName == "" {
			return nil, fmt.Errorf("--set-env %q: want key=ENV_VAR, plugin.key=ENV_VAR, or slot.key=ENV_VAR", raw)
		}
		v, found := os.LookupEnv(envName)
		if !found || v == "" {
			return nil, fmt.Errorf("--set-env %s=%s: environment variable %s is unset or empty", k, envName, envName)
		}
		if err := setValue("--set-env", k, v); err != nil {
			return nil, err
		}
	}

	for _, raw := range flags.setFile {
		k, filePath, ok := strings.Cut(raw, "=")
		k = strings.TrimSpace(k)
		filePath = strings.TrimSpace(filePath)
		if !ok || k == "" || filePath == "" {
			return nil, fmt.Errorf("--set-file %q: want key=/path, plugin.key=/path, or slot.key=/path", raw)
		}
		data, err := os.ReadFile(prompt.ExpandPath(filePath))
		if err != nil {
			return nil, fmt.Errorf("--set-file %s: %w", k, err)
		}
		v := strings.TrimRight(string(data), "\r\n")
		if err := setValue("--set-file", k, v); err != nil {
			return nil, err
		}
	}

	return locked, nil
}

type promptVerifyOptions struct {
	yes      bool
	dryRun   bool
	verify   bool
	noVerify bool
	locked   map[*plugin.Plugin]map[string]bool
}

// collectPromptsAndVerify interactively collects missing prompts per plugin and
// runs any declarative HTTP verify probe with retry support, secret confirmation,
// and preservation of --set and prior answers on re-edit (C4-4).
func collectPromptsAndVerify(ctx context.Context, plugins []*plugin.Plugin, opts promptVerifyOptions) error {
	// Skip live verification under --dry-run (C4-4).
	runVerify := !opts.dryRun && !opts.noVerify
	if opts.yes && !opts.verify {
		runVerify = false
	}

	if opts.yes {
		if !runVerify {
			return nil
		}
		for _, p := range plugins {
			if p.Manifest.Verify == nil {
				continue
			}
			// Fill templated defaults before non-interactive --verify so probes like
			// custom-oidc get rendered jwks_uri values.
			renderPromptDefaultsInPlace(p)
			if len(wizard.VerifySecretKeys(p)) > 0 {
				fmt.Printf("  ○ Skipping verify for %s (probe references secret prompts; run interactively to confirm)\n", p.Manifest.Name)
				continue
			}
			res := wizard.RunVerifyCheck(ctx, p, nil)
			if !res.OK && !res.Skipped {
				return fmt.Errorf("verify %s (%s): %v", p.Manifest.Name, res.URL, res.Err)
			}
			if res.OK && !res.Skipped {
				fmt.Printf("  ✓ %s (%d OK, %dms)\n", res.URL, res.StatusCode, res.Elapsed.Milliseconds())
			}
		}
		return nil
	}

	if !prompt.Interactive() {
		return nil
	}

	for _, p := range plugins {
		if len(p.Manifest.Prompts) == 0 && p.Manifest.Verify == nil {
			continue
		}
		reEditing := false
		for {
			if err := collectPluginPrompts(p, opts.locked[p], reEditing); err != nil {
				return err
			}
			renderPromptDefaultsInPlace(p)
			if !runVerify || p.Manifest.Verify == nil {
				break
			}

			verifyOpts := wizard.VerifyOptions{}
			if secretKeys := wizard.VerifySecretKeys(p); len(secretKeys) > 0 {
				allow, confirmedOrigin, err := confirmSecretVerify(p, secretKeys)
				if err != nil {
					return err
				}
				if !allow {
					fmt.Printf("  ○ Skipped verify for %s.\n", p.Manifest.Name)
					break
				}
				allowed := make(map[string]bool, len(secretKeys))
				for _, k := range secretKeys {
					allowed[k] = true
				}
				verifyOpts.AllowedSecretKeys = allowed
				verifyOpts.ExpectedOrigin = confirmedOrigin
			}

			_, action, err := wizard.RunVerifySpinnerWithOptions(p, verifyOpts)
			if err != nil {
				return err
			}
			switch action {
			case wizard.VerifyCancel:
				return wizard.ErrCancelled
			case wizard.VerifyRetryEdit:
				reEditing = true
				continue
			default:
				// VerifyContinue
			}
			break
		}
	}
	return nil
}

// confirmSecretVerify displays the masked verify URL, confirmed target origin,
// secret prompt keys, and header names, requiring explicit interactive
// confirmation before sending any type: secret prompt over HTTP (C4-4).
func confirmSecretVerify(p *plugin.Plugin, secretKeys []string) (bool, string, error) {
	previewURL, origin, err := wizard.VerifyPreview(p, secretKeys)
	if err != nil {
		return false, "", fmt.Errorf("verify %s: %w", p.Manifest.Name, err)
	}
	var headerNames []string
	for k := range p.Manifest.Verify.Headers {
		headerNames = append(headerNames, k)
	}
	sort.Strings(headerNames)

	desc := fmt.Sprintf("URL: %s\nOrigin: %s\nSecrets: %s", previewURL, origin, strings.Join(secretKeys, ", "))
	if len(headerNames) > 0 {
		desc += "\nHeaders: " + strings.Join(headerNames, ", ")
	}

	ok := false
	f := huh.NewConfirm().
		Title(fmt.Sprintf("Send %s secret prompt(s) to verify connectivity?", p.Manifest.Name)).
		Description(desc).
		Affirmative("Verify").
		Negative("Skip").
		Value(&ok)
	if err := runForm([]huh.Field{f}); err != nil {
		return false, "", err
	}
	return ok, origin, nil
}

func nonSecretPromptMap(p *plugin.Plugin, src map[string]string) map[string]string {
	secrets := map[string]bool{}
	for _, pr := range p.Manifest.Prompts {
		if pr.Type == "secret" {
			secrets[pr.Key] = true
		}
	}
	out := make(map[string]string, len(src))
	for k, v := range src {
		if !secrets[k] {
			out[k] = v
		}
	}
	return out
}

func renderPromptDefaultsInPlace(p *plugin.Plugin) {
	if p.Prompts == nil {
		p.Prompts = map[string]string{}
	}
	for _, pr := range p.Manifest.Prompts {
		if !plugin.EvalWhen(pr.When, p.Prompts) {
			continue
		}
		if strings.TrimSpace(p.Prompts[pr.Key]) != "" || pr.Default == "" {
			continue
		}
		promptData := nonSecretPromptMap(p, p.Prompts)
		if rendered, err := blueprint.RenderPromptDefault(p.Manifest.Name, pr.Key, pr.Default, promptData); err == nil {
			p.Prompts[pr.Key] = rendered
		}
	}
}

// collectPluginPrompts prompts for all applicable unanswered prompts on p (or
// all non-locked prompts when reEditing is true, preserving previous answers as
// defaults). Independent consecutive prompts are grouped into one huh.Group so
// Shift+Tab navigates back and forth cleanly.
func collectPluginPrompts(p *plugin.Plugin, locked map[string]bool, reEditing bool) error {
	if p.Prompts == nil {
		p.Prompts = map[string]string{}
	}
	prompts := p.Manifest.Prompts
	i := 0
	for i < len(prompts) {
		// Collect a batch of prompts that can be shown together in one huh.Group
		// (stop before any prompt whose When or templated Default depends on an
		// earlier prompt in the same batch).
		var batch []plugin.Prompt
		batchKeys := map[string]bool{}
		for i < len(prompts) {
			pr := prompts[i]
			if len(batch) > 0 && promptDependsOnKeys(pr, batchKeys) {
				break
			}
			i++
			if !plugin.EvalWhen(pr.When, p.Prompts) {
				continue
			}
			if locked[pr.Key] {
				continue
			}
			if !reEditing {
				if _, already := p.Prompts[pr.Key]; already {
					continue
				}
			}
			batch = append(batch, pr)
			batchKeys[pr.Key] = true
		}
		if len(batch) == 0 {
			continue
		}

		type binding struct {
			pr   plugin.Prompt
			sVal *string
			bVal *bool
		}
		bindings := make([]binding, 0, len(batch))
		fields := make([]huh.Field, 0, len(batch))

		for _, pr := range batch {
			prCopy := pr
			def := p.Prompts[prCopy.Key]
			if def == "" && prCopy.Default != "" {
				promptData := nonSecretPromptMap(p, p.Prompts)
				rendered, err := blueprint.RenderPromptDefault(p.Manifest.Name, prCopy.Key, prCopy.Default, promptData)
				if err == nil && !strings.Contains(rendered, "[[") {
					def = rendered
				}
			}

			if prCopy.Type == "confirm" {
				bVal := strings.EqualFold(def, "true") || def == "1" || strings.EqualFold(def, "yes")
				fields = append(fields, huh.NewConfirm().
					Title(prCopy.Title).
					Description(prCopy.Help).
					Value(&bVal))
				bindings = append(bindings, binding{pr: prCopy, bVal: &bVal})
				continue
			}

			val := def
			validateFn := func(s string) error {
				s = strings.TrimSpace(s)
				if s == "" && prCopy.IsRequired() {
					return fmt.Errorf("%s is required", prCopy.Title)
				}
				return plugin.ValidatePrompt(prCopy, s)
			}

			switch prCopy.Type {
			case "select":
				opts := make([]huh.Option[string], 0, len(prCopy.Options))
				for _, o := range prCopy.Options {
					opts = append(opts, huh.NewOption(o.Label, o.Value))
				}
				fields = append(fields, huh.NewSelect[string]().
					Title(prCopy.Title).
					Description(prCopy.Help).
					Options(opts...).
					Validate(validateFn).
					Value(&val))
			case "secret":
				fields = append(fields, huh.NewInput().
					Title(prCopy.Title).
					Description(prCopy.Help).
					EchoMode(huh.EchoModePassword).
					Validate(validateFn).
					Value(&val))
			default:
				fields = append(fields, huh.NewInput().
					Title(prCopy.Title).
					Description(prCopy.Help).
					Placeholder(prCopy.Placeholder).
					Validate(validateFn).
					Value(&val))
			}
			bindings = append(bindings, binding{pr: prCopy, sVal: &val})
		}

		if err := runForm(fields); err != nil {
			return err
		}
		for _, b := range bindings {
			if b.bVal != nil {
				if *b.bVal {
					p.Prompts[b.pr.Key] = "true"
				} else {
					p.Prompts[b.pr.Key] = "false"
				}
			} else if b.sVal != nil {
				p.Prompts[b.pr.Key] = strings.TrimSpace(*b.sVal)
			}
		}
	}
	return nil
}

func promptDependsOnKeys(pr plugin.Prompt, keys map[string]bool) bool {
	for k := range keys {
		if strings.Contains(pr.When, k) || (strings.Contains(pr.Default, "[[") && strings.Contains(pr.Default, k)) {
			return true
		}
	}
	return false
}

func runForm(fields []huh.Field) error {
	if len(fields) == 0 {
		return nil
	}
	err := huh.NewForm(huh.NewGroup(fields...)).Run()
	if errors.Is(err, huh.ErrUserAborted) {
		return huh.ErrUserAborted
	}
	if err != nil && strings.Contains(err.Error(), "TTY") {
		return errors.New("no terminal to ask on: pass -y with flags or --example")
	}
	return err
}
