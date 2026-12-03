package action

import (
	"fmt"
	"net/url"
	"strings"

	"github.com/olucasandrade/kaptanto/internal/config"
)

// openBotType targets the local OpenBot companion adapter. The adapter rereads
// OpenBot's rotating loopback URL and bearer token for every delivery. Message
// mode is the default because OpenBot deduplicates clientMessageId for 24 hours;
// routine mode is available when a specific routine must be started.
type openBotType struct{}

func init() { DefaultRegistry.Register(&openBotType{}) }

func (*openBotType) Name() string { return "openbot" }

func (*openBotType) ParamSpec() map[string]ParamSpec {
	return map[string]ParamSpec{
		"adapter-url": {
			Required:    true,
			Secret:      true,
			Description: "OpenBot companion adapter base URL",
		},
		"relay-token": {
			Required:    true,
			Secret:      true,
			Description: "Shared bearer token for the OpenBot companion adapter",
		},
		"agent-id": {
			Required:    true,
			Description: "OpenBot agent ID with Local scripts enabled",
		},
		"routine-id": {
			Required:    false,
			Description: "Optional OpenBot routine ID; omit to use retry-safe agent messages",
		},
	}
}

func (*openBotType) PinsBatch() bool               { return true }
func (*openBotType) ComputedAuthHeaders() []string { return []string{"Authorization"} }

func (*openBotType) Build(p ResolvedParams) (config.WebhookSinkConfig, config.TransformConfig, error) {
	adapterURL := strings.TrimRight(strings.TrimSpace(p["adapter-url"]), "/")
	u, err := url.Parse(adapterURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || strings.ContainsAny(adapterURL, "?#") {
		return config.WebhookSinkConfig{}, config.TransformConfig{}, fmt.Errorf("openbot: adapter-url must be an absolute HTTP(S) URL without user info, query, or fragment")
	}
	agentID := strings.TrimSpace(p["agent-id"])
	if agentID == "" {
		return config.WebhookSinkConfig{}, config.TransformConfig{}, fmt.Errorf("openbot: agent-id must not be empty")
	}

	path := "/v1/local/agents/" + url.PathEscape(agentID) + "/messages"
	if routineID := strings.TrimSpace(p["routine-id"]); routineID != "" {
		path = "/v1/local/agents/" + url.PathEscape(agentID) + "/routines/" + url.PathEscape(routineID) + "/run"
	}

	return config.WebhookSinkConfig{
		URL:    adapterURL + path,
		Method: "POST",
		Headers: map[string]string{
			"Content-Type":  "application/json",
			"Authorization": "Bearer " + p["relay-token"],
		},
		Batch: config.WebhookBatch{MaxEvents: 1},
	}, config.TransformConfig{}, nil
}
