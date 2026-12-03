package wizard

import (
	"errors"
	"path/filepath"
	"strings"

	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/plat5dev/cli/internal/config"
	"github.com/plat5dev/cli/internal/plugin"
)

type stepID int

const (
	stepProject stepID = iota
	stepMode
	stepAuth
	stepAuthZ
	stepServices
	stepOperator
	stepOperatorAuth
	stepOperatorAuthZ
	stepConsoles
	stepObservability
	stepCIDeploy
	stepConfirm
)

type choice struct {
	ID          string
	Label       string
	Description string
	Disabled    bool
	Tag         string // slot tag for combined steps (e.g. customer-console vs operator-console, ci vs deploy)
	Section     string // optional section header rendered above the first item of a new group
}

// Model is the Bubble Tea state machine for the interactive `plat5 init` wizard.
type Model struct {
	cat  *Catalog
	opts Options

	width  int
	height int

	step    stepID
	history []stepID

	dirInput textinput.Model
	dirErr   string

	choices   []choice
	cursor    int
	selected  map[string]bool
	filtering bool
	filterIn  textinput.Model

	dir             string
	customMode      bool
	example         string
	auth            string
	authz           string
	services        []string
	customerConsole string
	operatorConsole string
	operatorEnabled bool
	operatorAuth    string
	operatorAuthZ   string
	observability   string
	ciPacks         []string
	deployPacks     []string
	done            bool
	cancelled       bool
}

// ErrCancelled indicates the user exited the wizard cleanly with Esc/Cancel.
var ErrCancelled = errors.New("cancelled")

// Run launches the interactive Bubble Tea setup wizard and returns the user's selections.
func Run(cat *Catalog, opts Options) (Result, error) {
	m := NewModel(cat, opts)
	finalModel, err := tea.NewProgram(m, tea.WithAltScreen()).Run()
	if err != nil {
		return Result{}, err
	}
	fm := finalModel.(Model)
	if fm.cancelled {
		return Result{Cancelled: true}, ErrCancelled
	}
	return fm.Result(), nil
}

// NewModel creates an initialized wizard Model (exported for unit tests).
func NewModel(cat *Catalog, opts Options) Model {
	ti := textinput.New()
	ti.Placeholder = "my-app"
	ti.SetValue("my-app")
	ti.Focus()
	ti.CharLimit = 256

	fi := textinput.New()
	fi.Placeholder = "filter..."
	fi.CharLimit = 64

	firstID := func(typ, fallback string) string {
		for _, it := range cat.Items(typ) {
			if it.Compatible {
				return it.ID
			}
		}
		return fallback
	}
	defaultServices := []string(nil)
	if id := firstID(plugin.TypeService, ""); id != "" {
		defaultServices = []string{id}
	}

	m := Model{
		cat:             cat,
		opts:            opts,
		width:           100,
		height:          30,
		dirInput:        ti,
		filterIn:        fi,
		dir:             opts.Dir,
		auth:            firstID(plugin.TypeIdP, "none"),
		authz:           firstID(plugin.TypeAuthorizer, "plat5-rbac"),
		services:        defaultServices,
		customerConsole: firstID(plugin.TypeCustomerConsole, "none"),
		operatorConsole: firstID(plugin.TypeOperatorConsole, "none"),
		operatorEnabled: true,
		operatorAuth:    firstID(plugin.TypeIdP, "none"),
		operatorAuthZ:   "disabled",
		observability:   firstID(plugin.TypeObservability, "none"),
	}
	if strings.TrimSpace(opts.Dir) != "" {
		m.enterStep(stepMode, false)
	} else {
		m.enterStep(stepProject, false)
	}
	return m
}

func (m Model) Init() tea.Cmd { return textinput.Blink }

func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
		return m, nil

	case tea.KeyMsg:
		k := msg.String()
		if k == "ctrl+c" {
			m.cancelled = true
			return m, tea.Quit
		}

		// Step 1: project directory text input.
		if m.step == stepProject {
			switch k {
			case "esc":
				m.cancelled = true
				return m, tea.Quit
			case "enter":
				val := strings.TrimSpace(m.dirInput.Value())
				if val == "" {
					val = "my-app"
				}
				if m.opts.ProjectID == "" && deriveProjectIDFromPath(val) == "" {
					m.dirErr = "pick a directory name containing letters or digits"
					return m, nil
				}
				m.dirErr = ""
				m.dir = val
				m.enterStep(stepMode, true)
				return m, nil
			}
			var cmd tea.Cmd
			m.dirInput, cmd = m.dirInput.Update(msg)
			return m, cmd
		}

		// Active filter input mode: Esc clears filter, Enter keeps filter and returns to list.
		if m.filtering {
			switch k {
			case "esc":
				m.filtering = false
				m.filterIn.SetValue("")
				m.filterIn.Blur()
				m.cursor = 0
				return m, nil
			case "enter":
				m.filtering = false
				m.filterIn.Blur()
				m.cursor = 0
				return m, nil
			}
			var cmd tea.Cmd
			m.filterIn, cmd = m.filterIn.Update(msg)
			m.cursor = 0
			return m, cmd
		}

		// If a filter is applied while browsing the list, Esc clears the filter first.
		if k == "esc" && m.filterIn.Value() != "" {
			m.filterIn.SetValue("")
			m.cursor = 0
			return m, nil
		}

		// Global back navigation.
		if k == "esc" || k == "shift+tab" {
			if len(m.history) > 0 {
				prev := m.history[len(m.history)-1]
				m.history = m.history[:len(m.history)-1]
				m.enterStep(prev, false)
				return m, nil
			}
			m.cancelled = true
			return m, tea.Quit
		}

		// Confirm screen.
		if m.step == stepConfirm {
			if k == "enter" || k == "y" || k == "Y" {
				m.done = true
				return m, tea.Quit
			}
			return m, nil
		}

		visible := m.filteredChoices()
		switch k {
		case "/":
			if len(m.choices) > 3 {
				m.filtering = true
				m.filterIn.Focus()
				return m, textinput.Blink
			}
		case "up", "k":
			if m.cursor > 0 {
				m.cursor--
			}
		case "down", "j":
			if m.cursor < len(visible)-1 {
				m.cursor++
			}
		case " ":
			if m.isMultiStep() && m.cursor < len(visible) {
				m.toggleChoice(visible[m.cursor])
			}
		case "enter":
			return m.advance(visible)
		}
	}
	return m, nil
}

