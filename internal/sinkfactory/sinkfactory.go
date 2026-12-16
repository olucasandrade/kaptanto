// Package sinkfactory constructs router.Consumer instances for the configured
// primary output. It is shared by the live pipeline wiring and admin replay
// jobs so replay delivers through exactly the same sink implementation.
package sinkfactory

import (
	"fmt"
	"io"
	"os"

	"github.com/olucasandrade/kaptanto/internal/config"
	"github.com/olucasandrade/kaptanto/internal/observability"
	kafkasink "github.com/olucasandrade/kaptanto/internal/output/kafka"
	natssink "github.com/olucasandrade/kaptanto/internal/output/nats"
	pubsubsink "github.com/olucasandrade/kaptanto/internal/output/pubsub"
	rabbitmqsink "github.com/olucasandrade/kaptanto/internal/output/rabbitmq"
	sqssink "github.com/olucasandrade/kaptanto/internal/output/sqs"
	"github.com/olucasandrade/kaptanto/internal/output/stdout"
	vectorsink "github.com/olucasandrade/kaptanto/internal/output/vector"
	webhooksink "github.com/olucasandrade/kaptanto/internal/output/webhook"
	"github.com/olucasandrade/kaptanto/internal/router"
)

// ConsumerTarget is a replayable consumer built from config.
type ConsumerTarget struct {
	Consumer router.Consumer
	Close    func()
}

// BuildPrimary builds the primary output as a router.Consumer when that output
// is consumer-shaped. Server outputs (sse, grpc) and "none" return an error.
// stdout writes to os.Stdout.
func BuildPrimary(cfg *config.Config, m *observability.KaptantoMetrics) (*ConsumerTarget, error) {
	return BuildPrimaryWithWriter(cfg, m, os.Stdout)
}

// BuildPrimaryWithWriter is BuildPrimary with an injectable stdout writer.
//nolint:gocyclo // one branch per output sink kind
func BuildPrimaryWithWriter(cfg *config.Config, m *observability.KaptantoMetrics, stdoutW io.Writer) (*ConsumerTarget, error) {
	if cfg == nil {
		return nil, fmt.Errorf("sinkfactory: nil config")
	}
	noop := func() {}
	switch cfg.Output {
	case "stdout":
		w := stdout.NewStdoutWriter(stdoutW)
		if m != nil {
			w.SetMetrics(m)
		}
		return &ConsumerTarget{Consumer: w, Close: noop}, nil
	case "webhook":
		if cfg.Sinks.Webhook == nil {
			return nil, fmt.Errorf("output webhook requires a sinks.webhook block")
		}
		c, err := webhooksink.NewWebhookSinkConsumer("webhook", *cfg.Sinks.Webhook)
		if err != nil {
			return nil, fmt.Errorf("webhook sink: %w", err)
		}
		if m != nil {
			c.SetMetrics(m)
		}
		return &ConsumerTarget{Consumer: c, Close: c.Close}, nil
	case "kafka":
		if cfg.Sinks.Kafka == nil {
			return nil, fmt.Errorf("output kafka requires a sinks.kafka block")
		}
		c, err := kafkasink.NewKafkaSinkConsumer("kafka", *cfg.Sinks.Kafka)
		if err != nil {
			return nil, fmt.Errorf("kafka sink: %w", err)
		}
		if m != nil {
			c.SetMetrics(m)
		}
		return &ConsumerTarget{Consumer: c, Close: c.Close}, nil
	case "nats":
		if cfg.Sinks.NATS == nil {
			return nil, fmt.Errorf("output nats requires a sinks.nats block")
		}
		c, err := natssink.NewNATSSinkConsumer("nats", *cfg.Sinks.NATS)
		if err != nil {
			return nil, fmt.Errorf("nats sink: %w", err)
		}
		if m != nil {
			c.SetMetrics(m)
		}
		return &ConsumerTarget{Consumer: c, Close: c.Close}, nil
	case "sqs":
		if cfg.Sinks.SQS == nil {
			return nil, fmt.Errorf("output sqs requires a sinks.sqs block")
		}
		c, err := sqssink.NewSQSSinkConsumer("sqs", *cfg.Sinks.SQS)
		if err != nil {
			return nil, fmt.Errorf("sqs sink: %w", err)
		}
		if m != nil {
			c.SetMetrics(m)
		}
		return &ConsumerTarget{Consumer: c, Close: c.Close}, nil
	case "pubsub":
		if cfg.Sinks.PubSub == nil {
			return nil, fmt.Errorf("output pubsub requires a sinks.pubsub block")
		}
		c, err := pubsubsink.NewPubSubSinkConsumer("pubsub", *cfg.Sinks.PubSub)
		if err != nil {
			return nil, fmt.Errorf("pubsub sink: %w", err)
		}
		if m != nil {
			c.SetMetrics(m)
		}
		return &ConsumerTarget{Consumer: c, Close: c.Close}, nil
	case "rabbitmq":
		if cfg.Sinks.RabbitMQ == nil {
			return nil, fmt.Errorf("output rabbitmq requires a sinks.rabbitmq block")
		}
		c, err := rabbitmqsink.NewRabbitMQSinkConsumer("rabbitmq", *cfg.Sinks.RabbitMQ)
		if err != nil {
			return nil, fmt.Errorf("rabbitmq sink: %w", err)
		}
		if m != nil {
			c.SetMetrics(m)
		}
		return &ConsumerTarget{Consumer: c, Close: c.Close}, nil
	case "vector":
		if cfg.Sinks.Vector == nil {
			return nil, fmt.Errorf("output vector requires a sinks.vector block")
		}
		c, err := vectorsink.NewVectorSinkConsumer("vector", *cfg.Sinks.Vector, cfg.DataDir)
		if err != nil {
			return nil, fmt.Errorf("vector sink: %w", err)
		}
		if m != nil {
			c.SetMetrics(m)
		}
		return &ConsumerTarget{Consumer: c, Close: c.Close}, nil
	case "sse", "grpc", "none":
		return nil, fmt.Errorf("output %q is not a replayable consumer target; use action targets instead", cfg.Output)
	default:
		return nil, fmt.Errorf("unknown output mode %q", cfg.Output)
	}
}
