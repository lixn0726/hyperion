package tui

import (
	"fmt"
	"strings"

	"hyperion/tui/internal/termui"
)

const selectorMaxVisible = 8

// SelectorItem describes one selectable entry in an InlineSelector.
type SelectorItem struct {
	ID         string
	Label      string
	Detail     string
	Badge      string
	SearchText string
	Current    bool
}

// InlineSelector is a bordered inline picker swapped into the editor slot
// for /model, /thinking, /resume, /skills, and /mcp.
type InlineSelector struct {
	Title       string
	Items       []SelectorItem
	Filterable  bool
	EmptyText   string
	OnSelect    func(SelectorItem)
	OnCancel    func()
	filterRunes []rune
	filtered    []int // indices into Items
	selected    int
	scroll      int
}

// NewInlineSelector constructs an InlineSelector with optional initial query pre-fill.
func NewInlineSelector(title string, items []SelectorItem, filterable bool, initialQuery string, onSelect func(SelectorItem), onCancel func()) *InlineSelector {
	s := &InlineSelector{
		Title:       title,
		Items:       items,
		Filterable:  filterable,
		EmptyText:   "No matching items",
		OnSelect:    onSelect,
		OnCancel:    onCancel,
		filterRunes: []rune(initialQuery),
	}
	s.rebuildFilter()
	// Pre-select the item marked Current when visible in initial filtered list.
	for i, origIdx := range s.filtered {
		if s.Items[origIdx].Current {
			s.selected = i
			break
		}
	}
	return s
}

// SelectorAction indicates the outcome of feeding a key event into InlineSelector.
type SelectorAction int

const (
	SelectorContinue SelectorAction = iota
	SelectorSelected
	SelectorCanceled
)

// HandleKey processes navigation, filtering, selection, and cancellation keys.
func (s *InlineSelector) HandleKey(ev termui.KeyEvent) (SelectorAction, SelectorItem) {
	switch ev.Kind {
	case termui.KeyEscape:
		if s.OnCancel != nil {
			s.OnCancel()
		}
		return SelectorCanceled, SelectorItem{}

	case termui.KeyUp:
		s.moveSelection(-1)
		return SelectorContinue, SelectorItem{}

	case termui.KeyDown:
		s.moveSelection(1)
		return SelectorContinue, SelectorItem{}

	case termui.KeyPageUp:
		s.moveSelection(-selectorMaxVisible)
		return SelectorContinue, SelectorItem{}

	case termui.KeyPageDown:
		s.moveSelection(selectorMaxVisible)
		return SelectorContinue, SelectorItem{}

	case termui.KeyEnter:
		if len(s.filtered) == 0 {
			return SelectorContinue, SelectorItem{}
		}
		item := s.Items[s.filtered[s.selected]]
		if s.OnSelect != nil {
			s.OnSelect(item)
		}
		return SelectorSelected, item

	case termui.KeyBackspace:
		if s.Filterable && len(s.filterRunes) > 0 {
			s.filterRunes = s.filterRunes[:len(s.filterRunes)-1]
			s.rebuildFilter()
		}
		return SelectorContinue, SelectorItem{}

	case termui.KeyPaste:
		if s.Filterable && ev.Text != "" {
			clean := singleLineSummary(ev.Text)
			s.filterRunes = append(s.filterRunes, []rune(clean)...)
			s.rebuildFilter()
		}
		return SelectorContinue, SelectorItem{}

	case termui.KeyRune:
		if ev.Mod.Ctrl {
			switch strings.ToLower(string(ev.Rune)) {
			case "c":
				if s.OnCancel != nil {
					s.OnCancel()
				}
				return SelectorCanceled, SelectorItem{}
			case "u":
				if s.Filterable && len(s.filterRunes) > 0 {
					s.filterRunes = nil
					s.rebuildFilter()
				}
				return SelectorContinue, SelectorItem{}
			case "p":
				s.moveSelection(-1)
				return SelectorContinue, SelectorItem{}
			case "n":
				s.moveSelection(1)
				return SelectorContinue, SelectorItem{}
			}
			return SelectorContinue, SelectorItem{}
		}
		if !s.Filterable {
			switch ev.Rune {
			case 'k':
				s.moveSelection(-1)
				return SelectorContinue, SelectorItem{}
			case 'j':
				s.moveSelection(1)
				return SelectorContinue, SelectorItem{}
			}
			return SelectorContinue, SelectorItem{}
		}
		if ev.Rune >= 0x20 {
			s.filterRunes = append(s.filterRunes, ev.Rune)
			s.rebuildFilter()
		}
	}
	return SelectorContinue, SelectorItem{}
}

