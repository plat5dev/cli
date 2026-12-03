package wizard

import (
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/plat5dev/cli/internal/plugin"
)

func (m *Model) enterStep(next stepID, pushHistory bool) {
	if pushHistory {
		m.history = append(m.history, m.step)
	}
	m.step = next
	m.cursor = 0
	m.filtering = false
	m.filterIn.SetValue("")
	m.filterIn.Blur()
	m.selected = map[string]bool{}
	m.choices = m.choicesFor(next)

	switch next {
	case stepProject:
		if m.dir != "" {
			m.dirInput.SetValue(m.dir)
		}
		m.dirInput.Focus()
	case stepMode:
		m.dirInput.Blur()
		if m.customMode {
			m.selectCursor("new")
		} else if m.example != "" {
			m.selectCursor(m.example)
		}
	case stepAuth:
		m.selectCursor(m.auth)
	case stepAuthZ:
		m.selectCursor(m.authz)
	case stepServices:
		for _, s := range m.services {
			m.selected[s] = true
		}
	case stepConsoles:
		if m.customerConsole != "" && m.customerConsole != "none" {
			m.selected[m.customerConsole] = true
		}
		if m.operatorEnabled && m.operatorConsole != "" && m.operatorConsole != "none" {
			m.selected[m.operatorConsole] = true
		}
	case stepOperator:
		if m.operatorEnabled {
			m.selectCursor("enabled")
		} else {
			m.selectCursor("none")
		}
	case stepOperatorAuth:
		m.selectCursor(m.operatorAuth)
	case stepOperatorAuthZ:
		m.selectCursor(m.operatorAuthZ)
	case stepObservability:
		m.selectCursor(m.observability)
	case stepCIDeploy:
		for _, c := range m.ciPacks {
			m.selected[c] = true
		}
		for _, d := range m.deployPacks {
			m.selected[d] = true
		}
	}
}

func (m *Model) selectCursor(id string) {
	for i, c := range m.choices {
		if c.ID == id {
			m.cursor = i
			return
		}
	}
}

func (m Model) isMultiStep() bool {
	return m.step == stepServices || m.step == stepConsoles || m.step == stepCIDeploy
}

func (m Model) choicesFor(s stepID) []choice {
	fromCat := func(typ, section string) []choice {
		var out []choice
		for _, it := range m.cat.Items(typ) {
			desc := it.Description
			if !it.Compatible {
				desc += " (requires newer CLI)"
			}
			out = append(out, choice{
				ID:          it.ID,
				Label:       it.ID,
				Description: desc,
				Disabled:    !it.Compatible,
				Tag:         typ,
				Section:     section,
			})
		}
		return out
	}

	switch s {
	case stepMode:
		out := []choice{{
			ID:          "new",
			Label:       "New project",
			Description: "Choose integrations (IdP, Authorizer, Observability, CI) and starter templates",
			Section:     "Custom stack",
		}}
		out = append(out, fromCat(plugin.TypeExample, "Standalone examples")...)
		return out
	case stepAuth:
		out := fromCat(plugin.TypeIdP, "")
		out = append(out, choice{ID: "none", Label: "none", Description: "No local Auth (configure idp_config: in plat5.local.yml yourself)"})
		return out
	case stepAuthZ:
		out := fromCat(plugin.TypeAuthorizer, "")
		if len(out) == 0 {
			// Guard against 0-authorizer deadlock when using a minimal custom registry.
			out = append(out, choice{ID: "none", Label: "plat5-rbac (built-in)", Description: "Built-in Plat5 hierarchical RBAC"})
		}
		return out
	case stepServices:
		return fromCat(plugin.TypeService, "")
	case stepConsoles:
		out := fromCat(plugin.TypeCustomerConsole, "Customer console (pick at most one)")
		if m.operatorEnabled {
			out = append(out, fromCat(plugin.TypeOperatorConsole, "Operator console (pick at most one)")...)
		}
		return out
	case stepOperator:
		return []choice{
			{ID: "enabled", Label: "enabled", Description: "Run the operator gateway, audit log, and optional operator console"},
			{ID: "none", Label: "none", Description: "Disable the operator plane (--operator none)"},
		}
	case stepOperatorAuth:
		out := fromCat(plugin.TypeIdP, "")
		out = append(out, choice{ID: "none", Label: "none", Description: "No local operator Auth (configure operator_idp_config: yourself)"})
		return out
	case stepOperatorAuthZ:
		out := []choice{{ID: "disabled", Label: "disabled", Description: "Allow all authenticated operators in local dev"}}
		for _, it := range m.cat.Items(plugin.TypeAuthorizer) {
			builtIn := false
			for _, tag := range it.Tags {
				if tag == "built-in" {
					builtIn = true
					break
				}
			}
			if builtIn {
				continue
			}
			desc := it.Description
			if !it.Compatible {
				desc += " (requires newer CLI)"
			}
			out = append(out, choice{
				ID:          it.ID,
				Label:       it.ID,
				Description: desc,
				Disabled:    !it.Compatible,
				Tag:         plugin.TypeAuthorizer,
			})
		}
		return out
	case stepObservability:
		out := fromCat(plugin.TypeObservability, "")
		out = append(out, choice{ID: "none", Label: "none", Description: "Disable observability"})
		return out
	case stepCIDeploy:
		out := fromCat(plugin.TypeCI, "CI workflows")
		out = append(out, fromCat(plugin.TypeDeploy, "Deployment overlays")...)
		return out
	default:
		return nil
	}
}

