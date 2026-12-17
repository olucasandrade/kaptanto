package adminclient

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/olucasandrade/kaptanto/internal/admin"
)

func TestAuthenticatedOperations(t *testing.T) {
	replies := map[string]string{
		"GET /admin/v1/status":                                `{"ok":true}`,
		"GET /admin/v1/tape":                                  `{"events":7}`,
		"GET /admin/v1/verify":                                `{"ok":true}`,
		"GET /admin/v1/actions":                               `{"actions":[{"name":"notify"}]}`,
		"GET /admin/v1/doctor":                                `{"ok":true}`,
		"GET /admin/v1/health":                                "ok",
		"GET /admin/v1/metrics":                               "kaptanto_dlq_depth 1",
		"GET /admin/v1/rewind?table=public.orders":            "row",
		"GET /admin/v1/stream?consumer=a+b":                   "data: {}\n\n",
		"POST /admin/v1/rewind/apply":                         `{"summary":{"upserts":1}}`,
		"POST /admin/v1/replay":                               `{"id":"job"}`,
		"GET /admin/v1/replays/job":                           `{"id":"job"}`,
		"GET /admin/v1/replays":                               `{"replays":[{"id":"job"}]}`,
		"POST /admin/v1/replays/job/cancel":                   `{"status":"cancelled"}`,
		"GET /admin/v1/dlq?consumer=a+b&limit=5&table=orders": `{"entries":[{"id":"item"}]}`,
		"GET /admin/v1/dlq/item":                              `{"id":"item"}`,
		"POST /admin/v1/dlq/item/replay":                      `{"ok":true}`,
		"DELETE /admin/v1/dlq/item":                           "",
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test" {
			t.Error("missing bearer token")
		}
		key := r.Method + " " + r.URL.RequestURI()
		data, ok := replies[key]
		if !ok {
			t.Errorf("unexpected %s", key)
			w.WriteHeader(404)
			return
		}
		if r.Method == "POST" && !strings.HasSuffix(key, "cancel") {
			var body map[string]any
			if r.Header.Get("Content-Type") != "application/json" || json.NewDecoder(r.Body).Decode(&body) != nil {
				t.Error("missing JSON request")
			}
			if strings.Contains(key, "dlq") && body["target"] != "primary" {
				t.Errorf("wrong default target: %v", body)
			}
		}
		_, _ = io.WriteString(w, data)
	}))
	defer srv.Close()
	c, err := New(Options{BaseURL: srv.URL + "/", Token: "test"})
	if err != nil || c.BaseURL() != srv.URL || c.HTTPClient() == nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	if st, err := c.Status(ctx); err != nil || st["ok"] != true {
		t.Fatal(st, err)
	}
	if tape, err := c.Tape(ctx); err != nil || tape.Events != 7 {
		t.Fatal(tape, err)
	}
	if !c.HealthOK(ctx) {
		t.Fatal("health probe failed")
	}
	if m, err := c.MetricsText(ctx); err != nil || m != "kaptanto_dlq_depth 1" {
		t.Fatal(m, err)
	}
	if v, err := c.Verify(ctx); err != nil || !v.OK {
		t.Fatal(v, err)
	}
	if a, err := c.Actions(ctx); err != nil || len(a) != 1 || a[0].Name != "notify" {
		t.Fatal(a, err)
	}
	if d, err := c.Doctor(ctx); err != nil || !d.OK {
		t.Fatal(d, err)
	}
	resp, err := c.Rewind(ctx, url.Values{"table": {"public.orders"}})
	checkBody(t, resp, err, "row")
	resp, err = c.Stream(ctx, url.Values{"consumer": {"a b"}})
	checkBody(t, resp, err, "data: {}\n\n")
	if a, err := c.RewindApply(ctx, admin.RewindApplyRequest{Table: "orders"}); err != nil || a.Summary.Upserts != 1 {
		t.Fatal(a, err)
	}
	if j, err := c.SubmitReplay(ctx, admin.ReplayRequest{DryRun: true}); err != nil || j.ID != "job" {
		t.Fatal(j, err)
	}
	if j, err := c.GetReplay(ctx, "job"); err != nil || j.ID != "job" {
		t.Fatal(j, err)
	}
	if jobs, err := c.ListReplays(ctx); err != nil || len(jobs) != 1 || jobs[0].ID != "job" {
		t.Fatal(jobs, err)
	}
	if j, err := c.CancelReplay(ctx, "job"); err != nil || j.Status != "cancelled" {
		t.Fatal(j, err)
	}
	if items, err := c.DLQList(ctx, "a b", "orders", 5); err != nil || len(items) != 1 || items[0]["id"] != "item" {
		t.Fatal(items, err)
	}
	if d, err := c.DLQGet(ctx, "item"); err != nil || d["id"] != "item" {
		t.Fatal(d, err)
	}
	if d, err := c.DLQReplay(ctx, "item", ""); err != nil || d["ok"] != true {
		t.Fatal(d, err)
	}
	if err := c.DLQDelete(ctx, "item"); err != nil {
		t.Fatal(err)
	}
}

func checkBody(t *testing.T, r *http.Response, err error, want string) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(r.Body)
	_ = r.Body.Close()
	if err != nil || string(b) != want {
		t.Fatalf("body %q, %v", b, err)
	}
}

func TestRejectedRequests(t *testing.T) {
	for _, opt := range []Options{{CAFile: "missing-ca"}, {CertFile: "missing-cert"}} {
		if _, err := New(opt); err == nil {
			t.Error("missing TLS material accepted")
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(403)
		_, _ = io.WriteString(w, `{"error":"denied"}`)
	}))
	defer srv.Close()
	c, err := New(Options{BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Status(t.Context()); err == nil || !strings.Contains(err.Error(), "403: denied") {
		t.Fatal(err)
	}
	if c.HealthOK(t.Context()) {
		t.Fatal("forbidden reported as healthy")
	}
	if _, err := c.Stream(t.Context(), nil); err == nil {
		t.Fatal("forbidden stream accepted")
	}
	if _, err := c.Rewind(t.Context(), nil); err == nil {
		t.Fatal("forbidden rewind accepted")
	}
}
