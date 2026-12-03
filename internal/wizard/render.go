package wizard

import (
	"fmt"
	"strings"

	"github.com/charmbracelet/lipgloss"
)

var (
	styleTitle   = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("212"))
	styleHeading = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("63"))
	styleDim     = lipgloss.NewStyle().Foreground(lipgloss.Color("241"))
	styleCheck   = lipgloss.NewStyle().Foreground(lipgloss.Color("42"))
	styleActive  = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("86"))
	styleErr     = lipgloss.NewStyle().Foreground(lipgloss.Color("196"))
	styleBox     = lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(lipgloss.Color("238")).Padding(0, 1)
)

func (m Model) effectiveProjectID() string {
	if strings.TrimSpace(m.opts.ProjectID) != "" {
		return strings.TrimSpace(m.opts.ProjectID)
	}
	dir := m.dir
	if dir == "" {
		dir = strings.TrimSpace(m.dirInput.Value())
	}
	return deriveProjectIDFromPath(dir)
}

func (m Model) View() string {
	projName := m.effectiveProjectID()
	if projName == "" {
		projName = "new project"
	}
	header := styleTitle.Render("plat5 init") + styleDim.Render(" · "+projName)

	mainPane := m.renderMain()
	footer := styleDim.Render(m.footerHelp())

	if m.width >= 90 {
		leftW := m.width - 36
		if leftW < 48 {
			leftW = 48
		}
		left := lipgloss.NewStyle().Width(leftW).Render(mainPane)
		right := styleBox.Width(32).Render(m.renderSummary())
		body := lipgloss.JoinHorizontal(lipgloss.Top, left, "  ", right)
		return "\n" + header + "\n\n" + body + "\n\n" + footer + "\n"
	}
	return "\n" + header + "\n\n" + mainPane + "\n\n" + footer + "\n"
}

func (m Model) renderMain() string {
	var b strings.Builder
	b.WriteString(m.renderStepRail())
	b.WriteString("\n\n")
	b.WriteString(styleHeading.Render(m.stepTitle()))
	b.WriteString("\n")

	if m.step == stepProject {
		b.WriteString("\n" + m.dirInput.View() + "\n")
		if m.dirErr != "" {
			b.WriteString(styleErr.Render(m.dirErr) + "\n")
		}
		return b.String()
	}

	if m.step == stepConfirm {
		b.WriteString("\n" + m.renderSummary() + "\n\n")
		b.WriteString(styleActive.Render("Press Enter to create this project") + styleDim.Render(" (or Esc to go back)"))
		return b.String()
	}

	if m.filtering || m.filterIn.Value() != "" {
		b.WriteString(styleDim.Render("/ ") + m.filterIn.View() + "\n")
	}
	b.WriteString("\n")
	visible := m.filteredChoices()
	if len(visible) == 0 {
		b.WriteString(styleDim.Render("  (no matching plugins)"))
		return b.String()
	}

	// Viewport scrolling so tall plugin lists stay within terminal height.
	maxRows := m.height - 12
	if maxRows < 5 {
		maxRows = 5
	}
	start, end := 0, len(visible)
	if len(visible) > maxRows {
		start = m.cursor - maxRows/2
		if start < 0 {
			start = 0
		}
		end = start + maxRows
		if end > len(visible) {
			end = len(visible)
			start = end - maxRows
		}
	}
	if start > 0 {
		b.WriteString(styleDim.Render(fmt.Sprintf("  ↑ %d more\n", start)))
	}
	lastSection := ""
	for i := start; i < end; i++ {
		c := visible[i]
		if c.Section != "" && c.Section != lastSection {
			if i > start {
				b.WriteByte('\n')
			}
			b.WriteString(styleDim.Render("  ── "+c.Section+" ──") + "\n")
			lastSection = c.Section
		}
		cursor := "  "
		if i == m.cursor {
			cursor = styleActive.Render("▸ ")
		}
		box := ""
		if m.isMultiStep() {
			if m.selected[c.ID] {
				box = styleCheck.Render("[✓] ")
			} else {
				box = styleDim.Render("[ ] ")
			}
		}
		label := fmt.Sprintf("%-24s", c.Label)
		if i == m.cursor {
			label = styleActive.Render(label)
		} else if c.Disabled {
			label = styleDim.Render(label)
		}
		b.WriteString(fmt.Sprintf("%s%s%s %s\n", cursor, box, label, styleDim.Render(c.Description)))
	}
	if end < len(visible) {
		b.WriteString(styleDim.Render(fmt.Sprintf("  ↓ %d more\n", len(visible)-end)))
	}
	return b.String()
}

