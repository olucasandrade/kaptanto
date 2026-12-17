package tui

import (
	"context"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/olucasandrade/kaptanto/internal/event"
	"github.com/rivo/uniseg"
)

func TestFrameGeometry(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	for _, size := range [][2]int{{180, 50}, {140, 40}, {80, 24}, {3, 2}} {
		w, h := size[0], size[1]
		f := Frame{Title: "Overview", Navigation: tabNames, Endpoint: "https://user:secret@example.org/secret", Body: []string{"> A\033[2J\r\n" + strings.Repeat("🇧🇷界", 80)}, Detail: []string{"payload"}, Hints: "help", Status: "ready"}
		lines := f.lines(w, h)
		if len(lines) != h {
			t.Fatalf("height %d: %d", h, len(lines))
		}
		for _, line := range lines {
			if uniseg.StringWidth(line) != w || strings.ContainsAny(line, "\r\n\033") || strings.Contains(line, "secret") {
				t.Fatalf("unsafe or wrong width %d: %q", w, line)
			}
		}
		if h >= 24 && (!strings.Contains(lines[h-1], "help") || !strings.Contains(lines[h-2], "ready")) {
			t.Fatal("missing feedback")
		}
		if strings.Contains(strings.Join(lines, ""), "payload") != (w >= 120) {
			t.Fatal("inspector breakpoint")
		}
	}
	if Cell("界abc", 3) != "界…" {
		t.Fatal("split wide glyph")
	}
}
func TestEscapeAndUnicode(t *testing.T) {
	r, w := io.Pipe()
	defer func() { _ = r.Close() }()
	defer func() { _ = w.Close() }()
	keys := StartKeys(r)
	for _, test := range []struct {
		raw  string
		want Key
	}{{"\x1b", Key{Kind: "escape"}}, {"界", Key{Kind: "rune", Rune: '界'}}, {"\x1b[A", Key{Kind: "up"}}, {"\x1b[6~", Key{Kind: "pagedown"}}} {
		if _, err := io.WriteString(w, test.raw); err != nil {
			t.Fatal(err)
		}
		select {
		case k := <-keys:
			if k != test.want {
				t.Fatalf("%q: %+v", test.raw, k)
			}
		case <-time.After(time.Second):
			t.Fatal("key blocked")
		}
	}
}
func TestEditAndConfirm(t *testing.T) {
	a := NewApp(nil)
	a.tab = tabReplay
	ctx := context.Background()
	for _, r := range "iqjkc19界" {
		if a.handleKey(ctx, Key{Kind: "rune", Rune: r}) {
			t.Fatal("editor quit")
		}
	}
	a.handleKey(ctx, Key{Kind: "escape"})
	if a.editing || a.replayFields[0] != "qjkc19界" {
		t.Fatal(a.replayFields)
	}
	a.tab = tabDLQ
	a.dlqEntries = []map[string]any{{"id": "one"}, {"id": "two"}}
	a.handleKey(ctx, Key{Kind: "rune", Rune: 'd'})
	if !strings.Contains(a.confirm, "one") {
		t.Fatal("missing confirmation")
	}
	a.onTick(ctx)
	if a.busy {
		t.Fatal("selection refreshed during confirmation")
	}
	a.handleKey(ctx, Key{Kind: "down"})
	if a.confirm != "" || a.busy {
		t.Fatal("confirmation did not cancel")
	}
}
func TestSelectionDuringRefresh(t *testing.T) {
	a := NewApp(nil)
	a.addEvent(&event.ChangeEvent{Table: "selected"})
	for i := 0; i < 99; i++ {
		a.addEvent(&event.ChangeEvent{Table: fmt.Sprint(i)})
	}
	if a.streamEvents[a.streamSel].Table != "selected" {
		t.Fatal("selection drifted")
	}
	for i := 0; i < 1000; i++ {
		a.addEvent(&event.ChangeEvent{Table: fmt.Sprint(i)})
	}
	if len(a.streamEvents) != 100 || a.streamSel >= 100 {
		t.Fatal("invalid buffer")
	}
	a.tab = tabDLQ
	a.dlqEntries = []map[string]any{{"id": "one"}}
	b := *a
	b.dlqEntries = []map[string]any{{"id": "new"}, {"id": "one"}}
	a.complete(context.Background(), &b)
	if a.selectedDLQID() != "one" {
		t.Fatal("queue reordered under cursor")
	}
}

func TestWrapDetailPreservesPayload(t *testing.T) {
	text := "Order #123 界 é 🇧🇷"
	rows := wrapDetail([]string{text}, 5)
	if strings.Join(rows, "") != text {
		t.Fatal("lost payload")
	}
	for _, row := range rows {
		if uniseg.StringWidth(row) > 5 {
			t.Fatal(row)
		}
	}
}
