package listen

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	awssqs "github.com/aws/aws-sdk-go-v2/service/sqs"
	"github.com/nats-io/nats.go"
	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/sasl/plain"
	"github.com/twmb/franz-go/pkg/sasl/scram"

	"cloud.google.com/go/pubsub/v2"
	"google.golang.org/api/option"

	"github.com/olucasandrade/kaptanto/internal/config"
)

// KafkaSource consumes change events from a Kafka topic.
type KafkaSource struct {
	Cfg   config.KafkaSinkConfig
	Topic string
}

func (s *KafkaSource) Run(ctx context.Context, emit func(Record) error) error {
	topic := strings.TrimSpace(s.Topic)
	if topic == "" {
		if strings.Contains(s.Cfg.TopicTemplate, "{{") {
			return fmt.Errorf("kafka listen requires --topic when topic-template contains variables")
		}
		topic = s.Cfg.TopicTemplate
	}
	opts := []kgo.Opt{
		kgo.SeedBrokers(s.Cfg.BootstrapServers...),
		kgo.ConsumeTopics(topic),
		kgo.ConsumeResetOffset(kgo.NewOffset().AtEnd()),
	}
	switch strings.ToUpper(s.Cfg.SASLMechanism) {
	case "":
	case "PLAIN":
		opts = append(opts, kgo.SASL(plain.Auth{User: s.Cfg.SASLUsername, Pass: s.Cfg.SASLPassword}.AsMechanism()))
	case "SCRAM-SHA-256":
		opts = append(opts, kgo.SASL(scram.Auth{User: s.Cfg.SASLUsername, Pass: s.Cfg.SASLPassword}.AsSha256Mechanism()))
	case "SCRAM-SHA-512":
		opts = append(opts, kgo.SASL(scram.Auth{User: s.Cfg.SASLUsername, Pass: s.Cfg.SASLPassword}.AsSha512Mechanism()))
	default:
		return fmt.Errorf("kafka listen: unsupported SASL mechanism %q", s.Cfg.SASLMechanism)
	}
	if s.Cfg.TLS.CAFile != "" || s.Cfg.TLS.CertFile != "" || s.Cfg.TLS.KeyFile != "" {
		tlsCfg, err := BuildTLSConfig(s.Cfg.TLS.CAFile, s.Cfg.TLS.CertFile, s.Cfg.TLS.KeyFile, false)
		if err != nil {
			return err
		}
		opts = append(opts, kgo.DialTLSConfig(tlsCfg))
	}
	client, err := kgo.NewClient(opts...)
	if err != nil {
		return err
	}
	defer client.Close()
	for {
		fetches := client.PollFetches(ctx)
		if err := fetches.Err(); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}
		var emitErr error
		fetches.EachRecord(func(r *kgo.Record) {
			if emitErr != nil {
				return
			}
			rec, err := ParseRecord(r.Value)
			if err != nil {
				return
			}
			emitErr = emit(rec)
		})
		if emitErr != nil {
			return emitErr
		}
	}
}

// NATSSource subscribes to a NATS subject.
type NATSSource struct {
	Cfg     config.NATSSinkConfig
	Subject string
}

func (s *NATSSource) Run(ctx context.Context, emit func(Record) error) error {
	subject := strings.TrimSpace(s.Subject)
	if subject == "" {
		if strings.Contains(s.Cfg.SubjectTemplate, "{{") {
			subject = ">"
		} else {
			subject = s.Cfg.SubjectTemplate
		}
	}
	opts := []nats.Option{
		nats.Name("kaptanto-listen"),
		nats.MaxReconnects(-1),
		nats.ReconnectWait(2 * time.Second),
		nats.Timeout(5 * time.Second),
	}
	if s.Cfg.TLS.CAFile != "" {
		opts = append(opts, nats.RootCAs(s.Cfg.TLS.CAFile))
	}
	if s.Cfg.TLS.CertFile != "" && s.Cfg.TLS.KeyFile != "" {
		opts = append(opts, nats.ClientCert(s.Cfg.TLS.CertFile, s.Cfg.TLS.KeyFile))
	}
	nc, err := nats.Connect(s.Cfg.URL, opts...)
	if err != nil {
		return err
	}
	defer nc.Close()
	msgs := make(chan Record, 64)
	sub, err := nc.Subscribe(subject, func(m *nats.Msg) {
		rec, err := ParseRecord(m.Data)
		if err != nil {
			return
		}
		select {
		case msgs <- rec:
		case <-ctx.Done():
		}
	})
	if err != nil {
		return err
	}
	defer func() { _ = sub.Unsubscribe() }()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case rec := <-msgs:
			if err := emit(rec); err != nil {
				return err
			}
		}
	}
}

