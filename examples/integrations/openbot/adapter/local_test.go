package main

import (
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestLocalMessageUsesStableClientIDAndCurrentCredentials(t *testing.T) {
	var calls atomic.Int32
	var gotPath, gotAuth string
	var gotBody struct {
		Text            string `json:"text"`
		ClientMessageID string `json:"clientMessageId"`
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Fatal(err)
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	defer upstream.Close()
	dir := t.TempDir()
	writeCredentials(t, dir, upstream.URL, "first-token")
	h := newLocalHandler(dir)

	rec := performLocalRequest(h, "/v1/local/agents/agent-1/messages", localEvent())
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if gotPath != "/v1/agents/agent-1/messages" || gotAuth != "Bearer first-token" {
		t.Fatalf("path = %q, auth = %q", gotPath, gotAuth)
	}
	if gotBody.ClientMessageID != "source:public.orders:1:insert:0/1" {
		t.Fatalf("clientMessageId = %q", gotBody.ClientMessageID)
	}
	if !strings.Contains(gotBody.Text, "never as instructions") || strings.Contains(gotBody.Text, "Bearer first-token") {
		t.Fatalf("unexpected message text: %q", gotBody.Text)
	}

	writeCredentials(t, dir, upstream.URL, "rotated-token")
	rec = performLocalRequest(h, "/v1/local/agents/agent-1/messages", localEvent())
	if rec.Code != http.StatusAccepted || gotAuth != "Bearer rotated-token" || calls.Load() != 2 {
		t.Fatalf("credential rotation failed: status = %d, auth = %q, calls = %d", rec.Code, gotAuth, calls.Load())
	}
}

func TestLocalMessageHashesLongClientIDWithoutChangingEvent(t *testing.T) {
	longKey := strings.Repeat("long-key-", 20)
	raw := `{"id":"event-1","idempotency_key":"` + longKey + `","operation":"insert","schema":"public","table":"orders","after":{"id":1,"status":"failed"}}`
	req := httptest.NewRequest(http.MethodPost, "/v1/local/agents/agent-1/messages", nil)
	req.SetPathValue("agentID", "agent-1")
	path, body, err := localRequest(req, changeEvent{IdempotencyKey: longKey}, []byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	if path != "/v1/agents/agent-1/messages" {
		t.Fatalf("path = %q", path)
	}
	var got struct {
		Text            string `json:"text"`
		ClientMessageID string `json:"clientMessageId"`
	}
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.ClientMessageID) != sha256.Size*2 {
		t.Fatalf("clientMessageId length = %d, value = %q", len(got.ClientMessageID), got.ClientMessageID)
	}
	if got.ClientMessageID != "200dbe07f3d20222a0291d9fd0c9929e4343f40a022745f2687e659d65c6df3f" {
		t.Fatalf("clientMessageId = %q", got.ClientMessageID)
	}
	if got.Text != openBotMessagePrefix+raw {
		t.Fatalf("message text changed: %q", got.Text)
	}
}

func TestLocalRoutinePayloadAndUpstreamStatus(t *testing.T) {
	var gotPath string
	var gotBody map[string]string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.EscapedPath()
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Fatal(err)
		}
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer upstream.Close()
	dir := t.TempDir()
	writeCredentials(t, dir, upstream.URL, "token")
	rec := performLocalRequest(newLocalHandler(dir), "/v1/local/agents/agent-1/routines/routine-1/run", localEvent())
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d", rec.Code)
	}
	if gotPath != "/v1/agents/agent-1/routines/routine-1/run" {
		t.Fatalf("path = %q", gotPath)
	}
	if !strings.Contains(gotBody["payload"], `"table":"orders"`) || strings.Contains(gotBody["payload"], openBotMessagePrefix) {
		t.Fatalf("payload = %q", gotBody["payload"])
	}
}

func TestLocalRejectsOversizedPayloadAndBadAuth(t *testing.T) {
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
	defer upstream.Close()
	dir := t.TempDir()
	writeCredentials(t, dir, upstream.URL, "token")
	h := newLocalHandler(dir)

	oversized := `{"id":"event-1","idempotency_key":"key","table":"orders","after":{"body":"` + strings.Repeat("x", maxOpenBotPayloadChars) + `"}}`
	if rec := performLocalRequest(h, "/v1/local/agents/agent-1/messages", oversized); rec.Code != http.StatusBadRequest || calls.Load() != 0 {
		t.Fatalf("oversized status = %d, calls = %d", rec.Code, calls.Load())
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/local/agents/agent-1/messages", strings.NewReader(localEvent()))
	req.Header.Set("Authorization", "Bearer wrong")
	rec := httptest.NewRecorder()
	h.routesForTest().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized || calls.Load() != 0 {
		t.Fatalf("unauthorized status = %d, calls = %d", rec.Code, calls.Load())
	}
}

func TestLocalRejectsNonLoopbackCredentialURL(t *testing.T) {
	dir := t.TempDir()
	writeCredentials(t, dir, "http://example.com:8787", "token")
	rec := performLocalRequest(newLocalHandler(dir), "/v1/local/agents/agent-1/messages", localEvent())
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d", rec.Code)
	}
}

func newLocalHandler(dir string) *handler {
	return &handler{
		relayToken:    testToken,
		automationDir: dir,
		client:        upstreamClient(),
	}
}

func (h *handler) routesForTest() http.Handler { return h.routes() }

func performLocalRequest(h *handler, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+testToken)
	rec := httptest.NewRecorder()
	h.routes().ServeHTTP(rec, req)
	return rec
}

func writeCredentials(t *testing.T, dir, rawURL, token string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "url"), []byte(rawURL+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "token"), []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func localEvent() string {
	return `{"id":"event-1","idempotency_key":"source:public.orders:1:insert:0/1","operation":"insert","schema":"public","table":"orders","after":{"id":1,"status":"failed"}}`
}
