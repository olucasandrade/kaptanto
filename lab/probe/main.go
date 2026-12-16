// Command probe provides protocol setup/verification helpers and a tiny
// in-memory Pub/Sub emulator for the Kaptanto lab.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func main() {
	if len(os.Args) < 2 {
		log.Fatalf("usage: probe <mongo-init|mongo-seed|mongo-write|kafka-consume|nats-setup|nats-consume|rabbit-setup|rabbit-consume|pubsub-emulator|mcp-wait> [flags]")
	}
	cmd := os.Args[1]
	args := os.Args[2:]
	var err error
	switch cmd {
	case "mongo-init":
		err = mongoInit(args)
	case "mongo-seed":
		err = mongoSeed(args)
	case "mongo-write":
		err = mongoWrite(args)
	case "kafka-setup":
		err = kafkaSetup(args)
	case "kafka-consume":
		err = kafkaConsume(args)
	case "nats-setup":
		err = natsSetup(args)
	case "nats-consume":
		err = natsConsume(args)
	case "rabbit-setup":
		err = rabbitSetup(args)
	case "rabbit-consume":
		err = rabbitConsume(args)
	case "pubsub-emulator":
		err = pubsubEmulator(args)
	case "mcp-wait":
		err = mcpWait(args)
	default:
		err = fmt.Errorf("unknown command %q", cmd)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "probe error:", err)
		os.Exit(1)
	}
}

// ---- MongoDB ----

func mongoInit(args []string) error {
	fs := flag.NewFlagSet("mongo-init", flag.ContinueOnError)
	uri := fs.String("uri", "mongodb://127.0.0.1:27018", "mongo uri")
	rs := fs.String("rs", "rs0", "replica set name")
	_ = fs.Parse(args)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	client, err := mongo.Connect(options.Client().ApplyURI(*uri).SetServerSelectionTimeout(5 * time.Second).SetDirect(true))
	if err != nil {
		return err
	}
	defer func() { _ = client.Disconnect(context.Background()) }()
	u, err := url.Parse(*uri)
	if err != nil {
		return err
	}
	host := u.Host
	cmd := bson.D{{Key: "replSetInitiate", Value: bson.D{
		{Key: "_id", Value: *rs},
		{Key: "members", Value: bson.A{bson.D{{Key: "_id", Value: 0}, {Key: "host", Value: host}}}},
	}}}
	res := client.Database("admin").RunCommand(ctx, cmd)
	if err := res.Err(); err != nil {
		if !strings.Contains(err.Error(), "already initialized") && !strings.Contains(err.Error(), "AlreadyInitialized") {
			return fmt.Errorf("replSetInitiate: %w", err)
		}
	}
	fmt.Println("mongo replica set initialized")
	return nil
}

func mongoSeed(args []string) error {
	fs := flag.NewFlagSet("mongo-seed", flag.ContinueOnError)
	uri := fs.String("uri", "mongodb://127.0.0.1:27018/?directConnection=true", "mongo uri")
	_ = fs.Parse(args)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	client, err := mongo.Connect(options.Client().ApplyURI(*uri).SetServerSelectionTimeout(5 * time.Second))
	if err != nil {
		return err
	}
	defer func() { _ = client.Disconnect(context.Background()) }()
	crm := client.Database("crm").Collection("customers")
	if _, err := crm.DeleteMany(ctx, bson.D{}); err != nil {
		return err
	}
	if _, err := crm.InsertMany(ctx, []any{
		bson.D{{Key: "_id", Value: 1}, {Key: "name", Value: "Ada"}, {Key: "status", Value: "active"}},
		bson.D{{Key: "_id", Value: 2}, {Key: "name", Value: "Grace"}, {Key: "status", Value: "active"}},
	}); err != nil {
		return err
	}
	events := client.Database("analytics").Collection("events")
	if _, err := events.DeleteMany(ctx, bson.D{}); err != nil {
		return err
	}
	if _, err := events.InsertOne(ctx, bson.D{{Key: "_id", Value: 1}, {Key: "kind", Value: "signup"}}); err != nil {
		return err
	}
	fmt.Println("mongo seeded crm.customers + analytics.events")
	return nil
}

