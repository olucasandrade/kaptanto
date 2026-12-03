package action_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/olucasandrade/kaptanto/internal/action"
	"github.com/olucasandrade/kaptanto/internal/config"
	"github.com/olucasandrade/kaptanto/internal/observability"
	"github.com/olucasandrade/kaptanto/internal/router"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOpenBot_MessageGoldenRequest(t *testing.T) {
	var gotPath, gotAuth string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.EscapedPath()
		gotAuth = r.Header.Get("Authorization")
		require.NoError(t, json.NewDecoder(r.Body).Decode(&gotBody))
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()
	t.Setenv("OPENBOT_ADAPTER_URL", srv.URL)
	t.Setenv("OPENBOT_RELAY_TOKEN", "relay-secret")

	consumers, err := action.BuildConsumersWithRegistry(&config.Config{Actions: []config.ActionConfig{{
		Name: "agent-message",
		Type: "openbot",
		Params: map[string]string{
			"adapter-url": "${OPENBOT_ADAPTER_URL}",
			"relay-token": "${OPENBOT_RELAY_TOKEN}",
			"agent-id":    "agent/support",
		},
	}}}, observability.NewKaptantoMetrics(), openBotRegistry())
	require.NoError(t, err)
	require.Len(t, consumers, 1)
	require.NoError(t, flushBot(t, consumers[0]))

	assert.Equal(t, "/v1/local/agents/agent%2Fsupport/messages", gotPath)
	assert.Equal(t, "Bearer relay-secret", gotAuth)
	assert.Equal(t, "pg:public.orders:42:insert:0/1234", gotBody["idempotency_key"])
}

func TestOpenBot_RoutinePathAndPinnedBatch(t *testing.T) {
	typ := action.DefaultRegistry.Lookup("openbot")
	require.NotNil(t, typ)
	assert.True(t, typ.PinsBatch())
	assert.Equal(t, []string{"Authorization"}, typ.ComputedAuthHeaders())

	cfg, _, err := typ.Build(action.ResolvedParams{
		"adapter-url": "http://127.0.0.1:8787/",
		"relay-token": "secret",
		"agent-id":    "agent-1",
		"routine-id":  "routine-1",
	})
	require.NoError(t, err)
	assert.Equal(t, "http://127.0.0.1:8787/v1/local/agents/agent-1/routines/routine-1/run", cfg.URL)
	assert.Equal(t, 1, cfg.Batch.MaxEvents)
}

func TestOpenBot_RejectsInvalidConfigAndLiteralSecrets(t *testing.T) {
	typ := action.DefaultRegistry.Lookup("openbot")
	_, _, err := typ.Build(action.ResolvedParams{"adapter-url": "file:///tmp/openbot", "agent-id": "agent-1"})
	require.Error(t, err)

	_, err = action.BuildConsumersWithRegistry(&config.Config{Actions: []config.ActionConfig{{
		Name: "literal-secret",
		Type: "openbot",
		Params: map[string]string{
			"adapter-url": "http://127.0.0.1:8787",
			"relay-token": "${OPENBOT_RELAY_TOKEN}",
			"agent-id":    "agent-1",
		},
	}}}, observability.NewKaptantoMetrics(), openBotRegistry())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "secret")
}

func TestOpenBot_ResponseClassification(t *testing.T) {
	for _, tc := range []struct {
		status  int
		wantErr bool
	}{
		{http.StatusAccepted, false},
		{http.StatusTooManyRequests, true},
		{http.StatusServiceUnavailable, true},
		{http.StatusBadRequest, true},
	} {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
			}))
			defer srv.Close()
			t.Setenv("OPENBOT_ADAPTER_URL", srv.URL)
			t.Setenv("OPENBOT_RELAY_TOKEN", "relay-secret")
			consumers, err := action.BuildConsumersWithRegistry(&config.Config{Actions: []config.ActionConfig{{
				Name: "agent-message", Type: "openbot", Params: map[string]string{
					"adapter-url": "${OPENBOT_ADAPTER_URL}", "relay-token": "${OPENBOT_RELAY_TOKEN}", "agent-id": "agent-1",
				},
			}}}, observability.NewKaptantoMetrics(), openBotRegistry())
			require.NoError(t, err)
			err = flushBot(t, consumers[0])
			if tc.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func openBotRegistry() *action.Registry {
	reg := action.NewRegistry()
	reg.Register(action.DefaultRegistry.Lookup("openbot"))
	return reg
}

func flushBot(t *testing.T, consumer router.Consumer) error {
	t.Helper()
	entry := testEntry()
	require.NoError(t, consumer.Deliver(context.Background(), entry))
	return consumer.(router.BatchFlusher).FlushBatch(context.Background(), entry.PartitionID)
}
