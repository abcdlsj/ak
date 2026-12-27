package ui

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/abcdlsj/ak/internal/config"
	"github.com/abcdlsj/ak/internal/out"
	"github.com/abcdlsj/ak/internal/quota"
	"github.com/abcdlsj/ak/internal/secrets"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

// Launch, Connections and the board use the same balance readings.
type quotaStore struct {
	cards   []*card
	byKey   map[string]*card
	started bool
}

type quotaReadMsg struct {
	request *card
	key     string
	q       quota.Quota
}

// holderKey keeps an account and a provider of the same name apart.
func holderKey(account bool, name string) string {
	if account {
		return "account:" + name
	}
	return "provider:" + name
}

// keyOf is the holder a provider's balance belongs to.
func keyOf(p config.Provider, name string) string {
	if p.Account != "" {
		return holderKey(true, p.Account)
	}
	return holderKey(false, name)
}

// reset lists the holders again, keeping what was read of those still there.
func (s *quotaStore) reset(cfg *config.Config) {
	old := s.byKey
	s.cards, s.byKey = boardCards(cfg), map[string]*card{}
	for i, c := range s.cards {
		if o := old[c.key]; o != nil && reflect.DeepEqual(o.p, c.p) {
			o.sub = c.sub
			c = o
			s.cards[i] = c
		}
		s.byKey[c.key] = c
	}
}

// read asks every holder's balance, each on its own.
func (s *quotaStore) read(cfg *config.Config) tea.Cmd {
	s.reset(cfg)
	s.started = true
	var cmds []tea.Cmd
	for _, c := range s.cards {
		if c.reading {
			continue
		}
		c.reading = true
		cmds = append(cmds, readCard(c))
	}
	return tea.Batch(cmds...)
}

func (s *quotaStore) refresh(cfg *config.Config, key string) tea.Cmd {
	s.reset(cfg)
	s.started = true
	c, ok := s.byKey[key]
	if !ok || c.reading {
		return nil
	}
	c.reading = true
	return readCard(c)
}

// readCard reads one card's balance.
func readCard(c *card) tea.Cmd {
	p, title, key := c.p, c.title, c.key
	return func() tea.Msg {
		k, err := secrets.Default().Resolve(p)
		if err != nil {
			return quotaReadMsg{c, key, quota.Quota{Error: "cannot resolve key · check credential source"}}
		}
		return quotaReadMsg{c, key, quota.Query(context.Background(), title, p, k)}
	}
}

// shown is the cards the board draws: an ak service, once read, as a card
// for each of its accounts, in its place.
func (s *quotaStore) shown() []*card {
	var out []*card
	for _, c := range s.cards {
		if !c.read || len(c.q.Accounts) == 0 {
			out = append(out, c)
			continue
		}
		for _, q := range c.q.Accounts {
			out = append(out, &card{key: c.key + "/" + q.Provider, title: q.Provider, sub: c.title + " · " + dash(q.Source),
				p: c.p, hue: hueOf(q.Provider), q: q, read: true, readAt: c.readAt, reading: c.reading})
		}
	}
	return out
}

// got records a reading.
func (s *quotaStore) got(m quotaReadMsg) {
	if c, ok := s.byKey[m.key]; ok && (m.request == nil || m.request == c) {
		c.q, c.read, c.reading, c.readAt = m.q, true, false, time.Now()
	}
}

// shortReset is when a window resets, at most 7 cells: 2h 14m, or the date
// when that is days away.
func shortReset(t *time.Time) string {
	if t == nil {
		return ""
	}
	if d := time.Until(*t); d < 48*time.Hour {
		return short(max(d, 0))
	}
	return t.Local().Format("01-02")
}