func mongoWrite(args []string) error {
	fs := flag.NewFlagSet("mongo-write", flag.ContinueOnError)
	uri := fs.String("uri", "mongodb://127.0.0.1:27018/?directConnection=true", "mongo uri")
	_ = fs.Parse(args)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	client, err := mongo.Connect(options.Client().ApplyURI(*uri).SetServerSelectionTimeout(5 * time.Second))
	if err != nil {
		return err
	}
	defer func() { _ = client.Disconnect(context.Background()) }()
	if _, err := client.Database("crm").Collection("customers").UpdateOne(ctx, bson.D{{Key: "_id", Value: 1}}, bson.D{{Key: "$set", Value: bson.D{{Key: "status", Value: "vip"}, {Key: "tier", Value: 3}}}}); err != nil {
		return err
	}
	if _, err := client.Database("analytics").Collection("events").InsertOne(ctx, bson.D{{Key: "_id", Value: 2}, {Key: "kind", Value: "purchase"}, {Key: "amount", Value: 42}}); err != nil {
		return err
	}
	fmt.Println("mongo mutated crm.customers id=1 and analytics.events id=2")
	return nil
}

// ---- Kafka ----

func kafkaSetup(args []string) error {
	fs := flag.NewFlagSet("kafka-setup", flag.ContinueOnError)
	brokers := fs.String("brokers", "127.0.0.1:19092", "comma-separated brokers")
	topic := fs.String("topic", "cdc.public.orders", "topic to create")
	partitions := fs.Int("partitions", 1, "partition count")
	_ = fs.Parse(args)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cl, err := kgo.NewClient(kgo.SeedBrokers(strings.Split(*brokers, ",")...))
	if err != nil {
		return err
	}
	defer cl.Close()
	req := kmsg.NewPtrCreateTopicsRequest()
	req.Topics = append(req.Topics, kmsg.CreateTopicsRequestTopic{
		Topic: *topic, NumPartitions: int32(*partitions), ReplicationFactor: 1,
	})
	resp, err := cl.Request(ctx, req)
	if err != nil {
		return fmt.Errorf("create topic: %w", err)
	}
	r := resp.(*kmsg.CreateTopicsResponse)
	for _, t := range r.Topics {
		if t.ErrorCode != 0 && t.ErrorCode != 36 { // 36 = TopicAlreadyExists
			msg := ""
			if t.ErrorMessage != nil {
				msg = *t.ErrorMessage
			}
			return fmt.Errorf("create topic %s: %s", t.Topic, msg)
		}
	}
	fmt.Println("kafka topic ready:", *topic)
	return nil
}

func kafkaConsume(args []string) error {
	fs := flag.NewFlagSet("kafka-consume", flag.ContinueOnError)
	brokers := fs.String("brokers", "127.0.0.1:19092", "comma-separated brokers")
	topic := fs.String("topic", "cdc.public.orders", "topic")
	match := fs.String("match", "", "substring to find in a record value")
	timeout := fs.Duration("timeout", 15*time.Second, "timeout")
	_ = fs.Parse(args)
	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	cl, err := kgo.NewClient(
		kgo.SeedBrokers(strings.Split(*brokers, ",")...),
		kgo.ConsumeTopics(*topic),
		kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()),
	)
	if err != nil {
		return err
	}
	defer cl.Close()
	for {
		fetches := cl.PollFetches(ctx)
		if ctx.Err() != nil {
			return fmt.Errorf("kafka: no matching record on topic %s within %s", *topic, *timeout)
		}
		if errs := fetches.Errors(); len(errs) > 0 {
			for _, e := range errs {
				if e.Err != context.DeadlineExceeded && e.Err != context.Canceled {
					return fmt.Errorf("kafka fetch: %w", e.Err)
				}
			}
			return fmt.Errorf("kafka: no matching record (fetch timeout)")
		}
		found := false
		fetches.EachRecord(func(r *kgo.Record) {
			if found {
				return
			}
			if *match == "" || strings.Contains(string(r.Value), *match) {
				found = true
				fmt.Printf("FOUND topic=%s partition=%d offset=%d value=%s\n", r.Topic, r.Partition, r.Offset, string(r.Value))
			}
		})
		if found {
			return nil
		}
	}
}

// ---- NATS ----

func natsSetup(args []string) error {
	fs := flag.NewFlagSet("nats-setup", flag.ContinueOnError)
	url := fs.String("url", "nats://127.0.0.1:14222", "nats url")
	stream := fs.String("stream", "lab_cdc", "stream name")
	subjects := fs.String("subjects", "cdc.>", "subjects")
	_ = fs.Parse(args)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	nc, err := nats.Connect(*url, nats.Timeout(5*time.Second))
	if err != nil {
		return err
	}
	defer nc.Close()
	js, err := jetstream.New(nc)
	if err != nil {
		return err
	}
	_, err = js.CreateOrUpdateStream(ctx, jetstream.StreamConfig{
		Name: *stream, Subjects: strings.Split(*subjects, ","), Storage: jetstream.MemoryStorage, Retention: jetstream.LimitsPolicy,
	})
	if err != nil {
		return err
	}
	fmt.Println("nats stream ready:", *stream)
	return nil
}

