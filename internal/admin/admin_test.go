package admin_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/olucasandrade/kaptanto/internal/admin"
	"github.com/olucasandrade/kaptanto/internal/config"
	"github.com/olucasandrade/kaptanto/internal/dlq"
	"github.com/olucasandrade/kaptanto/internal/event"
	"github.com/olucasandrade/kaptanto/internal/eventlog"
	"github.com/olucasandrade/kaptanto/internal/observability"
	"github.com/olucasandrade/kaptanto/internal/router"
)

func mkEv(op event.Operation, key, before, after, lsn string, ts time.Time, meta map[string]any) *event.ChangeEvent {
	m := map[string]any{"lsn": lsn, "snapshot": false}
	for k, v := range meta {
		m[k] = v
	}
	var bRaw, aRaw json.RawMessage
	if before != "" {
		bRaw = json.RawMessage(before)
	}
	if after != "" {
		aRaw = json.RawMessage(after)
	}
	return &event.ChangeEvent{
		ID:             ulid.Make(),
		IdempotencyKey: "src:public.orders:" + key + ":" + string(op) + ":" + lsn + ":" + ts.Format(time.RFC3339Nano),
		Timestamp:      ts,
		Source:         "src",
		Operation:      op,
		Schema:         "public",
		Table:          "orders",
		Key:            json.RawMessage(key),
		Before:         bRaw,
		After:          aRaw,
		Metadata:       m,
	}
}

func setupAdmin(t *testing.T, appendEvents func(*eventlog.BadgerEventLog)) (*admin.Server, *eventlog.BadgerEventLog, *config.Config) {
	t.Helper()
	dir := t.TempDir()
	el, err := eventlog.Open(filepath.Join(dir, "events"), 64, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = el.Close() })
	if appendEvents != nil {
		appendEvents(el)
	}
	cfg := &config.Config{Output: "stdout", DataDir: dir, Source: "postgres://example/db"}
	srv, err := admin.New(admin.Options{
		EventLog: el, NumPartitions: 64, Config: cfg, Metrics: observability.NewKaptantoMetrics(),
		Retention: time.Hour, MaxReplayJobs: 2, CheckpointFile: filepath.Join(dir, "cp.ndjson"),
	})
	if err != nil {
		t.Fatal(err)
	}
	return srv, el, cfg
}