func (m Model) filteredChoices() []choice {
	q := strings.ToLower(strings.TrimSpace(m.filterIn.Value()))
	if q == "" {
		return m.choices
	}
	var out []choice
	for _, c := range m.choices {
		if strings.Contains(strings.ToLower(c.Label), q) || strings.Contains(strings.ToLower(c.Description), q) {
			out = append(out, c)
		}
	}
	return out
}

func (m Model) advance(visible []choice) (tea.Model, tea.Cmd) {
	if !m.isMultiStep() {
		if len(visible) == 0 || m.cursor >= len(visible) || visible[m.cursor].Disabled {
			return m, nil
		}
		picked := visible[m.cursor].ID
		switch m.step {
		case stepMode:
			if picked == "new" {
				m.customMode = true
				m.example = ""
				m.enterStep(stepAuth, true)
			} else {
				m.customMode = false
				m.example = picked
				m.enterStep(stepConfirm, true)
			}
		case stepAuth:
			m.auth = picked
			m.enterStep(stepAuthZ, true)
		case stepAuthZ:
			m.authz = picked
			m.enterStep(stepServices, true)
		case stepOperator:
			m.operatorEnabled = picked == "enabled"
			if !m.operatorEnabled {
				m.operatorConsole = "none"
				m.operatorAuthZ = "disabled"
				m.enterStep(stepConsoles, true)
			} else {
				if m.operatorConsole == "" || m.operatorConsole == "none" {
					for _, it := range m.cat.Items(plugin.TypeOperatorConsole) {
						if it.Compatible {
							m.operatorConsole = it.ID
							break
						}
					}
				}
				m.enterStep(stepOperatorAuth, true)
			}
		case stepOperatorAuth:
			m.operatorAuth = picked
			m.enterStep(stepOperatorAuthZ, true)
		case stepOperatorAuthZ:
			m.operatorAuthZ = picked
			m.enterStep(stepConsoles, true)
		case stepObservability:
			m.observability = picked
			m.enterStep(stepCIDeploy, true)
		}
		return m, nil
	}

	switch m.step {
	case stepServices:
		m.services = m.selectedOrdered(m.choices, "")
		m.enterStep(stepOperator, true)
	case stepConsoles:
		cust := m.selectedOrdered(m.choices, plugin.TypeCustomerConsole)
		if len(cust) > 0 {
			m.customerConsole = cust[0]
		} else {
			m.customerConsole = "none"
		}
		if m.operatorEnabled {
			op := m.selectedOrdered(m.choices, plugin.TypeOperatorConsole)
			if len(op) > 0 {
				m.operatorConsole = op[0]
			} else {
				m.operatorConsole = "none"
			}
		} else {
			m.operatorConsole = "none"
		}
		m.enterStep(stepObservability, true)
	case stepCIDeploy:
		m.ciPacks = m.selectedOrdered(m.choices, plugin.TypeCI)
		m.deployPacks = m.selectedOrdered(m.choices, plugin.TypeDeploy)
		m.enterStep(stepConfirm, true)
	}
	return m, nil
}

func (m Model) selectedOrdered(all []choice, wantTag string) []string {
	var out []string
	for _, c := range all {
		if wantTag != "" && c.Tag != wantTag {
			continue
		}
		if m.selected[c.ID] {
			out = append(out, c.ID)
		}
	}
	return out
}