func natsConsume(args []string) error {
	fs := flag.NewFlagSet("nats-consume", flag.ContinueOnError)
	url := fs.String("url", "nats://127.0.0.1:14222", "nats url")
	stream := fs.String("stream", "lab_cdc", "stream name")
	subject := fs.String("subject", "cdc.public.orders", "subject filter")
	match := fs.String("match", "", "substring to find")
	timeout := fs.Duration("timeout", 15*time.Second, "timeout")
	_ = fs.Parse(args)
	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	nc, err := nats.Connect(*url, nats.Timeout(5*time.Second))
	if err != nil {
		return err
	}
	defer nc.Close()
	js, err := jetstream.New(nc)
	if err != nil {
		return err
	}
	st, err := js.Stream(ctx, *stream)
	if err != nil {
		return err
	}
	cons, err := st.OrderedConsumer(ctx, jetstream.OrderedConsumerConfig{FilterSubjects: []string{*subject}, DeliverPolicy: jetstream.DeliverAllPolicy})
	if err != nil {
		return err
	}
	for {
		msg, err := cons.Next(jetstream.FetchMaxWait(time.Second))
		if err != nil {
			if ctx.Err() != nil || strings.Contains(err.Error(), "no messages") {
				if ctx.Err() != nil {
					return fmt.Errorf("nats: no matching message after %s", *timeout)
				}
				continue
			}
			return err
		}
		if msg == nil {
			continue
		}
		if *match == "" || strings.Contains(string(msg.Data()), *match) {
			fmt.Printf("FOUND subject=%s value=%s\n", msg.Subject(), string(msg.Data()))
			return nil
		}
	}
}

// ---- RabbitMQ ----

func rabbitSetup(args []string) error {
	fs := flag.NewFlagSet("rabbit-setup", flag.ContinueOnError)
	url := fs.String("url", "amqp://guest:guest@127.0.0.1:15673/", "amqp url")
	exchange := fs.String("exchange", "lab_exchange", "exchange")
	queue := fs.String("queue", "lab_orders", "queue")
	key := fs.String("key", "cdc.public.orders", "routing key")
	listenQueue := fs.String("listen-queue", "kaptanto-listen", "listen queue")
	listenKey := fs.String("listen-key", "cdc.#", "listen binding")
	_ = fs.Parse(args)
	conn, err := amqp.Dial(*url)
	if err != nil {
		return err
	}
	defer conn.Close()
	ch, err := conn.Channel()
	if err != nil {
		return err
	}
	defer ch.Close()
	if err := ch.ExchangeDeclare(*exchange, "topic", true, false, false, false, nil); err != nil {
		return err
	}
	for _, q := range []struct{ name, key string }{{*queue, *key}, {*listenQueue, *listenKey}} {
		if _, err := ch.QueueDeclare(q.name, true, false, false, false, nil); err != nil {
			return err
		}
		if err := ch.QueueBind(q.name, q.key, *exchange, false, nil); err != nil {
			return err
		}
	}
	fmt.Println("rabbit exchange/queues ready")
	return nil
}

func rabbitConsume(args []string) error {
	fs := flag.NewFlagSet("rabbit-consume", flag.ContinueOnError)
	url := fs.String("url", "amqp://guest:guest@127.0.0.1:15673/", "amqp url")
	queue := fs.String("queue", "lab_orders", "queue")
	match := fs.String("match", "", "substring")
	timeout := fs.Duration("timeout", 15*time.Second, "timeout")
	_ = fs.Parse(args)
	conn, err := amqp.Dial(*url)
	if err != nil {
		return err
	}
	defer conn.Close()
	ch, err := conn.Channel()
	if err != nil {
		return err
	}
	defer ch.Close()
	msgs, err := ch.Consume(*queue, "", true, false, false, false, nil)
	if err != nil {
		return err
	}
	deadline := time.After(*timeout)
	for {
		select {
		case <-deadline:
			return fmt.Errorf("rabbit: no matching message on queue %s within %s", *queue, *timeout)
		case m, ok := <-msgs:
			if !ok {
				return fmt.Errorf("rabbit: deliveries closed")
			}
			if *match == "" || strings.Contains(string(m.Body), *match) {
				fmt.Printf("FOUND queue=%s value=%s\n", *queue, string(m.Body))
				return nil
			}
		}
	}
}

// ---- Pub/Sub emulator ----

type psMessage struct {
	ID          string
	Topic       string
	Data        []byte
	Attributes  map[string]string
	OrderingKey string
	PublishTime time.Time
}