func (m Model) renderStepRail() string {
	type railStep struct {
		id    stepID
		label string
	}
	steps := []railStep{{stepMode, "Mode"}}
	if m.opts.Dir == "" {
		steps = append([]railStep{{stepProject, "Project"}}, steps...)
	}
	if m.customMode || m.step > stepMode && m.example == "" {
		steps = append(steps,
			railStep{stepAuth, "Auth"},
			railStep{stepAuthZ, "AuthZ"},
			railStep{stepServices, "Services"},
			railStep{stepOperator, "Operator"},
			railStep{stepConsoles, "Consoles"},
			railStep{stepObservability, "Obs"},
			railStep{stepCIDeploy, "CI"},
		)
	}
	steps = append(steps, railStep{stepConfirm, "Confirm"})

	parts := make([]string, 0, len(steps))
	for _, s := range steps {
		switch {
		case s.id == m.step || (s.id == stepOperator && (m.step == stepOperatorAuth || m.step == stepOperatorAuthZ)):
			parts = append(parts, styleActive.Render("● "+s.label))
		case s.id < m.step:
			parts = append(parts, styleCheck.Render("✓ "+s.label))
		default:
			parts = append(parts, styleDim.Render("○ "+s.label))
		}
	}
	return strings.Join(parts, styleDim.Render(" · "))
}

func (m Model) renderSummary() string {
	var b strings.Builder
	b.WriteString(styleHeading.Render("Stack preview") + "\n")
	b.WriteString(styleDim.Render(strings.Repeat("─", 28)) + "\n")
	// Pad BEFORE styling so ANSI escape codes do not skew column alignment.
	row := func(k, v string) {
		fmt.Fprintf(&b, "%s %s\n", styleDim.Render(fmt.Sprintf("%-11s", k)), v)
	}
	row("Project", m.effectiveProjectID())

	// Preview highlighted example directly on stepMode as well as on stepConfirm.
	previewExample := m.example
	if m.step == stepMode {
		visible := m.filteredChoices()
		if m.cursor >= 0 && m.cursor < len(visible) && visible[m.cursor].ID != "new" {
			previewExample = visible[m.cursor].ID
		} else {
			previewExample = ""
		}
	}
	if !m.customMode && previewExample != "" {
		row("Example", previewExample)
		return b.String()
	}

	row("Auth", m.auth)
	row("AuthZ", m.authz)
	if len(m.services) == 0 {
		row("Services", "none")
	} else {
		row("Services", strings.Join(m.services, ", "))
	}
	var consoles []string
	if m.customerConsole != "" && m.customerConsole != "none" {
		consoles = append(consoles, "customer")
	}
	if m.operatorEnabled && m.operatorConsole != "" && m.operatorConsole != "none" {
		consoles = append(consoles, "operator")
	}
	if len(consoles) == 0 {
		row("Consoles", "none")
	} else {
		row("Consoles", strings.Join(consoles, ", "))
	}
	if !m.operatorEnabled {
		row("Operator", "none")
	} else {
		op := m.operatorAuth
		if m.operatorAuthZ != "" && m.operatorAuthZ != "disabled" {
			op += " + " + m.operatorAuthZ
		}
		row("Operator", op)
	}
	row("Obs", m.observability)
	var ciDep []string
	ciDep = append(ciDep, m.ciPacks...)
	ciDep = append(ciDep, m.deployPacks...)
	if len(ciDep) == 0 {
		row("CI/Deploy", "none")
	} else {
		row("CI/Deploy", strings.Join(ciDep, ", "))
	}
	return b.String()
}

func (m Model) stepTitle() string {
	switch m.step {
	case stepProject:
		return "Project directory"
	case stepMode:
		return "Start a new project or copy a standalone example"
	case stepAuth:
		return "Customer authentication (IdP)"
	case stepAuthZ:
		return "Customer authorization (RBAC / AuthZEN 1.0)"
	case stepServices:
		return "Application services (space toggles, 0 or more)"
	case stepConsoles:
		return "Web consoles (space toggles)"
	case stepOperator:
		return "Operator plane"
	case stepOperatorAuth:
		return "Operator plane authentication (IdP)"
	case stepOperatorAuthZ:
		return "Operator plane authorization (AuthZEN 1.0)"
	case stepObservability:
		return "Observability (OpenTelemetry)"
	case stepCIDeploy:
		return "CI workflows & deployment overlays (space toggles)"
	case stepConfirm:
		return "Review your stack"
	default:
		return ""
	}
}

func (m Model) footerHelp() string {
	switch {
	case m.step == stepProject:
		return "enter continue · esc cancel"
	case m.step == stepConfirm:
		return "enter create project · esc back · ctrl+c cancel"
	case m.isMultiStep():
		return "↑/↓ move · space toggle · / filter · enter continue · esc back"
	default:
		return "↑/↓ move · / filter · enter select · esc back"
	}
}