// RabbitMQSource consumes from a RabbitMQ queue.
type RabbitMQSource struct {
	Cfg   config.RabbitMQSinkConfig
	Queue string
}

func (s *RabbitMQSource) Run(ctx context.Context, emit func(Record) error) error {
	queue := s.Queue
	if queue == "" {
		queue = "kaptanto-listen"
	}
	var conn *amqp.Connection
	var err error
	if s.Cfg.TLS.CAFile != "" || s.Cfg.TLS.CertFile != "" || s.Cfg.TLS.KeyFile != "" {
		tlsCfg, terr := BuildTLSConfig(s.Cfg.TLS.CAFile, s.Cfg.TLS.CertFile, s.Cfg.TLS.KeyFile, false)
		if terr != nil {
			return terr
		}
		conn, err = amqp.DialTLS(s.Cfg.URL, tlsCfg)
	} else {
		conn, err = amqp.Dial(s.Cfg.URL)
	}
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	ch, err := conn.Channel()
	if err != nil {
		return err
	}
	defer func() { _ = ch.Close() }()
	deliveries, err := ch.Consume(queue, "kaptanto-listen", true, false, false, false, nil)
	if err != nil {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case d, ok := <-deliveries:
			if !ok {
				return fmt.Errorf("rabbitmq listen: deliveries channel closed")
			}
			rec, err := ParseRecord(d.Body)
			if err != nil {
				continue
			}
			if err := emit(rec); err != nil {
				return err
			}
		}
	}
}

// SQSSource long-polls an SQS queue for change events.
type SQSSource struct {
	Cfg config.SQSSinkConfig
}

func (s *SQSSource) Run(ctx context.Context, emit func(Record) error) error {
	loadOpts := []func(*awsconfig.LoadOptions) error{awsconfig.WithRegion(s.Cfg.Region)}
	if s.Cfg.AccessKeyID != "" && s.Cfg.SecretAccessKey != "" {
		loadOpts = append(loadOpts, awsconfig.WithCredentialsProvider(credentials.NewStaticCredentialsProvider(s.Cfg.AccessKeyID, s.Cfg.SecretAccessKey, "")))
	}
	awsCfg, err := awsconfig.LoadDefaultConfig(ctx, loadOpts...)
	if err != nil {
		return err
	}
	client := awssqs.NewFromConfig(awsCfg)
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		out, err := client.ReceiveMessage(ctx, &awssqs.ReceiveMessageInput{
			QueueUrl:            aws.String(s.Cfg.QueueURL),
			MaxNumberOfMessages: 10,
			WaitTimeSeconds:     20,
		})
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}
		for _, msg := range out.Messages {
			if msg.Body == nil {
				continue
			}
			rec, err := ParseRecord([]byte(*msg.Body))
			if err == nil {
				if err := emit(rec); err != nil {
					return err
				}
			}
			if msg.ReceiptHandle != nil {
				_, _ = client.DeleteMessage(ctx, &awssqs.DeleteMessageInput{QueueUrl: aws.String(s.Cfg.QueueURL), ReceiptHandle: msg.ReceiptHandle})
			}
		}
	}
}

// PubSubSource pulls change events from a Pub/Sub subscription.
type PubSubSource struct {
	Cfg          config.PubSubSinkConfig
	Subscription string
}

func (s *PubSubSource) Run(ctx context.Context, emit func(Record) error) error {
	if strings.TrimSpace(s.Subscription) == "" {
		return fmt.Errorf("pubsub listen requires --subscription")
	}
	var opts []option.ClientOption
	if s.Cfg.CredentialsFile != "" {
		//nolint:staticcheck // SA1019: parity with pubsub sink credentials-file support
		opts = append(opts, option.WithCredentialsFile(s.Cfg.CredentialsFile))
	}
	client, err := pubsub.NewClient(ctx, s.Cfg.ProjectID, opts...)
	if err != nil {
		return err
	}
	defer func() { _ = client.Close() }()
	sub := client.Subscriber(s.Subscription)
	var emitErr error
	err = sub.Receive(ctx, func(_ context.Context, m *pubsub.Message) {
		if emitErr != nil {
			m.Nack()
			return
		}
		rec, perr := ParseRecord(m.Data)
		if perr != nil {
			m.Ack()
			return
		}
		if eerr := emit(rec); eerr != nil {
			emitErr = eerr
			m.Nack()
			return
		}
		m.Ack()
	})
	if emitErr != nil {
		return emitErr
	}
	return err
}
