package tui

import (
	"fmt"
	"io"
	"os"
	"strings"
	"unicode"

	"github.com/olucasandrade/kaptanto/internal/redact"
	"github.com/olucasandrade/kaptanto/internal/top"
	"github.com/rivo/uniseg"
	"golang.org/x/term"
)

// Frame takes plain, potentially untrusted text. Only the compositor emits ANSI.
type Frame struct {
	Title, Endpoint, Status, Hints string
	Body, Detail, Navigation       []string
	Active, Offset                 int
	Failed, Inspect                bool
}

func clean(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.In(r, unicode.Bidi_Control) {
			return ' '
		}
		return r
	}, s)
}

// Cell fits a value into a fixed number of terminal columns.
func Cell(s string, w int) string {
	s = clean(s)
	if w <= 0 {
		return ""
	}
	if n := uniseg.StringWidth(s); n <= w {
		return s + strings.Repeat(" ", w-n)
	}
	g := uniseg.NewGraphemes(s)
	var b strings.Builder
	for g.Next() {
		if g.Width() >= w {
			break
		}
		b.WriteString(g.Str())
		w -= g.Width()
	}
	return b.String() + "…" + strings.Repeat(" ", w-1)
}

func paint(role, s string) string {
	if os.Getenv("NO_COLOR") != "" || os.Getenv("TERM") == "dumb" {
		return s
	}
	return "\033[" + role + "m" + s + "\033[0m"
}

const (
	accent    = "1;38;5;79"
	dim       = "38;5;246"
	selection = "1;38;5;121;48;5;23"
	danger    = "1;38;5;210"
	band      = "1;38;5;253;48;5;237"
)

func rowText(s string, w int) string {
	role := ""
	switch {
	case strings.HasPrefix(s, ">"):
		role = selection
	case strings.HasPrefix(s, "[FAIL]"), strings.HasPrefix(s, "Error:"):
		role = danger
	case strings.HasPrefix(s, "[WARN]"):
		role = "38;5;221"
	case strings.HasPrefix(s, "[PASS]"), strings.HasPrefix(s, "▸"):
		role = accent
	case strings.HasSuffix(s, ":"), strings.HasPrefix(s, "  ID"), strings.HasPrefix(s, "  TIME"), strings.HasPrefix(s, "TABLE"), strings.HasPrefix(s, "NAME"):
		role = dim
	}
	line := Cell(" "+s, w)
	if role != "" {
		return paint(role, line)
	}
	return line
}

func lineAt(rows []string, i int) string {
	if i < 0 || i >= len(rows) {
		return ""
	}
	return rows[i]
}

// Wrap payloads at cell boundaries so identifiers and JSON remain inspectable.
func wrapDetail(lines []string, width int) []string {
	if width < 2 {
		return lines
	}
	var result []string
	for _, line := range lines {
		line = clean(line)
		g := uniseg.NewGraphemes(line)
		start, used := 0, 0
		for g.Next() {
			if used+g.Width() > width {
				pos, _ := g.Positions()
				result = append(result, line[start:pos])
				start = pos
				used = 0
			}
			used += g.Width()
		}
		result = append(result, line[start:])
	}
	return result
}

func (f Frame) lines(w, h int) []string {
	w = max(1, w)
	h = max(1, h)
	header := " Kaptanto  /  " + f.Title
	if w > 54 {
		header += "     " + redact.URL(f.Endpoint)
	}
	lines := []string{paint(accent, Cell(header, w))}
	rail := 0
	if len(f.Navigation) > 0 {
		if w >= 155 {
			rail = 21
		} else {
			var labels []string
			for i, name := range f.Navigation {
				if w < 112 && i != f.Active {
					continue
				}
				label := fmt.Sprintf("%d %s", i+1, name)
				if i == f.Active {
					label = "[" + label + "]"
				}
				labels = append(labels, label)
			}
			if w < 112 {
				labels = append(labels, "1–9 views", "← → switch")
			}
			lines = append(lines, paint(dim, Cell(" "+strings.Join(labels, "  "), w)))
		}
	}
	height := max(0, h-len(lines)-2)
	body, detail := f.Body, f.Detail
	right := 0
	if len(detail) > 0 {
		if w >= 120 {
			right = (w - rail) * 2 / 5
		} else if f.Inspect {
			body = detail
		}
	}
	offset := min(f.Offset, max(0, len(body)-height))
	dOffset := min(f.Offset, max(0, len(detail)-height))
	if right > 0 && f.Inspect {
		offset = 0
	} else if right > 0 {
		dOffset = 0
	}
	for i := 0; i < height; i++ {
		line := ""
		if rail > 0 {
			label := ""
			if i < len(f.Navigation) {
				label = fmt.Sprintf("  %d  %s", i+1, f.Navigation[i])
				if i == f.Active {
					label = ">" + label[1:]
				}
			}
			line = rowText(label, rail-1) + paint(dim, "│")
		}
		line += rowText(lineAt(body, i+offset), w-rail-right)
		if right > 0 {
			line += paint(dim, "│") + rowText(lineAt(detail, i+dOffset), right-1)
		}
		lines = append(lines, line)
	}
	role := dim
	if f.Failed {
		role = danger
	}
	lines = append(lines, paint(role, Cell(" "+f.Status, w)), paint(band, Cell(" "+f.Hints, w)))
	return lines[:h]
}

