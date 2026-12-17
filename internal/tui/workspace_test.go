package tui

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/olucasandrade/kaptanto/internal/adminclient"
)

type workspace struct {
	*App
	term *Terminal
	t    *testing.T
}

func newWorkspace(t *testing.T, handler http.HandlerFunc) *workspace {
	t.Helper()
	t.Setenv("NO_COLOR", "1")
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	c, err := adminclient.New(adminclient.Options{BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	in, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = in.Close() })
	app := NewApp(c)
	t.Cleanup(app.stopStream)
	return &workspace{app, &Terminal{in: in, out: io.Discard, width: 140, height: 40}, t}
}

func (w *workspace) press(keys ...string) string {
	w.t.Helper()
	ctx := w.t.Context()
	for _, key := range keys {
		k := Key{Kind: key}
		if len(key) == 1 {
			k = Key{Kind: "rune", Rune: rune(key[0])}
		}
		if w.handleKey(ctx, k) {
			w.t.Fatalf("unexpected quit on %s", key)
		}
		for w.busy {
			select {
			case result := <-w.result:
				w.complete(ctx, result)
			case <-time.After(10 * time.Second):
				w.t.Fatalf("timeout on %s", key)
			}
		}
		w.render(w.term)
	}
	return strings.Join(w.term.last, "\n")
}

func TestWorkspaceDiagnostics(t *testing.T) {
	data := map[string]string{
		"status":  `{"source":"postgres"}`,
		"metrics": "kaptanto_events_delivered_total{consumer=\"webhook\",table=\"orders\",operation=\"insert\"} 7\nkaptanto_consumer_lag_events{consumer=\"webhook\"} 3\n",
		"health":  "ok",
		"tape":    `{"events":7,"tables":{"orders":{"events":5,"snapshot_complete":true},"items":{"events":2}}}`,
		"verify":  `{"ok":false,"chain":{"checked":4,"mismatches":[{"kind":"missing"}]},"issues":[{"detail":"invalid signature"}]}`,
		"actions": `{"actions":[{"name":"paid","debounce":"1s","max_wait":"5s","changed":["status"],"where":"id>0"},{"name":"notify","coalesce":"1m"}]}`,
		"doctor":  `{"ok":false,"items":[{"status":"fail","name":"connect","message":"unreachable","fix_sql":"SELECT 1"}]}`,
	}
	w := newWorkspace(t, func(rw http.ResponseWriter, r *http.Request) {
		d, ok := data[strings.TrimPrefix(r.URL.Path, "/admin/v1/")]
		if !ok {
			t.Errorf("unexpected request %s", r.URL)
			rw.WriteHeader(404)
			return
		}
		_, _ = io.WriteString(rw, d)
	})
	w.press("r")
	if !w.healthOK || w.snap == nil {
		t.Fatal(w.status)
	}
	for _, tc := range []struct {
		keys   []string
		want   string
		failed bool
	}{
		{[]string{"3"}, "orders", false},
		{[]string{"6"}, "invalid signature", true},
		{[]string{"8"}, "debounce", false},
		{[]string{"right", "enter"}, "unreachable", true},
	} {
		if frame := w.press(tc.keys...); !strings.Contains(frame, tc.want) || w.statusErr != tc.failed {
			t.Errorf("expected %s, got %s", tc.want, frame)
		}
	}
}

