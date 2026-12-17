// Package recipes generates starter kaptanto.yaml configurations.
package recipes

import (
	"fmt"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// Recipe describes one starter template.
type Recipe struct {
	Name        string
	Description string
	EnvVars     []string
	NextSteps   string
}

var all = []Recipe{
	{
		Name:        "local-webhook",
		Description: "Run a local SSE pipeline with admin tap; forward changes to localhost with `kaptanto listen`.",
		EnvVars:     []string{"KAPTANTO_AUTH_TOKEN"},
		NextSteps: "export KAPTANTO_AUTH_TOKEN=dev-token\n" +
			"kaptanto --config kaptanto.yaml\n" +
			"# in another terminal:\n" +
			"kaptanto listen --tap http://127.0.0.1:7656 --token dev-token --consumer dev --forward http://localhost:3000/webhooks --secret dev-secret",
	},
	{
		Name:        "slack-on-paid",
		Description: "Send one debounced Slack message when an order transitions to paid.",
		EnvVars:     []string{"SLACK_WEBHOOK_URL"},
		NextSteps: "export SLACK_WEBHOOK_URL=https://hooks.slack.com/services/...\n" +
			"kaptanto --config kaptanto.yaml",
	},
	{
		Name:        "audit-trail",
		Description: "Long-retention stdout pipeline with admin API for rewind/replay/verify.",
		NextSteps: "kaptanto --config kaptanto.yaml\n" +
			"# in another terminal:\n" +
			"kaptanto verify --url http://127.0.0.1:7656 --token dev-token\n" +
			"kaptanto rewind --url http://127.0.0.1:7656 --token dev-token --table public.orders --at 10m",
	},
	{
		Name:        "mcp-agent",
		Description: "Run as an MCP server so agents can watch changes with wait_for_change.",
		EnvVars:     []string{"MCP_API_KEY"},
		NextSteps: "export MCP_API_KEY=change-me\n" +
			"kaptanto --config kaptanto.yaml --insecure\n" +
			"# MCP endpoint: http://127.0.0.1:7655/ (Authorization: Bearer $MCP_API_KEY)",
	},
}

// List returns the available recipes sorted by name.
func List() []Recipe {
	out := append([]Recipe(nil), all...)
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Get finds a recipe by name.
func Get(name string) (Recipe, bool) {
	for _, r := range all {
		if r.Name == name {
			return r, true
		}
	}
	return Recipe{}, false
}

// Generate renders kaptanto.yaml and an optional .env.example for recipe.
func Generate(source string, tables []string, name string) (configYAML []byte, envExample string, recipe Recipe, err error) {
	recipe, ok := Get(name)
	if !ok {
		var names []string
		for _, r := range List() {
			names = append(names, r.Name)
		}
		return nil, "", Recipe{}, fmt.Errorf("unknown recipe %q (available: %s)", name, strings.Join(names, ", "))
	}
	if strings.TrimSpace(source) == "" {
		return nil, "", Recipe{}, fmt.Errorf("source is required")
	}
	if len(tables) == 0 {
		return nil, "", Recipe{}, fmt.Errorf("at least one table is required")
	}
	tableMap := make(map[string]any, len(tables))
	for _, t := range tables {
		tableMap[t] = map[string]any{}
	}
	cfg := map[string]any{
		"source":   source,
		"tables":   tableMap,
		"data-dir": "./data",
		"admin": map[string]any{
			"addr": "127.0.0.1:7656",
		},
	}

	switch name {
	case "local-webhook":
		cfg["output"] = "sse"
		cfg["port"] = 7654
		cfg["insecure"] = true
		cfg["retention"] = "24h"
	case "slack-on-paid":
		cfg["output"] = "none"
		cfg["insecure"] = true
		cfg["retention"] = "24h"
		cfg["actions"] = []map[string]any{{
			"name": "order-paid",
			"type": "slack",
			"params": map[string]any{
				"webhook-url": "${SLACK_WEBHOOK_URL}",
			},
			"match": map[string]any{
				"operations": []string{"update"},
				"changed":    []string{"status"},
				"where":      "status = 'paid'",
			},
			"debounce": "30s",
			"max-wait": "2m",
		}}
	case "audit-trail":
		cfg["output"] = "stdout"
		cfg["insecure"] = true
		cfg["retention"] = "168h"
		cfg["metrics-addr"] = "127.0.0.1:7657"
	case "mcp-agent":
		cfg["output"] = "none"
		cfg["insecure"] = true
		cfg["mcp"] = map[string]any{
			"enabled": true,
			"port":    7655,
			"api-keys": []map[string]any{{
				"name": "agent",
				"key":  "${MCP_API_KEY}",
			}},
		}
	}
	b, err := yaml.Marshal(cfg)
	if err != nil {
		return nil, "", recipe, err
	}
	var env strings.Builder
	env.WriteString("# Copy values into your environment (e.g. `set -a; source .env.example; set +a`).\n")
	if name == "local-webhook" {
		if !contains(recipe.EnvVars, "KAPTANTO_AUTH_TOKEN") {
			env.WriteString("KAPTANTO_AUTH_TOKEN=dev-token\n")
		}
	}
	for _, v := range recipe.EnvVars {
		env.WriteString(v + "=\n")
	}
	return b, env.String(), recipe, nil
}

func contains(xs []string, v string) bool {
	for _, x := range xs {
		if x == v {
			return true
		}
	}
	return false
}
