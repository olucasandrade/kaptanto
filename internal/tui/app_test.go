package tui

import "testing"

func TestHelpers(t *testing.T) {
	if got := editField("abc", Key{Kind: "rune", Rune: 'd'}); got != "abcd" {
		t.Fatalf("edit rune: %q", got)
	}
	if got := editField("abcd", Key{Kind: "backspace"}); got != "abc" {
		t.Fatalf("edit backspace: %q", got)
	}
	if got := editField("", Key{Kind: "backspace"}); got != "" {
		t.Fatalf("backspace empty: %q", got)
	}
	if cycleFocus(0, 1, 4) != 1 || cycleFocus(3, 1, 4) != 0 || cycleFocus(0, -1, 4) != 3 {
		t.Fatal("cycleFocus broken")
	}
	ch := []bool{false, true}
	toggleCheck(ch, 0)
	if !ch[0] || !ch[1] {
		t.Fatal("toggleCheck broken")
	}
	if got := splitCSV(" public.orders, , public.users "); len(got) != 2 || got[0] != "public.orders" || got[1] != "public.users" {
		t.Fatalf("splitCSV: %#v", got)
	}
	if truncate("abcdef", 4) != "abc…" {
		t.Fatalf("truncate: %q", truncate("abcdef", 4))
	}
}

func TestAppStateInitializationAndRenderers(t *testing.T) {
	a := NewApp(nil)
	if len(a.streamFields) != 2 || len(a.rewindFields) != 4 || len(a.rewindChecks) != 3 || len(a.replayFields) != 5 {
		t.Fatalf("unexpected form defaults: %+v", a)
	}
	if a.dlqTarget != "primary" {
		t.Fatal("expected default dlq target")
	}
	// Renderers must not panic with nil data.
	for _, fn := range []func() ([]string, string){
		a.renderOverview, a.renderStream, a.renderTape, a.renderRewind, a.renderReplay, a.renderVerify, a.renderDLQ, a.renderActions, a.renderDoctor,
	} {
		lines, hints := fn()
		if len(lines) == 0 || hints == "" {
			t.Fatalf("renderer returned empty output/hints: %v %q", lines, hints)
		}
	}
}