func TestTapeRewindVerify(t *testing.T) {
	base := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	t1 := base
	t2 := base.Add(10 * time.Second)
	t3 := base.Add(20 * time.Second)
	srv, _, _ := setupAdmin(t, func(el *eventlog.BadgerEventLog) {
		evs := []*event.ChangeEvent{
			mkEv(event.OpInsert, `{"id":1}`, "", `{"id":1,"status":"pending"}`, "0/10", t1, nil),
			mkEv(event.OpUpdate, `{"id":1}`, `{"id":1,"status":"pending"}`, `{"id":1,"status":"paid"}`, "0/20", t2, nil),
			mkEv(event.OpInsert, `{"id":2}`, "", `{"id":2,"status":"new"}`, "0/15", t1.Add(5*time.Second), nil),
			mkEv(event.OpDelete, `{"id":2}`, `{"id":2}`, "", "0/30", t3, nil),
			mkEv(event.OpControl, `{}`, "", "", "0/40", t3, map[string]any{"control_type": "snapshot_complete"}),
		}
		for _, ev := range evs {
			if ev.Operation == event.OpControl {
				ev.Table = "orders"
			}
			if _, err := el.Append(ev); err != nil {
				t.Fatal(err)
			}
		}
	})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// /tape
	resp, err := http.Get(ts.URL + "/admin/v1/tape")
	if err != nil {
		t.Fatal(err)
	}
	var tape admin.TapeSummary
	if err := json.NewDecoder(resp.Body).Decode(&tape); err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if tape.Events != 5 || !tape.HashChain || tape.Tables["public.orders"] == nil || !tape.Tables["public.orders"].SnapshotComplete {
		t.Fatalf("unexpected tape summary: %+v tables=%+v", tape, tape.Tables["public.orders"])
	}

	// /rewind at t2+1s -> id1 paid, id2 still exists (deleted at t3)
	reqURL := ts.URL + "/admin/v1/rewind?table=public.orders&at=" + t2.Add(time.Second).Format(time.RFC3339)
	resp, err = http.Get(reqURL)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("rewind status=%d body=%s", resp.StatusCode, body)
	}
	lines := strings.Split(strings.TrimSpace(string(body)), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 rows, got %d: %s", len(lines), body)
	}
	if !strings.Contains(string(body), `"status":"paid"`) || !strings.Contains(string(body), `"id":2`) {
		t.Fatalf("unexpected rewind output: %s", body)
	}
	if resp.Header.Get("X-Kaptanto-Table-Snapshot-Complete") != "true" {
		t.Fatalf("expected snapshot complete header")
	}

	// /rewind at t3+1s key id2 -> absent
	resp, err = http.Get(ts.URL + "/admin/v1/rewind?table=public.orders&at=" + t3.Add(time.Second).Format(time.RFC3339) + `&key=%7B%22id%22%3A2%7D`)
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("key rewind status=%d body=%s", resp.StatusCode, body)
	}
	var line struct {
		Exists bool `json:"exists"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(body), &line); err != nil || line.Exists {
		t.Fatalf("expected absent row, body=%s err=%v", body, err)
	}

	// SQL output for present row at t2
	resp, err = http.Get(ts.URL + "/admin/v1/rewind?table=public.orders&format=sql&at=" + t2.Add(time.Second).Format(time.RFC3339) + `&key=%7B%22id%22%3A1%7D`)
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if !strings.Contains(string(body), `INSERT INTO "public"."orders"`) || !strings.Contains(string(body), `ON CONFLICT ("id") DO UPDATE`) {
		t.Fatalf("unexpected sql: %s", body)
	}

	// Before earliest retained event -> 422 unless allow_partial
	resp, err = http.Get(ts.URL + "/admin/v1/rewind?table=public.orders&at=" + base.Add(-time.Hour).Format(time.RFC3339))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 outside coverage, got %d", resp.StatusCode)
	}

	// /verify
	resp, err = http.Get(ts.URL + "/admin/v1/verify")
	if err != nil {
		t.Fatal(err)
	}
	var vr admin.VerifyResponse
	if err := json.NewDecoder(resp.Body).Decode(&vr); err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if !vr.OK || !vr.HashChain || vr.Chain == nil || vr.Chain.Checked != 5 {
		t.Fatalf("unexpected verify: %+v", vr)
	}
}

func TestReplayDryRunAndWebhook(t *testing.T) {
	base := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	got := make(chan *event.ChangeEvent, 4)
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var ev event.ChangeEvent
		if err := json.NewDecoder(r.Body).Decode(&ev); err == nil {
			if r.Header.Get("X-Kaptanto-Idempotency-Key") == "" {
				t.Errorf("missing idempotency header")
			}
			got <- &ev
		}
		w.WriteHeader(200)
	}))
	defer hook.Close()

	dir := t.TempDir()
	el, err := eventlog.Open(filepath.Join(dir, "events"), 64, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = el.Close() }()
	for i, ev := range []*event.ChangeEvent{
		mkEv(event.OpInsert, `{"id":1}`, "", `{"id":1}`, "0/10", base, nil),
		mkEv(event.OpInsert, `{"id":2}`, "", `{"id":2}`, "0/20", base.Add(time.Minute), nil),
	} {
		ev.Metadata["n"] = i
		if _, err := el.Append(ev); err != nil {
			t.Fatal(err)
		}
	}
	cfg := &config.Config{
		Output: "webhook", DataDir: dir,
		Sinks: config.SinksConfig{Webhook: &config.WebhookSinkConfig{URL: hook.URL, Method: "POST"}},
	}
	srv, err := admin.New(admin.Options{EventLog: el, NumPartitions: 64, Config: cfg, Metrics: observability.NewKaptantoMetrics(), MaxReplayJobs: 1})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	post := func(req admin.ReplayRequest) admin.ReplayJobStatus {
		b, _ := json.Marshal(req)
		resp, err := http.Post(ts.URL+"/admin/v1/replay", "application/json", bytes.NewReader(b))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusAccepted {
			body, _ := io.ReadAll(resp.Body)
			t.Fatalf("submit status=%d body=%s", resp.StatusCode, body)
		}
		var st admin.ReplayJobStatus
		if err := json.NewDecoder(resp.Body).Decode(&st); err != nil {
			t.Fatal(err)
		}
		return st
	}
	wait := func(id string) admin.ReplayJobStatus {
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			resp, err := http.Get(ts.URL + "/admin/v1/replays/" + id)
			if err != nil {
				t.Fatal(err)
			}
			var st admin.ReplayJobStatus
			_ = json.NewDecoder(resp.Body).Decode(&st)
			_ = resp.Body.Close()
			if st.Status == "succeeded" || st.Status == "failed" || st.Status == "cancelled" {
				return st
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatal("replay did not finish")
		return admin.ReplayJobStatus{}
	}

	st := post(admin.ReplayRequest{From: base.Format(time.RFC3339), To: base.Add(30 * time.Second).Format(time.RFC3339), DryRun: true})
	st = wait(st.ID)
	if st.Status != "succeeded" || st.Matched != 1 || st.Delivered != 0 {
		t.Fatalf("unexpected dry-run status: %+v", st)
	}
	st = post(admin.ReplayRequest{From: base.Format(time.RFC3339), To: base.Add(2 * time.Minute).Format(time.RFC3339), Target: "primary"})
	st = wait(st.ID)
	if st.Status != "succeeded" || st.Matched != 2 || st.Delivered != 2 {
		t.Fatalf("unexpected replay status: %+v", st)
	}
	for i := 0; i < 2; i++ {
		select {
		case <-got:
		case <-time.After(time.Second):
			t.Fatal("expected webhook delivery")
		}
	}
}

func TestUniversalStreamTap(t *testing.T) {
	srv, el, _ := setupAdmin(t, nil)
	rtr := router.NewRouter(el, 64, nil)
	srv2, err := admin.New(admin.Options{
		EventLog: el, NumPartitions: 64, Router: rtr, Metrics: observability.NewKaptantoMetrics(),
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = srv
	ts := httptest.NewServer(srv2.Handler())
	defer ts.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	rctx, rcancel := context.WithCancel(context.Background())
	defer rcancel()
	go func() { _ = rtr.Run(rctx) }()

	req, _ := http.NewRequestWithContext(ctx, "GET", ts.URL+"/admin/v1/stream?consumer=alice&tables=public.orders", nil)
	done := make(chan *http.Response, 1)
	go func() {
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Errorf("stream request: %v", err)
			done <- nil
			return
		}
		done <- resp
	}()
	time.Sleep(100 * time.Millisecond)
	ev := mkEv(event.OpInsert, `{"id":9}`, "", `{"id":9}`, "0/50", time.Now(), nil)
	if _, err := el.Append(ev); err != nil {
		t.Fatal(err)
	}
	resp := <-done
	if resp == nil {
		t.Fatal("no response")
	}
	defer func() { _ = resp.Body.Close() }()
	sc := bufio.NewScanner(resp.Body)
	found := false
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "data:") && strings.Contains(line, `"id":9`) {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("did not receive tapped event; err=%v", sc.Err())
	}
}

func TestDLQListAndReplay(t *testing.T) {
	dir := t.TempDir()
	el, err := eventlog.Open(filepath.Join(dir, "events"), 64, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = el.Close() }()
	ds, err := dlq.Open(filepath.Join(dir, "dlq.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ds.Close() }()
	ev := mkEv(event.OpInsert, `{"id":1}`, "", `{"id":1}`, "0/10", time.Now().UTC(), nil)
	raw, _ := json.Marshal(ev)
	entry := dlq.Entry{ConsumerID: "action:custom:x", EventID: ev.ID.String(), Table: "public.orders", PartitionID: 0, Seq: 1, Attempts: 5, Reason: "boom", IdempotencyKey: ev.IdempotencyKey, Payload: raw}
	if err := ds.Write(context.Background(), entry); err != nil {
		t.Fatal(err)
	}
	got := make(chan struct{}, 1)
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		select {
		case got <- struct{}{}:
		default:
		}
	}))
	defer hook.Close()
	cfg := &config.Config{Output: "webhook", DataDir: dir, Sinks: config.SinksConfig{Webhook: &config.WebhookSinkConfig{URL: hook.URL, Method: "POST"}}}
	srv, err := admin.New(admin.Options{EventLog: el, NumPartitions: 64, Config: cfg, Metrics: observability.NewKaptantoMetrics(), DLQ: ds})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	resp, err := http.Get(ts.URL + "/admin/v1/dlq")
	if err != nil {
		t.Fatal(err)
	}
	var list struct {
		Entries []map[string]any `json:"entries"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if len(list.Entries) != 1 {
		t.Fatalf("expected 1 DLQ entry, got %d", len(list.Entries))
	}
	id := list.Entries[0]["id"].(string)
	resp, err = http.Post(ts.URL+"/admin/v1/dlq/"+id+"/replay", "application/json", strings.NewReader(`{"target":"primary"}`))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("replay status=%d body=%s", resp.StatusCode, body)
	}
	select {
	case <-got:
	case <-time.After(time.Second):
		t.Fatal("expected webhook delivery")
	}
	entries, err := ds.List(context.Background(), dlq.Filter{})
	if err != nil || len(entries) != 0 {
		t.Fatalf("expected DLQ entry deleted after replay, n=%d err=%v", len(entries), err)
	}
}

