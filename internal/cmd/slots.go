package cmd

import (
	"fmt"
	"sort"
	"strings"

	"github.com/plat5dev/cli/internal/plugin"
	"github.com/plat5dev/cli/internal/registry"
	plat5cfg "github.com/plat5dev/plat5/pkg/config"
)

// slotOrder is the deterministic resolution and display order for init slots.
var slotOrder = []string{
	plugin.SlotIdP,
	plugin.SlotAuthorizer,
	plugin.SlotOperatorIdP,
	plugin.SlotOperatorAuthorizer,
	plugin.SlotService,
	plugin.SlotCustomerConsole,
	plugin.SlotOperatorConsole,
	plugin.SlotObservability,
	plugin.SlotCI,
	plugin.SlotDeploy,
}

var noneAllowedSlots = map[string]bool{
	plugin.SlotIdP:                true,
	plugin.SlotObservability:      true,
	plugin.SlotOperatorIdP:        true,
	plugin.SlotCustomerConsole:    true,
	plugin.SlotOperatorConsole:    true,
	plugin.SlotOperatorAuthorizer: true,
}

func parseOperatorMode(raw string) (disabled bool, err error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "enabled", "on", "true":
		return false, nil
	case "none", "off", "false":
		return true, nil
	default:
		return false, fmt.Errorf("--operator %q: want enabled or none", raw)
	}
}

func parseTenancyMode(raw string) (disabled bool, err error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "enabled", "on", "true":
		return false, nil
	case "none", "off", "false":
		return true, nil
	default:
		return false, fmt.Errorf("--tenancy %q: want enabled or none", raw)
	}
}

func isNoneOrDisabled(s string) bool {
	v := strings.ToLower(strings.TrimSpace(s))
	return v == "" || v == "none" || v == "disabled"
}

// parseServiceRef splits an optional ":alias" suffix from a non-URL/non-git
// service plugin reference and validates the alias as a valid service name (D-4).
func parseServiceRef(rawRef string) (ref, alias string, err error) {
	rawRef = strings.TrimSpace(rawRef)
	if strings.Contains(rawRef, "://") || registry.IsGitSource(rawRef) {
		return rawRef, "", nil
	}
	before, after, ok := strings.Cut(rawRef, ":")
	if !ok {
		return rawRef, "", nil
	}
	before = strings.TrimSpace(before)
	after = strings.TrimSpace(after)
	if before == "" || after == "" {
		return "", "", fmt.Errorf("invalid service reference %q: want <plugin> or <plugin>:<alias>", rawRef)
	}
	if !plat5cfg.IsValidServiceName(after) {
		return "", "", fmt.Errorf("invalid service alias %q in %q: must be lowercase letters, digits, and hyphens starting with a letter", after, rawRef)
	}
	return before, after, nil
}

// resolveSlots resolves all selected plugins in deterministic slotOrder,
// rejecting "none" on slots that cannot be disabled.
func resolveSlots(res *registry.Resolver, slots map[string][]string) (plugins []*plugin.Plugin, selectedRefs map[string][]string, err error) {
	selectedRefs = map[string][]string{}
	cleanup := func() {
		for _, p := range plugins {
			p.Close()
		}
	}

	orderedSlots := make([]string, 0, len(slots))
	seenSlot := map[string]bool{}
	for _, s := range slotOrder {
		if len(slots[s]) > 0 {
			orderedSlots = append(orderedSlots, s)
			seenSlot[s] = true
		}
	}
	var extra []string
	for s := range slots {
		if !seenSlot[s] && len(slots[s]) > 0 {
			extra = append(extra, s)
		}
	}
	sort.Strings(extra)
	orderedSlots = append(orderedSlots, extra...)

	for _, slot := range orderedSlots {
		for _, rawRef := range slots[slot] {
			rawRef = strings.TrimSpace(rawRef)
			if rawRef == "" {
				continue
			}
			if strings.EqualFold(rawRef, "none") || (slot == plugin.SlotOperatorAuthorizer && strings.EqualFold(rawRef, "disabled")) {
				if !noneAllowedSlots[slot] {
					cleanup()
					return nil, nil, fmt.Errorf("--%s %s: slot %q does not accept %q", slot, rawRef, slot, rawRef)
				}
				selectedRefs[slot] = append(selectedRefs[slot], "none")
				continue
			}

			ref, asName := rawRef, ""
			if slot == plugin.SlotService {
				var perr error
				ref, asName, perr = parseServiceRef(rawRef)
				if perr != nil {
					cleanup()
					return nil, nil, fmt.Errorf("--%s %s: %w", slot, rawRef, perr)
				}
			}

			p, rerr := res.Resolve(ref)
			if rerr != nil {
				cleanup()
				return nil, nil, fmt.Errorf("--%s %s: %w", slot, rawRef, rerr)
			}
			if !plugin.AllowsSlot(p.Manifest.Type, slot) {
				p.Close()
				cleanup()
				return nil, nil, fmt.Errorf("--%s %s: plugin type %s cannot fill slot %s", slot, rawRef, p.Manifest.Type, slot)
			}
			p.Slot = slot
			if asName != "" {
				p.ServiceName = asName
			}
			plugins = append(plugins, p)
			selectedRefs[slot] = append(selectedRefs[slot], rawRef)
		}
	}
	return plugins, selectedRefs, nil
}

func pluginDisablesLocalAuth(p *plugin.Plugin) bool {
	if p == nil {
		return false
	}
	if val, hasIdPConfig := p.Manifest.Fragments.Local["idp_config"]; hasIdPConfig && val != nil {
		return true
	}
	if mods, ok := p.Manifest.Fragments.Local["modules"].(map[string]any); ok {
		if v, ok := mods["auth"].(bool); ok && !v {
			return true
		}
	}
	return false
}