type psState struct {
	mu      sync.Mutex
	seq     int
	msgs    []*psMessage
	waiters map[string][]chan *psMessage // subscription -> channels
}

type psPublisher struct {
	pubsubpb.UnimplementedPublisherServer
	st *psState
}

func (p *psPublisher) Publish(ctx context.Context, req *pubsubpb.PublishRequest) (*pubsubpb.PublishResponse, error) {
	p.st.mu.Lock()
	defer p.st.mu.Unlock()
	ids := make([]string, 0, len(req.Messages))
	for _, m := range req.Messages {
		p.st.seq++
		id := fmt.Sprintf("msg-%d", p.st.seq)
		msg := &psMessage{ID: id, Topic: req.Topic, Data: append([]byte(nil), m.Data...), Attributes: m.Attributes, OrderingKey: m.OrderingKey, PublishTime: time.Now().UTC()}
		p.st.msgs = append(p.st.msgs, msg)
		for _, ws := range p.st.waiters {
			for _, ch := range ws {
				select {
				case ch <- msg:
				default:
				}
			}
		}
		ids = append(ids, id)
	}
	return &pubsubpb.PublishResponse{MessageIds: ids}, nil
}

func (p *psPublisher) GetTopic(ctx context.Context, req *pubsubpb.GetTopicRequest) (*pubsubpb.Topic, error) {
	return &pubsubpb.Topic{Name: req.Topic}, nil
}
func (p *psPublisher) CreateTopic(ctx context.Context, req *pubsubpb.Topic) (*pubsubpb.Topic, error) {
	return req, nil
}

type psSubscriber struct {
	pubsubpb.UnimplementedSubscriberServer
	st *psState
}

func (s *psSubscriber) CreateSubscription(ctx context.Context, req *pubsubpb.Subscription) (*pubsubpb.Subscription, error) {
	return req, nil
}
func (s *psSubscriber) GetSubscription(ctx context.Context, req *pubsubpb.GetSubscriptionRequest) (*pubsubpb.Subscription, error) {
	return &pubsubpb.Subscription{Name: req.Subscription, Topic: "projects/lab-project/topics/lab-orders", AckDeadlineSeconds: 10}, nil
}
func (s *psSubscriber) ModifyAckDeadline(context.Context, *pubsubpb.ModifyAckDeadlineRequest) (*emptypb.Empty, error) {
	return &emptypb.Empty{}, nil
}
func (s *psSubscriber) Acknowledge(context.Context, *pubsubpb.AcknowledgeRequest) (*emptypb.Empty, error) {
	return &emptypb.Empty{}, nil
}
func (s *psSubscriber) Pull(ctx context.Context, req *pubsubpb.PullRequest) (*pubsubpb.PullResponse, error) {
	s.st.mu.Lock()
	defer s.st.mu.Unlock()
	var out []*pubsubpb.ReceivedMessage
	for i, m := range s.st.msgs {
		if i >= int(req.MaxMessages) && req.MaxMessages > 0 {
			break
		}
		out = append(out, makeReceived(m, fmt.Sprintf("ack-%d", i)))
	}
	return &pubsubpb.PullResponse{ReceivedMessages: out}, nil
}

func makeReceived(m *psMessage, ackID string) *pubsubpb.ReceivedMessage {
	return &pubsubpb.ReceivedMessage{
		AckId: ackID,
		Message: &pubsubpb.PubsubMessage{
			Data: m.Data, Attributes: m.Attributes, MessageId: m.ID, OrderingKey: m.OrderingKey,
			PublishTime: timestamppb.New(m.PublishTime),
		},
	}
}

func (s *psSubscriber) StreamingPull(stream pubsubpb.Subscriber_StreamingPullServer) error {
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	sub := first.Subscription
	ch := make(chan *psMessage, 32)
	s.st.mu.Lock()
	s.st.waiters[sub] = append(s.st.waiters[sub], ch)
	// Deliver any already-stored messages first.
	for _, m := range s.st.msgs {
		select {
		case ch <- m:
		default:
		}
	}
	s.st.mu.Unlock()
	defer func() {
		s.st.mu.Lock()
		ws := s.st.waiters[sub]
		for i, w := range ws {
			if w == ch {
				s.st.waiters[sub] = append(ws[:i], ws[i+1:]...)
				break
			}
		}
		s.st.mu.Unlock()
	}()
	go func() {
		for {
			if _, err := stream.Recv(); err != nil {
				return
			}
		}
	}()
	for {
		select {
		case <-stream.Context().Done():
			return nil
		case m := <-ch:
			ack := fmt.Sprintf("ack-%s", m.ID)
			resp := &pubsubpb.StreamingPullResponse{ReceivedMessages: []*pubsubpb.ReceivedMessage{makeReceived(m, ack)}}
			if err := stream.Send(resp); err != nil {
				return err
			}
		}
	}
}

