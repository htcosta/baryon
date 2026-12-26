package ui

import (
	"fmt"
	"io"
	"strings"
	"unicode/utf8"
)

// StripANSI removes colour codes, which take no room on the screen.
func StripANSI(s string) string {
	if !strings.Contains(s, "\x1b[") {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == 0x1b && i+1 < len(s) && s[i+1] == '[' {
			j := i + 2
			for j < len(s) && (s[j] < '@' || s[j] > '~') {
				j++
			}
			i = j
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// Width is how many columns s takes on a terminal.
func Width(s string) int { return utf8.RuneCountInString(StripANSI(s)) }

// Table prints rows under a header, columns separated by two spaces and aligned by what is visible: cells may carry
// colour. The header is dimmed. The last column is not padded.
func (u UI) Table(w io.Writer, header []string, rows [][]string) error {
	widths := make([]int, len(header))
	for i, h := range header {
		widths[i] = Width(h)
	}
	for _, r := range rows {
		for i := range widths {
			if i < len(r) {
				widths[i] = max(widths[i], Width(r[i]))
			}
		}
	}
	line := func(cells []string, style func(string) string) error {
		var b strings.Builder
		for i := range widths {
			c := ""
			if i < len(cells) {
				c = cells[i]
			}
			pad := ""
			if i < len(widths)-1 {
				pad = strings.Repeat(" ", widths[i]-Width(c)+2)
			}
			b.WriteString(style(c) + pad)
		}
		_, err := fmt.Fprintln(w, strings.TrimRight(b.String(), " "))
		return err
	}
	if err := line(header, u.Dim); err != nil {
		return err
	}
	for _, r := range rows {
		if err := line(r, func(s string) string { return s }); err != nil {
			return err
		}
	}
	return nil
}

// Bytes is a size as the tables show it: 768Mi, 10Gi, 1.5Gi.
func Bytes(n int64) string {
	const k = 1024
	if n < k {
		return fmt.Sprintf("%dB", n)
	}
	v, unit := float64(n), ""
	for _, u := range []string{"Ki", "Mi", "Gi", "Ti", "Pi"} {
		v /= k
		unit = u
		if v < k {
			break
		}
	}
	if v == float64(int64(v)) || v >= 10 {
		return fmt.Sprintf("%.0f%s", v, unit)
	}
	return fmt.Sprintf("%.1f%s", v, unit)
}

// Age is how long ago as a short phrase: 12s, 5m, 2h, 3d.
func Age(seconds int64) string {
	switch {
	case seconds < 0:
		return "0s"
	case seconds < 60:
		return fmt.Sprintf("%ds", seconds)
	case seconds < 3600:
		return fmt.Sprintf("%dm", seconds/60)
	case seconds < 86400:
		return fmt.Sprintf("%dh", seconds/3600)
	}
	return fmt.Sprintf("%dd", seconds/86400)
}
