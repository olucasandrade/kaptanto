package action

import (
	"fmt"
	"net/url"
	"strings"

	"github.com/olucasandrade/kaptanto/internal/config"
)

// grokBotType posts one raw ChangeEvent to a Grok Bot routine webhook. The
// routine key is sent as a Bearer token; Kaptanto's deterministic idempotency
// key is also included in the standard webhook header for downstream deduping.
type grokBotType struct{}

func init() { DefaultRegistry.Register(&grokBotType{}) }

func (*grokBotType) Name() string { return "grokbot" }

func (*grokBotType) ParamSpec() map[string]ParamSpec {
	return map[string]ParamSpec{
		"webhook-url": {
			Required:    true,
			Secret:      true,
			Description: "Grok Bot routine webhook URL",
		},
		"key": {
			Required:    true,
			Secret:      true,
			Description: "Grok Bot routine webhook key (sent as Bearer token)",
		},
	}
}

func (*grokBotType) PinsBatch() bool               { return true }
func (*grokBotType) ComputedAuthHeaders() []string { return []string{"Authorization"} }

func (*grokBotType) Build(p ResolvedParams) (config.WebhookSinkConfig, config.TransformConfig, error) {
	webhookURL := strings.TrimSpace(p["webhook-url"])
	u, err := url.Parse(webhookURL)
	loopbackHTTP := u != nil && u.Scheme == "http" && (u.Hostname() == "127.0.0.1" || u.Hostname() == "localhost" || u.Hostname() == "::1")
	if err != nil || u.Host == "" || u.User != nil || (u.Scheme != "https" && !loopbackHTTP) {
		return config.WebhookSinkConfig{}, config.TransformConfig{}, fmt.Errorf("grokbot: webhook-url must be an absolute HTTPS URL without user info (HTTP is allowed only for loopback development)")
	}

	return config.WebhookSinkConfig{
		URL:    webhookURL,
		Method: "POST",
		Headers: map[string]string{
			"Content-Type":  "application/json",
			"Authorization": "Bearer " + p["key"],
		},
		Batch: config.WebhookBatch{MaxEvents: 1},
	}, config.TransformConfig{}, nil
}