func TestDashboardPublicShellAndProtectedAPI(t *testing.T) {
	dir := t.TempDir()
	el, err := eventlog.Open(filepath.Join(dir, "events"), 64, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = el.Close() }()
	cfg := &config.Config{
		Output: "stdout", DataDir: dir, Source: "postgres://u:p@127.0.0.1:1/db?sslmode=disable&connect_timeout=1",
		Actions: []config.ActionConfig{{
			Name: "paid", Type: "slack", Params: map[string]string{"webhook-url": "${SECRET}"},
			Match:    config.MatchConfig{Tables: []string{"public.orders"}, Changed: []string{"status"}, Where: "status = 'paid'"},
			Debounce: "30s", MaxWait: "2m",
		}},
	}
	srv, err := admin.New(admin.Options{
		EventLog: el, NumPartitions: 64, Config: cfg, Metrics: observability.NewKaptantoMetrics(),
		AuthToken: "secret-token",
	})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// Dashboard shell is public (no admin data embedded).
	resp, err := http.Get(ts.URL + "/dashboard")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(body), "Kaptanto") || !strings.Contains(string(body), "Operations Dashboard") || strings.Contains(string(body), "SECRET") {
		t.Fatalf("dashboard shell status=%d bodylen=%d", resp.StatusCode, len(body))
	}
	// Logo asset is public and served from the embedded binary.
	resp, err = http.Get(ts.URL + "/dashboard/logo.png")
	if err != nil {
		t.Fatal(err)
	}
	logo, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || !strings.HasPrefix(resp.Header.Get("Content-Type"), "image/png") || len(logo) < 100 {
		t.Fatalf("logo status=%d type=%q bytes=%d", resp.StatusCode, resp.Header.Get("Content-Type"), len(logo))
	}
	for path, typ := range map[string]string{"console.css": "text/css", "console.js": "text/javascript", "sans-400.woff2": "font/woff2", "mono-600.woff2": "font/woff2"} {
		for _, method := range []string{"GET", "HEAD"} {
			req, err := http.NewRequest(method, ts.URL+"/dashboard/"+path, nil)
			if err != nil {
				t.Fatal(err)
			}
			res, err := ts.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			data, err := io.ReadAll(res.Body)
			_ = res.Body.Close()
			if err != nil || res.StatusCode != 200 || !strings.HasPrefix(res.Header.Get("Content-Type"), typ) || (len(data) > 0) != (method == "GET") || bytes.Contains(data, []byte("secret-token")) {
				t.Fatalf("%s %s: %v %d bytes %v", method, path, res.Status, len(data), err)
			}
		}
	}
	// Root redirects to dashboard.
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err = client.Get(ts.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != "/dashboard" {
		t.Fatalf("root redirect status=%d loc=%q", resp.StatusCode, resp.Header.Get("Location"))
	}
	// API still requires auth.
	resp, err = http.Get(ts.URL + "/admin/v1/status")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d", resp.StatusCode)
	}
	req, _ := http.NewRequest("GET", ts.URL+"/admin/v1/status", nil)
	req.Header.Set("Authorization", "Bearer secret-token")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("expected 200 with token, got %d", resp.StatusCode)
	}
	// Actions endpoint redacts params/secrets.
	req, _ = http.NewRequest("GET", ts.URL+"/admin/v1/actions", nil)
	req.Header.Set("Authorization", "Bearer secret-token")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(body), `"paid"`) || strings.Contains(string(body), "SECRET") || !strings.Contains(string(body), `"debounce":"30s"`) {
		t.Fatalf("unexpected actions response: status=%d body=%s", resp.StatusCode, body)
	}
	// Metrics endpoint works through admin auth.
	req, _ = http.NewRequest("GET", ts.URL+"/admin/v1/metrics", nil)
	req.Header.Set("Authorization", "Bearer secret-token")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(body), "# HELP") {
		t.Fatalf("unexpected metrics status=%d", resp.StatusCode)
	}
	// Doctor endpoint runs checks server-side.
	req, _ = http.NewRequest("GET", ts.URL+"/admin/v1/doctor", nil)
	req.Header.Set("Authorization", "Bearer secret-token")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(body), `"source_type":"postgres"`) || !strings.Contains(string(body), `"status"`) {
		t.Fatalf("unexpected doctor status=%d body=%s", resp.StatusCode, body)
	}
}
