package termui

import (
	"os"
	"strings"
)

// Theme defines ANSI style prefixes for the Pi-inspired dark TUI grammar.
// TrueColor is enabled on modern terminals (Ghostty, iTerm2, WezTerm, Kitty)
// with an automatic ANSI-256 fallback for Apple Terminal.app.
type Theme struct {
	TrueColor bool
	// ANSI style prefix strings (empty when disabled)
	Reset         string
	Bold          string
	Italic        string
	Dim           string
	Muted         string
	Accent        string
	Success       string
	Warning       string
	Error         string
	CodeInline    string
	CodeBlockFg   string
	UserBg        string
	ToolPendingBg string
	ToolSuccessBg string
	ToolErrorBg   string
	Heading       string
}

// DetectTheme selects a TrueColor or ANSI-256 Theme from terminal environment variables.
func DetectTheme() Theme {
	return detectThemeFromEnv(os.Getenv("TERM_PROGRAM"), os.Getenv("COLORTERM"))
}

func detectThemeFromEnv(termProgram, colorTerm string) Theme {
	ct := strings.ToLower(colorTerm)
	trueColor := termProgram != "Apple_Terminal" &&
		(strings.Contains(ct, "truecolor") || strings.Contains(ct, "24bit"))
	if trueColor {
		return trueColorTheme()
	}
	return ansi256Theme()
}

func trueColorTheme() Theme {
	return Theme{
		TrueColor:     true,
		Reset:         "\x1b[0m",
		Bold:          "\x1b[1m",
		Italic:        "\x1b[3m",
		Dim:           "\x1b[2m",
		Muted:         "\x1b[38;2;130;137;152m",
		Accent:        "\x1b[38;2;122;162;247m",
		Success:       "\x1b[38;2;158;206;106m",
		Warning:       "\x1b[38;2;224;175;104m",
		Error:         "\x1b[38;2;247;118;142m",
		CodeInline:    "\x1b[38;2;125;207;255m",
		CodeBlockFg:   "\x1b[38;2;192;202;245m",
		UserBg:        "\x1b[48;2;36;43;61m",
		ToolPendingBg: "\x1b[48;2;34;38;48m",
		ToolSuccessBg: "\x1b[48;2;26;42;34m",
		ToolErrorBg:   "\x1b[48;2;48;26;32m",
		Heading:       "\x1b[1;38;2;187;154;247m",
	}
}

func ansi256Theme() Theme {
	return Theme{
		TrueColor:     false,
		Reset:         "\x1b[0m",
		Bold:          "\x1b[1m",
		Italic:        "\x1b[3m",
		Dim:           "\x1b[2m",
		Muted:         "\x1b[38;5;245m",
		Accent:        "\x1b[38;5;111m",
		Success:       "\x1b[38;5;114m",
		Warning:       "\x1b[38;5;215m",
		Error:         "\x1b[38;5;204m",
		CodeInline:    "\x1b[38;5;117m",
		CodeBlockFg:   "\x1b[38;5;252m",
		UserBg:        "\x1b[48;5;236m",
		ToolPendingBg: "\x1b[48;5;235m",
		ToolSuccessBg: "\x1b[48;5;22m",
		ToolErrorBg:   "\x1b[48;5;52m",
		Heading:       "\x1b[1;38;5;141m",
	}
}

// BorderColor maps reasoning/thinking effort levels to Pi's editor rule colors:
// off/""=muted, low=blue, medium=indigo, high=violet, xhigh/max/ultra=coral.
func (t Theme) BorderColor(thinkingLevel string) string {
	if t.Reset == "" {
		return ""
	}
	switch strings.ToLower(strings.TrimSpace(thinkingLevel)) {
	case "", "off", "none":
		return t.Muted
	case "low", "minimal":
		if t.TrueColor {
			return "\x1b[38;2;96;165;250m"
		}
		return "\x1b[38;5;75m"
	case "medium":
		if t.TrueColor {
			return "\x1b[38;2;129;140;248m"
		}
		return "\x1b[38;5;105m"
	case "high":
		if t.TrueColor {
			return "\x1b[38;2;167;139;250m"
		}
		return "\x1b[38;5;141m"
	case "xhigh", "max", "ultra":
		if t.TrueColor {
			return "\x1b[38;2;251;113;133m"
		}
		return "\x1b[38;5;210m"
	default:
		return t.Muted
	}
}

// PaintBlock renders lines inside a full-width background-tinted block with
// horizontal/vertical padding and no ASCII box walls (Pi visual grammar).
// Inner ANSI resets automatically re-apply bg so the tint stays continuous.
func (t Theme) PaintBlock(lines []string, width int, bg string, padX, padY int) []string {
	if width <= 0 {
		width = 1
	}
	if padX < 0 {
		padX = 0
	}
	if padY < 0 {
		padY = 0
	}
	if padX*2 >= width {
		padX = max(0, (width-1)/2)
	}

	innerWidth := width - padX*2
	leftPad := strings.Repeat(" ", padX)
	reset := t.Reset
	if bg == "" {
		reset = ""
	}

	blankLine := bg + strings.Repeat(" ", width) + reset

	out := make([]string, 0, len(lines)+padY*2)
	for i := 0; i < padY; i++ {
		out = append(out, blankLine)
	}

	for _, raw := range lines {
		wrapped := WrapText(raw, innerWidth)
		for _, wl := range wrapped {
			wl = TruncateToWidth(wl, innerWidth, "")
			vis := VisibleWidth(wl)
			rightPad := width - padX - vis
			if rightPad < 0 {
				rightPad = 0
			}
			body := reapplyBackground(wl, bg)
			out = append(out, bg+leftPad+body+strings.Repeat(" ", rightPad)+reset)
		}
	}

	for i := 0; i < padY; i++ {
		out = append(out, blankLine)
	}
	return out
}

func reapplyBackground(line, bg string) string {
	if bg == "" || !strings.ContainsRune(line, '\x1b') {
		return line
	}
	r := strings.NewReplacer("\x1b[0m", "\x1b[0m"+bg, "\x1b[m", "\x1b[m"+bg)
	return r.Replace(line)
}