// planBars is a reading as one line per window, a bar of ticks between the
// name and the share left, then a balance line: the detail panel's compact
// form of a card.
func planBars(q quota.Quota, width int) string {
	nameW := len("balance")
	for _, w := range q.Windows {
		nameW = max(nameW, lipgloss.Width(w.Name))
	}
	// name, bar, share and reset, each a space apart; a reset takes up to 9.
	barW := max(width-nameW-4-9-3, 6)
	var b strings.Builder
	for _, w := range q.Windows {
		left := w.Left()
		on := lipgloss.NewStyle().Foreground(usedColor(w.Used, accentColor))
		pct := on.Render(fmt.Sprintf("%3d%%", int(math.Round(left))))
		line := labelStyle.Render(pad(w.Name, nameW)) + " " + ticks(left/100, barW, on, lipgloss.NewStyle().Foreground(lineColor)) + " " + pct
		if r := shortReset(w.Resets); r != "" {
			line += dimStyle.Render(" ↻ " + r)
		}
		b.WriteString(line + "\n")
	}
	if q.Balance != nil {
		b.WriteString(labelStyle.Render(pad("balance", nameW)) + " " + money(*q.Balance) + " " + dimStyle.Render(q.Currency) + "\n")
	}
	return b.String()
}

func quotaTarget(p config.Provider) string {
	src, target := quota.Target(p)
	if src == "off" {
		return dimStyle.Render("Quota off")
	}
	if src == "" {
		return dimStyle.Render("No quota source")
	}
	return dimStyle.Render("Quota  "+src+"  ") + target
}

func quotaError(c *card) string {
	if c.p.QuotaIssue != "" {
		return c.p.QuotaIssue
	}
	return out.Reason(ansi.Strip(c.q.Error))
}

func singleLine(s string) string { return strings.Join(strings.Fields(ansi.Strip(s)), " ") }

// InlineQuota formats terminal CLI output with the launcher's one-line readings.
func InlineQuota(results []quota.Quota, width int) string {
	width = max(1, width-1)
	nw := len("Connection") + 2
	var entries []quota.Quota
	for _, q := range results {
		if len(q.Accounts) > 0 {
			entries = append(entries, q.Accounts...)
		} else {
			entries = append(entries, q)
		}
	}
	for _, q := range entries {
		nw = max(nw, lipgloss.Width(singleLine(q.Provider))+2)
	}
	nw = min(nw, max(8, width/3))
	var lines []string
	lines = append(lines, truncate(headStyle.Render(pad(truncate("Connection", nw-1), nw)+"Quota left / reset"), width))
	for _, q := range entries {
		style, text := quotaLine(&card{q: q, read: true}, "", width-nw)
		lines = append(lines, truncate(pad(truncate(singleLine(q.Provider), nw-1), nw)+style.Render(text), width))
	}
	return strings.Join(lines, "\n")
}

// quotaLine fits a holder in one row. Keep percentages before reset times,
// and show the tightest window first when space is scarce.
func quotaLine(c *card, spin string, w int) (lipgloss.Style, string) {
	if c == nil || c.p.Quota == "off" && c.p.QuotaCmd == "" {
		return dimStyle, "—"
	}
	if !c.read {
		if c.reading {
			return dimStyle, spin + " reading"
		}
		return dimStyle, "—"
	}
	q := c.q
	if q.NoSource || len(q.Windows) == 0 && q.Error == "" && q.Balance == nil && q.Detail == "" && len(q.Accounts) == 0 {
		return dimStyle, "no source"
	}
	if q.Error != "" {
		if c.p.QuotaIssue != "" && w < 60 {
			return warnStyle, "Set quota key"
		}
		return errStyle, quotaError(c)
	}
	var parts []string
	used := 0.0
	windows := slices.Clone(q.Windows)
	slices.SortStableFunc(windows, func(a, b quota.Window) int { return cmp.Compare(b.Used, a.Used) })
	for _, win := range windows {
		used = max(used, win.Used)
		s := fmt.Sprintf("%s %.0f%%", singleLine(win.Name), win.Left())
		if win.Resets != nil && w >= len(windows)*19 {
			s += " ↻" + strings.ReplaceAll(shortReset(win.Resets), " ", "")
		}
		parts = append(parts, s)
	}
	if q.Balance != nil {
		parts = append(parts, strings.TrimSpace(singleLine(q.Currency)+" "+money(*q.Balance)))
	}
	for _, child := range q.Accounts {
		st, s := quotaLine(&card{q: child, read: true}, spin, w)
		parts = append(parts, strings.TrimPrefix(child.Provider, c.title+"/")+" "+st.Render(s))
	}
	if len(parts) == 0 {
		return dimStyle, dash(singleLine(q.Detail))
	}
	if c.reading {
		parts = append(parts, spin)
	}
	return lipgloss.NewStyle().Foreground(usedColor(used, okColor)), strings.Join(parts, "   ")
}
