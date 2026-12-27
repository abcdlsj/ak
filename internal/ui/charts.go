package ui

import (
	"strings"

	tea "github.com/charmbracelet/bubbletea"
)

// Full-screen charts are opt-in. Editing and launching stay in the shell.
type charts struct {
	board *board
	app   *app
	usage bool
}

func (c *charts) Init() tea.Cmd { return c.board.Init() }
func (c *charts) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	a := c.app
	if k, ok := msg.(tea.KeyMsg); ok {
		switch k.String() {
		case "tab", "shift+tab", "1", "2":
			c.usage = k.String() == "2" || (k.String() != "1" && !c.usage)
			if c.usage {
				return c, a.show(pageUsage)
			}
			return c, nil
		case "q", "ctrl+c":
			return c, tea.Quit
		case "esc":
			if !c.usage || !a.pages[pageUsage].consumesEsc() {
				return c, tea.Quit
			}
		}
		if c.usage {
			return c, a.pages[pageUsage].update(a, k)
		}
	}
	switch msg.(type) {
	case usageLoadedMsg, usageRefinedMsg:
		_, cmd := a.Update(msg)
		return c, cmd
	case tea.WindowSizeMsg:
		a.Update(msg)
	}
	_, cmd := c.board.Update(msg)
	return c, cmd
}
func (c *charts) View() string {
	if !c.usage {
		return c.board.View()
	}
	a := c.app
	w, h := max(a.width-4, 20), max(a.height-5, 4)
	body := a.pages[pageUsage].(*usagePage).charts(a, w, h)
	lines := strings.Split(body, "\n")
	return appStyle.Render(titleStyle.Render("ak usage") + dimStyle.Render("  ·  1 Quota   2 Usage   tab switch") + "\n" + strings.Join(lines[:min(h, len(lines))], "\n") + "\n" + hints(w, "←/→ range", "enter focus", "esc back", "r refresh", "q quit"))
}
