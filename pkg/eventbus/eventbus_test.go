package eventbus

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ThreeDotsLabs/watermill/message"
	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/rs/zerolog"
)

func TestEnvironmentDefaultsAndSQSValidation(t *testing.T) {
	for _, key := range []string{"EVENT_BACKEND", "EVENT_TOPIC", "AWS_REGION", "SQS_ENDPOINT", "REDIS_URL"} {
		t.Setenv(key, "")
	}
	cfg := LoadConfig()
	if cfg.Backend != "redis" || cfg.Topic != "events:user" {
		t.Fatalf("local defaults=%+v", cfg)
	}
	t.Setenv("EVENT_BACKEND", "sqs")
	if _, err := NewPublisher(context.Background(), LoadConfig(), zerolog.Nop()); err == nil {
		t.Fatal("SQS accepted missing topic and region")
	}
	t.Setenv("EVENT_TOPIC", "users")
	t.Setenv("AWS_REGION", "ap-northeast-2")
	cfg = LoadConfig()
	if cfg.Topic != "users" || cfg.Region != "ap-northeast-2" {
		t.Fatalf("SQS config=%+v", cfg)
	}
	cfg.Backend = "typo"
	if _, err := NewSubscriber(context.Background(), cfg, zerolog.Nop()); err == nil {
		t.Fatal("unknown backend accepted")
	}
}

