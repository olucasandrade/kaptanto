package listen

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/olucasandrade/kaptanto/internal/event"
)

func sampleRaw(id byte, table string, v int) []byte {
	var b [16]byte
	b[15] = id
	ev := event.ChangeEvent{
		ID:             ulid.ULID(b),
		IdempotencyKey: fmt.Sprintf("src:%s:1:update:lsn%d", table, id),
		Timestamp:      time.Now().UTC(),
		Operation:      event.OpUpdate,
		Schema:         "public",
		Table:          table,
		Key:            []byte(`{"id":1}`),
		After:          []byte(fmt.Sprintf(`{"id":1,"v":%d}`, v)),
	}
	raw, _ := json.Marshal(ev)
	return raw
}

func TestSSESource_ReadsEventsAndSendsAuth(t *testing.T) {
	var gotPath, gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.RequestURI()
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "text/event-stream")
		fl, _ := w.(http.Flusher)
		raw := sampleRaw(1, "orders", 1)
		_, _ = fmt.Fprintf(w, "id: %s\ndata: %s\n\n", "1", string(raw))
		if fl != nil {
			fl.Flush()
		}
		_, _ = fmt.Fprintf(w, ": ping\n\n")
	}))
	defer srv.Close()
	src := &SSESource{
		HTTPClient: srv.Client(),
		URL:        srv.URL + "/admin/v1/stream",
		Token:      "tok",
		Params:     map[string]string{"consumer": "dev", "tables": "public.orders"},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var got []Record
	err := src.Run(ctx, func(rec Record) error {
		got = append(got, rec)
		return nil
	})
	if err != nil && err != context.DeadlineExceeded {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Event.Table != "orders" {
		t.Fatalf("expected 1 event, got %d", len(got))
	}
	if gotAuth != "Bearer tok" || !strings.Contains(gotPath, "consumer=dev") || !strings.Contains(gotPath, "tables=public.orders") {
		t.Fatalf("unexpected request auth=%q path=%q", gotAuth, gotPath)
	}
}

func TestForwarder_SignRetryStoreReplay(t *testing.T) {
	var calls atomic.Int32
	var lastSig, lastIdem, lastBody string
	received := make(chan struct{}, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if n == 1 {
			w.WriteHeader(500)
			_, _ = w.Write([]byte("boom"))
			return
		}
		lastSig = r.Header.Get("X-Kaptanto-Signature")
		lastIdem = r.Header.Get("X-Kaptanto-Idempotency-Key")
		buf := make([]byte, r.ContentLength)
		_, _ = r.Body.Read(buf)
		lastBody = string(buf)
		w.WriteHeader(200)
		_, _ = w.Write([]byte("ok"))
		select {
		case received <- struct{}{}:
		default:
		}
	}))
	defer srv.Close()

	store, err := OpenStore(filepath.Join(t.TempDir(), "listen.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	raw := sampleRaw(2, "orders", 2)
	rec, err := ParseRecord(raw)
	if err != nil {
		t.Fatal(err)
	}
	fwd := &Forwarder{URL: srv.URL + "/hook", Secret: "s3cr3t", Client: srv.Client(), Store: store, MaxAttempts: 3, Backoff: time.Millisecond}
	res := fwd.Deliver(context.Background(), rec)
	if !res.OK || res.Attempts != 2 || res.StatusCode != 200 {
		t.Fatalf("expected retry success after 2 attempts: %+v", res)
	}
	if lastIdem == "" || lastSig == "" || lastBody != string(raw) {
		t.Fatalf("headers/body missing: sig=%q idem=%q body=%q", lastSig, lastIdem, lastBody)
	}
	// Verify signature independently.
	var ts int64
	var sigHex string
	_, _ = fmt.Sscanf(lastSig, "t=%d,v1=%s", &ts, &sigHex)
	mac := hmac.New(sha256.New, []byte("s3cr3t"))
	_, _ = fmt.Fprintf(mac, "%d.%s", ts, lastBody)
	if hex.EncodeToString(mac.Sum(nil)) != sigHex {
		t.Fatalf("signature mismatch: %q", lastSig)
	}
	list, err := store.List(context.Background(), 10)
	if err != nil || len(list) != 1 || list[0].ID != res.ID {
		t.Fatalf("store list mismatch: %v %+v", err, list)
	}
	// Replay records a second row with same event.
	rep, err := fwd.Replay(context.Background(), store, res.ID)
	if err != nil || !rep.OK {
		t.Fatalf("replay: %v %+v", err, rep)
	}
	list, _ = store.List(context.Background(), 10)
	if len(list) != 2 {
		t.Fatalf("expected 2 delivery rows after replay, got %d", len(list))
	}
	got, err := store.Get(context.Background(), res.ID)
	if err != nil || string(got.RequestBody) != string(raw) {
		t.Fatalf("get stored payload mismatch: %v", err)
	}
}

func TestRenderer_PlainAndTUI(t *testing.T) {
	var buf strings.Builder
	r := NewRenderer(&buf, false)
	r.Add(DeliveryRecord{ID: "0123456789abcdef", EventID: "evt123456789", Table: "public.orders", Operation: "insert", StatusCode: 200, OK: true, Attempts: 1})
	if !strings.Contains(buf.String(), "public.orders") || !strings.Contains(buf.String(), "200") {
		t.Fatalf("plain renderer output: %s", buf.String())
	}
	buf.Reset()
	rt := NewRenderer(&buf, true)
	rt.Add(DeliveryRecord{ID: "0123456789abcdef", EventID: "evt", Table: "t", Operation: "insert", OK: false, Error: "HTTP 500"})
	if !strings.Contains(buf.String(), "kaptanto listen") || !strings.Contains(buf.String(), "HTTP 500") {
		t.Fatalf("tui renderer output: %s", buf.String())
	}
	if len(RedactHeaders(map[string]string{"Authorization": "Bearer x", "X-Ok": "1"})) != 2 || RedactHeaders(map[string]string{"Authorization": "Bearer x"})["Authorization"] != "REDACTED" {
		t.Fatal("expected header redaction")
	}
}