func (m *Model) toggleChoice(c choice) {
	if c.Disabled {
		return
	}
	if m.step == stepConsoles {
		// Enforce at most one customer console and one operator console so
		// toggling a second console of the same slot replaces the first rather
		// than silently dropping it on advance.
		if m.selected[c.ID] {
			delete(m.selected, c.ID)
			return
		}
		for _, other := range m.choices {
			if other.Tag == c.Tag {
				delete(m.selected, other.ID)
			}
		}
		m.selected[c.ID] = true
		return
	}
	m.selected[c.ID] = !m.selected[c.ID]
}

// deriveProjectIDFromPath resolves "." or relative paths to their real folder
// name before sanitizing as a project_id.
func deriveProjectIDFromPath(dir string) string {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return ""
	}
	if abs, err := filepath.Abs(dir); err == nil {
		return config.SanitizeProjectID(filepath.Base(abs))
	}
	return config.SanitizeProjectID(filepath.Base(dir))
}

// Result converts the final wizard state into a Result.
// When >1 starter services are selected, distinct aliases (tpl:alias) are
// derived automatically so multiple services never collide on services/service.yml.
func (m Model) Result() Result {
	dir := strings.TrimSpace(m.dir)
	if dir == "" {
		dir = "my-app"
	}
	if !m.customMode && m.example != "" {
		return Result{
			Dir:     dir,
			Example: m.example,
			Slots:   map[string][]string{},
		}
	}
	slots := map[string][]string{
		plugin.SlotIdP:        {m.auth},
		plugin.SlotAuthorizer: {m.authz},
	}
	if len(m.services) == 1 {
		slots[plugin.SlotService] = []string{m.services[0]}
	} else if len(m.services) > 1 {
		aliased := make([]string, 0, len(m.services))
		usedAlias := map[string]bool{}
		for _, ref := range m.services {
			if strings.Contains(ref, ":") {
				aliased = append(aliased, ref)
				continue
			}
			alias := deriveServiceAlias(ref)
			if usedAlias[alias] {
				for n := 2; ; n++ {
					cand := alias + "-" + string(rune('0'+n))
					if !usedAlias[cand] {
						alias = cand
						break
					}
				}
			}
			usedAlias[alias] = true
			aliased = append(aliased, ref+":"+alias)
		}
		slots[plugin.SlotService] = aliased
	}
	if m.customerConsole != "" && m.customerConsole != "none" {
		slots[plugin.SlotCustomerConsole] = []string{m.customerConsole}
	}
	noOp := !m.operatorEnabled
	if !noOp {
		if m.operatorConsole != "" && m.operatorConsole != "none" {
			slots[plugin.SlotOperatorConsole] = []string{m.operatorConsole}
		}
		if m.operatorAuth != "" && m.operatorAuth != "plat5-auth" {
			slots[plugin.SlotOperatorIdP] = []string{m.operatorAuth}
		}
		if m.operatorAuthZ != "" && m.operatorAuthZ != "disabled" {
			slots[plugin.SlotOperatorAuthorizer] = []string{m.operatorAuthZ}
		}
	}
	if m.observability != "" {
		slots[plugin.SlotObservability] = []string{m.observability}
	}
	if len(m.ciPacks) > 0 {
		slots[plugin.SlotCI] = append([]string(nil), m.ciPacks...)
	}
	if len(m.deployPacks) > 0 {
		slots[plugin.SlotDeploy] = append([]string(nil), m.deployPacks...)
	}
	return Result{
		Dir:        dir,
		Slots:      slots,
		NoOperator: noOp,
	}
}

func deriveServiceAlias(ref string) string {
	base := ref
	if _, after, ok := strings.Cut(base, "/"); ok {
		base = after
	}
	base = strings.TrimSuffix(base, "-service")
	base = config.SanitizeProjectID(base)
	if base == "" {
		return "service"
	}
	return base
}