func (s *InlineSelector) moveSelection(delta int) {
	n := len(s.filtered)
	if n == 0 {
		s.selected = 0
		s.scroll = 0
		return
	}
	s.selected += delta
	if s.selected < 0 {
		if delta == -1 {
			s.selected = n - 1
		} else {
			s.selected = 0
		}
	} else if s.selected >= n {
		if delta == 1 {
			s.selected = 0
		} else {
			s.selected = n - 1
		}
	}
}

func (s *InlineSelector) rebuildFilter() {
	query := strings.ToLower(strings.TrimSpace(string(s.filterRunes)))
	s.filtered = s.filtered[:0]
	for i, item := range s.Items {
		if query == "" || selectorItemMatches(item, query) {
			s.filtered = append(s.filtered, i)
		}
	}
	if s.selected >= len(s.filtered) {
		s.selected = max(0, len(s.filtered)-1)
	}
	s.scroll = 0
}

func selectorItemMatches(item SelectorItem, query string) bool {
	haystack := strings.ToLower(item.ID + " " + item.Label + " " + item.Detail + " " + item.SearchText)
	for _, token := range strings.Fields(query) {
		if !strings.Contains(haystack, token) {
			return false
		}
	}
	return true
}

// Render renders the selector card and returns relative cursor coordinates.
func (s *InlineSelector) Render(width int, theme termui.Theme) (lines []string, cursorRow, cursorCol int, cursorVisible bool) {
	width = max(1, width)
	lines = append(lines, renderRule(width, theme.Accent, s.Title, theme.Accent+theme.Bold, theme.Reset))

	if s.Filterable {
		filterLabel := "  Filter: "
		queryStr := string(s.filterRunes)
		if queryStr == "" {
			line := filterLabel + theme.Muted + "type to filter..." + theme.Reset
			lines = append(lines, termui.TruncateToWidth(line, width, "…"))
		} else {
			line := filterLabel + queryStr
			lines = append(lines, termui.TruncateToWidth(line, width, "…"))
		}
		cursorRow = len(lines) - 1
		cursorCol = min(width-1, termui.VisibleWidth(filterLabel+queryStr))
		cursorVisible = true
	}

	total := len(s.filtered)
	if total == 0 {
		lines = append(lines, termui.TruncateToWidth("  "+theme.Muted+s.EmptyText+theme.Reset, width, "…"))
	} else {
		visible := min(total, selectorMaxVisible)
		if s.selected < s.scroll {
			s.scroll = s.selected
		}
		if s.selected >= s.scroll+visible {
			s.scroll = s.selected - visible + 1
		}
		if maxScroll := max(0, total-visible); s.scroll > maxScroll {
			s.scroll = maxScroll
		}

		if s.scroll > 0 {
			lines = append(lines, termui.TruncateToWidth(fmt.Sprintf("  %s↑ %d more%s", theme.Muted, s.scroll, theme.Reset), width, "…"))
		}

		for i := s.scroll; i < s.scroll+visible; i++ {
			item := s.Items[s.filtered[i]]
			lines = append(lines, renderSelectorRow(item, i == s.selected, width, theme))
		}

		if remaining := total - (s.scroll + visible); remaining > 0 {
			lines = append(lines, termui.TruncateToWidth(fmt.Sprintf("  %s↓ %d more%s", theme.Muted, remaining, theme.Reset), width, "…"))
		}
	}

	hint := "  " + theme.Muted + "↑/↓ navigate · enter select · esc cancel" + theme.Reset
	if !s.Filterable {
		hint = "  " + theme.Muted + "↑/↓ or j/k navigate · enter select · esc cancel" + theme.Reset
	}
	lines = append(lines, termui.TruncateToWidth(hint, width, "…"))
	lines = append(lines, renderRule(width, theme.Accent, "", "", theme.Reset))
	return lines, cursorRow, cursorCol, cursorVisible
}

func renderSelectorRow(item SelectorItem, selected bool, width int, theme termui.Theme) string {
	var b strings.Builder
	if selected {
		b.WriteString("  ")
		b.WriteString(theme.Accent)
		b.WriteString(theme.Bold)
		b.WriteString("→ ")
		b.WriteString(item.Label)
		b.WriteString(theme.Reset)
	} else {
		b.WriteString("    ")
		b.WriteString(item.Label)
	}
	if item.Badge != "" {
		b.WriteByte(' ')
		b.WriteString(theme.Success)
		b.WriteString(item.Badge)
		b.WriteString(theme.Reset)
	} else if item.Current {
		b.WriteByte(' ')
		b.WriteString(theme.Success)
		b.WriteString("(current)")
		b.WriteString(theme.Reset)
	}
	if item.Detail != "" {
		b.WriteString("  ")
		b.WriteString(theme.Dim)
		b.WriteString(item.Detail)
		b.WriteString(theme.Reset)
	}
	return termui.TruncateToWidth(b.String(), width, "…")
}
