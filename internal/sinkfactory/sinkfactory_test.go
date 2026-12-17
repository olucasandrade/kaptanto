package sinkfactory

import (
	"io"
	"testing"

	"github.com/olucasandrade/kaptanto/internal/config"
	"github.com/olucasandrade/kaptanto/internal/observability"
)

func TestPrimaryTargets(t *testing.T) {
	if _, err := BuildPrimary(nil, nil); err == nil {
		t.Fatal("nil config accepted")
	}
	for _, kind := range []string{"sse", "grpc", "none", "invalid", "webhook", "kafka", "sqs", "pubsub", "rabbitmq", "nats", "vector"} {
		if target, err := BuildPrimary(&config.Config{Output: kind}, nil); err == nil || target != nil {
			t.Errorf("accepted unconfigured %s", kind)
		}
	}
	cfg := &config.Config{}
	cfg.Sinks.Webhook = &config.WebhookSinkConfig{URL: "https://example.org/hook"}
	cfg.Sinks.Kafka = &config.KafkaSinkConfig{BootstrapServers: []string{"127.0.0.1:1"}}
	for _, kind := range []string{"stdout", "webhook", "kafka"} {
		cfg.Output = kind
		target, err := BuildPrimaryWithWriter(cfg, observability.NewKaptantoMetrics(), io.Discard)
		if err != nil {
			t.Fatalf("%s: %v", kind, err)
		}
		if target.Consumer == nil || target.Close == nil {
			t.Fatalf("incomplete %s target", kind)
		}
		target.Close()
	}
}
