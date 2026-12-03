package action_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/olucasandrade/kaptanto/internal/action"
	"github.com/olucasandrade/kaptanto/internal/config"
	"github.com/olucasandrade/kaptanto/internal/observability"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGrokBot_GoldenRequest(t *testing.T) {
	var gotAuth, gotIdempotency string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotIdempotency = r.Header.Get("X-Kaptanto-Idempotency-Key")
		require.NoError(t, json.NewDecoder(r.Body).Decode(&gotBody))
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()
	t.Setenv("GROKBOT_WEBHOOK_URL", srv.URL)
	t.Setenv("GROKBOT_WEBHOOK_KEY", "routine-secret")

	reg := action.NewRegistry()
	reg.Register(action.DefaultRegistry.Lookup("grokbot"))
	consumers, err := action.BuildConsumersWithRegistry(&config.Config{Actions: []config.ActionConfig{{
		Name: "agent-routine",
		Type: "grokbot",
		Params: map[string]string{
			"webhook-url": "${GROKBOT_WEBHOOK_URL}",
			"key":         "${GROKBOT_WEBHOOK_KEY}",
		},
	}}}, observability.NewKaptantoMetrics(), reg)
	require.NoError(t, err)
	require.Len(t, consumers, 1)
	require.NoError(t, flushBot(t, consumers[0]))

	assert.Equal(t, "Bearer routine-secret", gotAuth)
	assert.Equal(t, "pg:public.orders:42:insert:0/1234", gotIdempotency)
	assert.Equal(t, "orders", gotBody["table"])
}

func TestGrokBot_ConfigurationRules(t *testing.T) {
	typ := action.DefaultRegistry.Lookup("grokbot")
	require.NotNil(t, typ)
	assert.True(t, typ.PinsBatch())
	assert.Equal(t, []string{"Authorization"}, typ.ComputedAuthHeaders())

	_, _, err := typ.Build(action.ResolvedParams{"webhook-url": "http://insecure.example.com", "key": "secret"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "HTTPS")

	reg := action.NewRegistry()
	reg.Register(typ)
	t.Setenv("GROKBOT_WEBHOOK_URL", "https://example.com/routine")
	_, err = action.BuildConsumersWithRegistry(&config.Config{Actions: []config.ActionConfig{{
		Name: "literal-key", Type: "grokbot", Params: map[string]string{
			"webhook-url": "${GROKBOT_WEBHOOK_URL}", "key": "literal-secret",
		},
	}}}, observability.NewKaptantoMetrics(), reg)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "secret")
}