func TestWorkspaceRewind(t *testing.T) {
	applies := make(chan string, 4)
	w := newWorkspace(t, func(rw http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/admin/v1/rewind":
			if r.URL.Query().Get("table") != "orders" {
				t.Error(r.URL)
			}
			_, _ = io.WriteString(rw, "preview-"+r.URL.Query().Get("format"))
		case "/admin/v1/rewind/apply":
			b, _ := io.ReadAll(r.Body)
			applies <- string(b)
			_, _ = io.WriteString(rw, `{"summary":{"upserts":2}}`)
		default:
			t.Error(r.URL)
		}
	})
	w.press("4", "enter")
	if !w.statusErr {
		t.Fatal("preview allowed without a table")
	}
	w.press("i", "o", "r", "d", "e", "r", "s", "escape", "enter")
	if !strings.Contains(w.rewindOut, "preview-jsonl") {
		t.Fatal(w.status, w.rewindOut)
	}
	w.press("ctrl-s")
	if !strings.Contains(w.rewindOut, "preview-sql") {
		t.Fatal(w.rewindOut)
	}
	w.press("ctrl-a", "y")
	if !w.statusErr || !strings.Contains(w.status, "target DSN") {
		t.Fatal(w.status)
	}
	w.rewindFields[3] = "postgres://user:private@localhost/db"
	frame := w.press("backtab", "up", " ", "ctrl-a", "y")
	if !w.statusErr || !strings.Contains(w.status, "yes checkbox") || strings.Contains(frame, "private") {
		t.Fatal(frame)
	}
	w.press("down", " ", "ctrl-a", "escape")
	if len(applies) != 0 {
		t.Fatal("wrote before confirmation")
	}
	w.press("ctrl-a", "y")
	if len(applies) != 1 || !strings.Contains(<-applies, `"sync_deletes":true`) || !strings.Contains(w.status, "2 upserts") {
		t.Fatal(w.status)
	}
}

func TestWorkspaceReplayAndDeadLetters(t *testing.T) {
	writes := make(chan string, 10)
	w := newWorkspace(t, func(rw http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			b, _ := io.ReadAll(r.Body)
			writes <- r.Method + " " + r.URL.Path + " " + string(b)
		}
		switch r.URL.Path {
		case "/admin/v1/replays":
			_, _ = io.WriteString(rw, `{"replays":[{"id":"one","status":"running"},{"id":"two","status":"queued"}]}`)
		case "/admin/v1/dlq":
			_, _ = io.WriteString(rw, `{"entries":[{"id":"a"},{"id":"b","reason":"timed out","attempts":3}]}`)
		default:
			_, _ = io.WriteString(rw, `{"id":"one","ok":true}`)
		}
	})
	w.replayFields[2] = "orders, items"
	w.press("5", "enter", "j", "c")
	if len(writes) != 1 || !strings.Contains(w.confirm, "two") {
		t.Fatal(w.status, w.confirm)
	}
	if got := <-writes; !strings.Contains(got, `"dry_run":true`) || !strings.Contains(got, `["orders","items"]`) {
		t.Fatal(got)
	}
	w.press("y")
	if len(writes) != 1 || !strings.HasPrefix(<-writes, "POST /admin/v1/replays/two/cancel ") {
		t.Fatal(w.status)
	}
	w.term.width, w.term.height = 80, 24
	if frame := w.press("7", "down", "enter"); !strings.Contains(frame, "timed out") {
		t.Fatal(frame)
	}
	w.press("escape", "t", "p", "d")
	if len(writes) != 1 || w.confirm != "Delete b?" {
		t.Fatal(w.status, w.confirm)
	}
	if got := <-writes; !strings.HasPrefix(got, "POST /admin/v1/dlq/b/replay ") || !strings.Contains(got, `"target":"actions"`) {
		t.Fatal(got)
	}
	w.press("escape", "d", "y")
	if len(writes) != 1 || !strings.HasPrefix(<-writes, "DELETE /admin/v1/dlq/b ") {
		t.Fatal(w.status)
	}
}

func TestWorkspaceStream(t *testing.T) {
	w := newWorkspace(t, func(rw http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("consumer") != "tui" {
			t.Error(r.URL)
		}
		_, _ = io.WriteString(rw, "data: {\"table\":\"orders\",\"operation\":\"insert\"}\n\ndata: {\"table\":\"items\"}\n\n")
	})
	w.press("2")
	for range 2 {
		select {
		case msg := <-w.streamCh:
			if msg.err != nil || msg.ev == nil || msg.gen != w.streamGen {
				t.Fatal(msg.err)
			}
			w.addEvent(msg.ev)
		case <-time.After(10 * time.Second):
			t.Fatal("missing stream event")
		}
	}
	if w.streamSel != 1 || !strings.Contains(w.press("enter"), "orders") {
		t.Fatal("selection moved on arrival")
	}
	w.press("escape", "up", "down", "P", "C")
	if w.streamActive || len(w.streamEvents) != 0 || w.streamDetail {
		t.Fatal("stream not cleared")
	}
}