// Draw repaints only changed rows and always leaves the last two for feedback.
func (t *Terminal) Draw(f Frame) int {
	w, h := t.Size()
	height := max(1, h-3)
	width := w
	if len(f.Navigation) > 0 {
		if w >= 155 {
			width -= 21
		} else {
			height = max(1, height-1)
		}
	}
	if w >= 120 {
		width = width*2/5 - 1
	}
	if w >= 120 || f.Inspect {
		f.Detail = wrapDetail(f.Detail, width-1)
	}
	count := len(f.Body)
	if f.Inspect && len(f.Detail) > 0 {
		count = len(f.Detail)
	}
	f.Offset = min(f.Offset, max(0, count-height))
	rows := f.lines(w, h)
	var b strings.Builder
	for i, row := range rows {
		if len(t.last) == h && t.last[i] == row {
			continue
		}
		fmt.Fprintf(&b, "\033[%d;1H\033[2K%s", i+1, row)
	}
	t.last = rows
	if b.Len() > 0 {
		_, _ = io.WriteString(t.out, b.String())
	}
	return f.Offset
}

func overview(s *top.Snapshot) []string {
	if s == nil {
		return []string{"Waiting for metrics…"}
	}
	rate := "sampling"
	if !s.PrevAt.IsZero() {
		rate = fmt.Sprintf("%.1f/s", max(0, s.EventsPerSec))
	}
	out := []string{"▸ Delivery", fmt.Sprintf("  Captured %9.0f    Delivered %9.0f    Rate %10s", s.CapturedTotal, s.EventsTotal, rate),
		fmt.Sprintf("  Errors   %9.0f    Dead letters %7.0f    MCP waits %5.0f", sumMap(s.Errors), s.DLQDepth, s.MCPWaitActive),
		fmt.Sprintf("  Pending  %9.0f    Emitted   %9.0f    MCP calls %5.0f", s.ActionPending, s.ActionEmitted, s.MCPWaitCalls)}
	for _, section := range []struct {
		title  string
		values map[string]float64
	}{
		{"Consumer lag · events", s.ConsumerLag}, {"Tables · delivered", s.Tables}, {"Source lag · bytes", s.SourceLag}, {"Errors", s.Errors}, {"Backfill · rows", s.BackfillRows}} {
		if len(section.values) > 0 {
			out = append(out, "", "▸ "+section.title)
			out = append(out, mapLines(section.values, len(section.values))...)
		}
	}
	return out
}

// RenderMetrics is the interactive metrics-only fallback for top.
func RenderMetrics(out *os.File, endpoint string, s top.Snapshot) {
	w, h, err := term.GetSize(int(out.Fd()))
	if err != nil || w <= 0 || h <= 0 {
		w, h = 80, 24
	}
	health := "Healthy"
	if !s.HealthOK {
		health = "Health check failed"
	}
	f := Frame{Title: "Metrics", Endpoint: endpoint, Body: overview(&s), Status: health + "   " + s.At.Format("15:04:05"), Failed: !s.HealthOK, Hints: "Ctrl-C quit"}
	_, _ = io.WriteString(out, "\033[?25l\033[H"+strings.Join(f.lines(w, h), "\r\n"))
}
