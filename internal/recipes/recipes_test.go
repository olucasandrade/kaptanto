package recipes

import (
	"strings"
	"testing"

	"github.com/olucasandrade/kaptanto/internal/config"
)

func TestGenerateAllRecipesValidate(t *testing.T) {
	for _, r := range List() {
		cfgYAML, env, rec, err := Generate("postgres://u:p@localhost:5432/db", []string{"public.orders", "public.users"}, r.Name)
		if err != nil {
			t.Fatalf("recipe %s: %v", r.Name, err)
		}
		if rec.Name != r.Name || !strings.Contains(env, "=") && len(r.EnvVars) > 0 {
			t.Fatalf("recipe %s metadata mismatch", r.Name)
		}
		cfg, err := config.ParseYAML(cfgYAML)
		if err != nil {
			t.Fatalf("recipe %s yaml: %v", r.Name, err)
		}
		if cfg.Source == "" || len(cfg.Tables) != 2 || cfg.Admin.Addr != "127.0.0.1:7656" {
			t.Fatalf("recipe %s missing base fields: %+v", r.Name, cfg)
		}
		switch r.Name {
		case "local-webhook":
			if cfg.Output != "sse" || cfg.Port != 7654 {
				t.Fatalf("local-webhook config: %+v", cfg)
			}
		case "slack-on-paid":
			if len(cfg.Actions) != 1 || cfg.Actions[0].Debounce != "30s" || cfg.Actions[0].Match.Changed[0] != "status" {
				t.Fatalf("slack recipe: %+v", cfg.Actions)
			}
			if cfg.Actions[0].Params["webhook-url"] != "${SLACK_WEBHOOK_URL}" {
				t.Fatalf("expected env ref param, got %v", cfg.Actions[0].Params)
			}
		case "mcp-agent":
			if !cfg.MCP.Enabled || len(cfg.MCP.APIKeys) != 1 || !strings.HasPrefix(cfg.MCP.APIKeys[0].Key, "${") {
				t.Fatalf("mcp recipe: %+v", cfg.MCP)
			}
		case "audit-trail":
			if cfg.Retention != "168h" || cfg.MetricsAddr == "" {
				t.Fatalf("audit-trail recipe: %+v", cfg)
			}
		}
	}
	if _, _, _, err := Generate("postgres://x", []string{"t"}, "nope"); err == nil {
		t.Fatal("expected unknown recipe error")
	}
	if _, _, _, err := Generate("", []string{"t"}, "local-webhook"); err == nil {
		t.Fatal("expected source required")
	}
}
