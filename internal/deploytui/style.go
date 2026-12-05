package deploytui

import (
	"fmt"
	"os"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/width"
)

var ansi = regexp.MustCompile("\x1b\\[[0-9;]*m")

func cell(r rune) int {
	if unicode.IsControl(r) || unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Me, r) || unicode.Is(unicode.Cf, r) {
		return 0
	}
	switch width.LookupRune(r).Kind() {
	case width.EastAsianFullwidth, width.EastAsianWide:
		return 2
	}
	return 1
}
func Width(s string) int {
	n := 0
	for _, r := range ansi.ReplaceAllString(s, "") {
		n += cell(r)
	}
	return n
}
func clean(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
}
func cut(s string, n int) string {
	if n < 1 {
		return ""
	}
	if Width(s) <= n {
		return s
	}
	var b strings.Builder
	used := 0
	styled := false
	for len(s) > 0 {
		if strings.HasPrefix(s, "\x1b[") {
			i := strings.IndexByte(s, 'm')
			if i >= 0 {
				b.WriteString(s[:i+1])
				s = s[i+1:]
				styled = true
				continue
			}
		}
		r, size := utf8.DecodeRuneInString(s)
		if used+cell(r) > n-1 {
			break
		}
		used += cell(r)
		b.WriteRune(r)
		s = s[size:]
	}
	b.WriteRune('…')
	if styled {
		b.WriteString("\x1b[0m")
	}
	return b.String()
}
func pad(s string, n int) string { s = cut(s, n); return s + strings.Repeat(" ", max(0, n-Width(s))) }
func spread(left, right string, n int) string {
	if Width(right)+2 > n {
		return cut(left, n)
	}
	return pad(left, n-Width(right)) + right
}

type Palette struct{ mode int }

func Colors() Palette {
	if _, ok := os.LookupEnv("NO_COLOR"); ok || os.Getenv("TERM") == "dumb" {
		return Palette{}
	}
	if c := strings.ToLower(os.Getenv("COLORTERM")); c == "truecolor" || c == "24bit" {
		return Palette{24}
	}
	return Palette{256}
}

type ink struct{ r, g, b, index int }

var (
	rose     = ink{244, 63, 94, 204}
	badgeInk = ink{225, 29, 72, 161}
	green    = ink{16, 185, 129, 42}
	amber    = ink{245, 158, 11, 214}
	red      = ink{239, 68, 68, 203}
	muted    = ink{161, 161, 170, 247}
	line     = ink{63, 63, 70, 238}
	white    = ink{250, 250, 250, 255}
)

func (p Palette) paint(c ink, s string, bold bool) string {
	if p.mode == 0 || s == "" {
		return s
	}
	code := ""
	if bold {
		code = "1;"
	}
	if p.mode == 24 {
		code += fmt.Sprintf("38;2;%d;%d;%d", c.r, c.g, c.b)
	} else {
		code += fmt.Sprintf("38;5;%d", c.index)
	}
	return "\x1b[" + code + "m" + s + "\x1b[0m"
}
func (p Palette) badge(s string) string {
	if p.mode == 0 {
		return "[" + s + "]"
	}
	code := "48;5;161"
	if p.mode == 24 {
		code = fmt.Sprintf("48;2;%d;%d;%d", badgeInk.r, badgeInk.g, badgeInk.b)
	}
	return "\x1b[1;38;5;255;" + code + "m " + s + " \x1b[0m"
}
func (p Palette) card(w int, title, meta string, rows []string) []string {
	w = max(w, 8)
	border := func(s string) string { return p.paint(line, s, false) }
	head := p.paint(white, title, true)
	if title != "" {
		head = " " + head + " "
	}
	if meta != "" {
		meta = " " + p.paint(muted, meta, false) + " "
	}
	if Width(head)+Width(meta) > w-6 {
		meta = ""
		head = cut(head, w-6)
	}
	top := border("╭─") + head + border(strings.Repeat("─", max(0, w-4-Width(head)-Width(meta)))) + meta + border("─╮")
	lines := []string{top}
	for _, s := range rows {
		lines = append(lines, border("│")+"  "+pad(s, w-6)+"  "+border("│"))
	}
	return append(lines, border("╰"+strings.Repeat("─", w-2)+"╯"))
}