func pubsubEmulator(args []string) error {
	fs := flag.NewFlagSet("pubsub-emulator", flag.ContinueOnError)
	grpcAddr := fs.String("grpc", "127.0.0.1:18085", "grpc listen address")
	httpAddr := fs.String("http", "127.0.0.1:18086", "state HTTP address")
	_ = fs.Parse(args)
	st := &psState{waiters: map[string][]chan *psMessage{}}
	// Register the same waiter key "*" for any subscription by broadcasting
	// to all waiter channels in Publish; adjust Publish helper below.
	lis, err := net.Listen("tcp", *grpcAddr)
	if err != nil {
		return err
	}
	srv := grpc.NewServer()
	pubsubpb.RegisterPublisherServer(srv, &psPublisher{st: st})
	pubsubpb.RegisterSubscriberServer(srv, &psSubscriber{st: st})
	go func() { _ = srv.Serve(lis) }()

	mux := http.NewServeMux()
	mux.HandleFunc("/state", func(w http.ResponseWriter, r *http.Request) {
		st.mu.Lock()
		defer st.mu.Unlock()
		out := make([]map[string]any, 0, len(st.msgs))
		for _, m := range st.msgs {
			out = append(out, map[string]any{
				"id": m.ID, "topic": m.Topic, "data": string(m.Data), "attributes": m.Attributes,
				"ordering_key": m.OrderingKey, "publish_time": m.PublishTime.Format(time.RFC3339Nano),
			})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"messages": out})
	})
	mux.HandleFunc("/reset", func(w http.ResponseWriter, r *http.Request) {
		st.mu.Lock()
		st.msgs = nil
		st.seq = 0
		st.mu.Unlock()
		_, _ = io.WriteString(w, "ok")
	})
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "ok") })
	httpSrv := &http.Server{Addr: *httpAddr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = httpSrv.ListenAndServe() }()
	fmt.Printf("pubsub emulator grpc=%s http=%s\n", *grpcAddr, *httpAddr)
	select {} // run until killed
}

// ---- MCP wait_for_change client helper ----

type bearerRT struct {
	token string
	base  http.RoundTripper
}

func (b bearerRT) RoundTrip(r *http.Request) (*http.Response, error) {
	r2 := r.Clone(r.Context())
	r2.Header.Set("Authorization", "Bearer "+b.token)
	return b.base.RoundTrip(r2)
}

func mcpWait(args []string) error {
	fs := flag.NewFlagSet("mcp-wait", flag.ContinueOnError)
	endpoint := fs.String("url", "http://127.0.0.1:17720/", "mcp endpoint")
	key := fs.String("key", "", "bearer key")
	tables := fs.String("tables", "public.orders", "comma-separated table filters")
	timeout := fs.Int("timeout-ms", 15000, "wait timeout ms")
	_ = fs.Parse(args)
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(*timeout+5000)*time.Millisecond)
	defer cancel()
	httpClient := &http.Client{Transport: bearerRT{token: *key, base: http.DefaultTransport}}
	client := sdk.NewClient(&sdk.Implementation{Name: "kaptanto-lab-probe", Version: "1.0"}, nil)
	transport := &sdk.StreamableClientTransport{Endpoint: *endpoint, HTTPClient: httpClient, DisableStandaloneSSE: true}
	session, err := client.Connect(ctx, transport, nil)
	if err != nil {
		return fmt.Errorf("mcp connect: %w", err)
	}
	defer func() { _ = session.Close() }()
	var tableList []string
	for _, t := range strings.Split(*tables, ",") {
		if t = strings.TrimSpace(t); t != "" {
			tableList = append(tableList, t)
		}
	}
	res, err := session.CallTool(ctx, &sdk.CallToolParams{
		Name: "wait_for_change",
		Arguments: map[string]any{
			"tables":     tableList,
			"timeout_ms": *timeout,
			"max_events": 5,
		},
	})
	if err != nil {
		return fmt.Errorf("mcp call wait_for_change: %w", err)
	}
	b, _ := json.Marshal(res)
	fmt.Printf("MCP_RESULT %s\n", string(b))
	if res.IsError {
		return fmt.Errorf("tool returned error: %s", string(b))
	}
	if !strings.Contains(string(b), `"events":[{"`) {
		return fmt.Errorf("wait_for_change returned no events: %s", string(b))
	}
	return nil
}