func TestRedisRoundTripRetryAndLegacyBacklog(t *testing.T) {
	server := miniredis.RunT(t)
	cfg := Config{Backend: "redis", Topic: "events:user", RedisAddr: server.Addr()}
	pub, err := NewPublisher(context.Background(), cfg, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	defer pub.Close()
	sub, err := NewSubscriber(context.Background(), cfg, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	defer client.Close()
	if err := client.XAdd(ctx, &redis.XAddArgs{Stream: cfg.Topic, Values: map[string]any{"outbox_id": "41", "event_type": "user.created", "payload": "legacy"}}).Err(); err != nil {
		t.Fatal(err)
	}
	msgs, err := sub.Subscribe(ctx, cfg.Topic)
	if err != nil {
		t.Fatal(err)
	}
	next := func() *message.Message {
		select {
		case m := <-msgs:
			if m == nil {
				t.Fatal("subscription closed")
			}
			return m
		case <-ctx.Done():
			t.Fatal("delivery timed out")
			return nil
		}
	}
	legacy := next()
	if legacy.UUID != "identity-outbox-41" || string(legacy.Payload) != "legacy" {
		t.Fatalf("legacy event=%+v", legacy)
	}
	legacy.Ack()
	msg := message.NewMessage("identity-outbox-42", []byte(`{"user_id":7}`))
	msg.Metadata.Set("event_type", "user.created")
	msg.Metadata.Set("outbox_id", "42")
	if err := pub.Publish(cfg.Topic, msg); err != nil {
		t.Fatal(err)
	}
	first := next()
	first.Nack()
	retry := next()
	if retry.UUID != "identity-outbox-42" || retry.Metadata.Get("event_type") != "user.created" || string(retry.Payload) != `{"user_id":7}` {
		t.Fatalf("redelivered event=%+v", retry)
	}
	retry.Ack()
}

func awsEnvironment(t *testing.T) {
	t.Helper()
	t.Setenv("AWS_ACCESS_KEY_ID", "test")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test")
	t.Setenv("AWS_SESSION_TOKEN", "")
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
}

func TestSQSDoesNotCreateMissingQueue(t *testing.T) {
	awsEnvironment(t)
	var mu sync.Mutex
	var actions []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		action := r.Header.Get("X-Amz-Target")
		mu.Lock()
		actions = append(actions, action)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/x-amz-json-1.0")
		w.WriteHeader(400)
		fmt.Fprint(w, `{"__type":"com.amazonaws.sqs#QueueDoesNotExist","message":"Queue missing"}`)
	}))
	defer server.Close()
	cfg := Config{Backend: "sqs", Topic: "users", Region: "ap-northeast-2", Endpoint: server.URL, RedisURL: "invalid"}
	pub, err := NewPublisher(context.Background(), cfg, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	defer pub.Close()
	if err := pub.Publish(cfg.Topic, message.NewMessage("id", []byte("event"))); err == nil {
		t.Fatal("published to missing queue")
	}
	sub, err := NewSubscriber(context.Background(), cfg, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	if _, err := sub.Subscribe(context.Background(), cfg.Topic); err == nil {
		t.Fatal("subscribed to missing queue")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(actions) != 2 {
		t.Fatalf("SQS calls=%v", actions)
	}
	for _, action := range actions {
		if !strings.HasSuffix(action, ".GetQueueUrl") {
			t.Fatalf("unexpected SQS action %s", action)
		}
	}
}

func TestSQSPreservesEventMetadataAndDeletesOnlyAfterAck(t *testing.T) {
	awsEnvironment(t)
	sends := make(chan map[string]any, 1)
	deletes := make(chan string, 2)
	polls := make(chan struct{}, 8)
	var mu sync.Mutex
	receives := 0
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-amz-json-1.0")
		var req map[string]any
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		switch r.Header.Get("X-Amz-Target") {
		case "AmazonSQS.GetQueueUrl":
			fmt.Fprintf(w, `{"QueueUrl":%q}`, server.URL+"/123/users")
		case "AmazonSQS.SendMessage":
			sends <- req
			fmt.Fprint(w, `{"MessageId":"sqs-id"}`)
		case "AmazonSQS.ReceiveMessage":
			mu.Lock()
			receives++
			n := receives
			mu.Unlock()
			polls <- struct{}{}
			if n <= 2 {
				fmt.Fprintf(w, `{"Messages":[{"MessageId":"sqs-id","ReceiptHandle":"receipt-%d","Body":"event","MessageAttributes":{"_watermill_message_uuid":{"DataType":"String","StringValue":"identity-outbox-42"},"event_type":{"DataType":"String","StringValue":"user.created"}}}]}`, n)
			} else {
				<-r.Context().Done()
			}
		case "AmazonSQS.DeleteMessage":
			deletes <- req["ReceiptHandle"].(string)
			fmt.Fprint(w, `{}`)
		default:
			t.Errorf("unexpected SQS request %s", r.Header.Get("X-Amz-Target"))
			w.WriteHeader(500)
		}
	}))
	defer server.Close()
	cfg := Config{Backend: "sqs", Topic: "users", Region: "ap-northeast-2", Endpoint: server.URL, RedisURL: "invalid"}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	pub, err := NewPublisher(ctx, cfg, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	defer pub.Close()
	msg := message.NewMessage("identity-outbox-42", []byte("event"))
	msg.Metadata.Set("event_type", "user.created")
	if err := pub.Publish(cfg.Topic, msg); err != nil {
		t.Fatal(err)
	}
	sent := <-sends
	attrs := sent["MessageAttributes"].(map[string]any)
	if sent["MessageBody"] != "event" || attrs["event_type"].(map[string]any)["StringValue"] != "user.created" || attrs["_watermill_message_uuid"].(map[string]any)["StringValue"] != "identity-outbox-42" {
		t.Fatalf("SQS send=%v", sent)
	}
	sub, err := NewSubscriber(ctx, cfg, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	messages, err := sub.Subscribe(ctx, cfg.Topic)
	if err != nil {
		t.Fatal(err)
	}
	next := func() *message.Message {
		select {
		case m := <-messages:
			return m
		case <-ctx.Done():
			t.Fatal("SQS delivery timed out")
			return nil
		}
	}
	first := next()
	first.Nack()
	second := next()
	select {
	case receipt := <-deletes:
		t.Fatalf("deleted Nacked message %s", receipt)
	default:
	}
	if second.UUID != "identity-outbox-42" || second.Metadata.Get("event_type") != "user.created" {
		t.Fatalf("SQS received=%+v", second)
	}
	second.Ack()
	select {
	case receipt := <-deletes:
		if receipt != "receipt-2" {
			t.Fatalf("deleted %s", receipt)
		}
	case <-ctx.Done():
		t.Fatal("acked message not deleted")
	}
}
