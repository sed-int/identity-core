// Package eventbus builds Watermill transports for local Redis Streams or AWS SQS.
// Applications own the returned publisher/subscriber and must close it after workers stop.
package eventbus

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"time"

	"github.com/ThreeDotsLabs/watermill"
	watersqs "github.com/ThreeDotsLabs/watermill-aws/sqs"
	"github.com/ThreeDotsLabs/watermill-redisstream/pkg/redisstream"
	"github.com/ThreeDotsLabs/watermill/message"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	"github.com/redis/go-redis/v9"
	"github.com/rs/zerolog"

	"identity-service/pkg/redisconn"
)

type Config struct {
	Backend   string
	Topic     string
	Region    string
	Endpoint  string
	RedisAddr string
	RedisURL  string
}

func LoadConfig() Config {
	c := Config{Backend: os.Getenv("EVENT_BACKEND"), Topic: os.Getenv("EVENT_TOPIC"), Region: os.Getenv("AWS_REGION"), Endpoint: os.Getenv("SQS_ENDPOINT"), RedisAddr: os.Getenv("REDIS_ADDR"), RedisURL: os.Getenv("REDIS_URL")}
	if c.Backend == "" {
		c.Backend = "redis"
	}
	if c.Backend == "redis" && c.Topic == "" {
		c.Topic = "events:user"
	}
	if c.RedisAddr == "" {
		c.RedisAddr = "localhost:6380"
	}
	return c
}

func (c Config) Validate() error {
	if c.Backend != "redis" && c.Backend != "sqs" {
		return fmt.Errorf("unsupported EVENT_BACKEND %q", c.Backend)
	}
	if c.Topic == "" {
		return errors.New("EVENT_TOPIC is required")
	}
	if c.Backend == "sqs" && c.Region == "" {
		return errors.New("AWS_REGION is required for SQS")
	}
	if c.Endpoint != "" {
		u, err := url.Parse(c.Endpoint)
		if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
			return errors.New("SQS_ENDPOINT must be an HTTP(S) URL")
		}
	}
	return nil
}

func NewPublisher(ctx context.Context, c Config, log zerolog.Logger) (message.Publisher, error) {
	if err := c.Validate(); err != nil {
		return nil, err
	}
	logger := transportLogger{log.With().Str("component", "event-transport").Logger()}
	if c.Backend == "sqs" {
		cfg, err := loadAWS(ctx, c)
		if err != nil {
			return nil, err
		}
		// Publish performs queue resolution and send with Background contexts.
		// Two operations, two 10-second attempts each, and bounded backoff fit
		// comfortably inside the ECS 120-second stop timeout.
		cfg.HTTPClient = &http.Client{Timeout: 10 * time.Second}
		return watersqs.NewPublisher(watersqs.PublisherConfig{AWSConfig: cfg, DoNotCreateQueueIfNotExists: true, OptFns: sqsOptions(c)}, logger)
	}
	client, err := openRedis(ctx, c)
	if err != nil {
		return nil, err
	}
	p, err := redisstream.NewPublisher(redisstream.PublisherConfig{Client: client, Marshaller: redisEnvelope{}}, logger)
	if err != nil {
		client.Close()
	}
	return p, err
}

func NewSubscriber(ctx context.Context, c Config, log zerolog.Logger) (message.Subscriber, error) {
	if err := c.Validate(); err != nil {
		return nil, err
	}
	logger := transportLogger{log.With().Str("component", "event-transport").Logger()}
	if c.Backend == "sqs" {
		cfg, err := loadAWS(ctx, c)
		if err != nil {
			return nil, err
		}
		return watersqs.NewSubscriber(watersqs.SubscriberConfig{AWSConfig: cfg, DoNotCreateQueueIfNotExists: true, OptFns: sqsOptions(c)}, logger)
	}
	client, err := openRedis(ctx, c)
	if err != nil {
		return nil, err
	}
	s, err := redisstream.NewSubscriber(redisstream.SubscriberConfig{
		Client: client, ConsumerGroup: "board", OldestId: "0", Unmarshaller: redisEnvelope{},
		NackResendSleep: time.Second, BlockTime: time.Second, DisableIndefiniteInitialBlock: true,
	}, logger)
	if err != nil {
		client.Close()
	}
	return s, err
}

func loadAWS(ctx context.Context, c Config) (aws.Config, error) {
	// The default chain supports local profiles and ECS task roles. Bound each HTTP
	// attempt, including Publish (whose upstream implementation uses Background).
	return awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(c.Region), awsconfig.WithHTTPClient(&http.Client{Timeout: 25 * time.Second}), awsconfig.WithRetryer(func() aws.Retryer {
		return retry.NewStandard(func(o *retry.StandardOptions) { o.MaxAttempts = 2; o.MaxBackoff = time.Second })
	}))
}
func sqsOptions(c Config) []func(*sqs.Options) {
	if c.Endpoint == "" {
		return nil
	}
	return []func(*sqs.Options){func(o *sqs.Options) { o.BaseEndpoint = aws.String(c.Endpoint) }}
}
func openRedis(ctx context.Context, c Config) (*redis.Client, error) {
	opts, err := redisconn.Options(c.RedisAddr, c.RedisURL)
	if err != nil {
		return nil, err
	}
	client := redis.NewClient(opts)
	if err := client.Ping(ctx).Err(); err != nil {
		client.Close()
		return nil, err
	}
	return client, nil
}

// Keep the existing stream fields readable by older local consumers and preserve
// pending entries across upgrades to Watermill.
type redisEnvelope struct{}

func (redisEnvelope) Marshal(_ string, m *message.Message) (map[string]interface{}, error) {
	values := map[string]interface{}{"payload": string(m.Payload), "_watermill_message_uuid": m.UUID}
	for k, v := range m.Metadata {
		values[k] = v
	}
	return values, nil
}
func (redisEnvelope) Unmarshal(values map[string]interface{}) (*message.Message, error) {
	id, _ := values["_watermill_message_uuid"].(string)
	if id == "" {
		if outboxID, ok := values["outbox_id"].(string); ok && outboxID != "" {
			id = "identity-outbox-" + outboxID
		}
	}
	if id == "" {
		return nil, errors.New("event is missing its ID")
	}
	payload, ok := values["payload"].(string)
	if !ok {
		return nil, errors.New("event payload must be a string")
	}
	m := message.NewMessage(id, []byte(payload))
	for k, v := range values {
		if k != "payload" && k != "_watermill_message_uuid" {
			if value, ok := v.(string); ok {
				m.Metadata.Set(k, value)
			}
		}
	}
	return m, nil
}

type transportLogger struct{ log zerolog.Logger }

func (l transportLogger) Error(msg string, err error, fields watermill.LogFields) {
	l.log.Error().Err(err).Fields(map[string]interface{}(fields)).Msg(msg)
}
func (l transportLogger) Info(msg string, fields watermill.LogFields) {
	l.log.Info().Fields(map[string]interface{}(fields)).Msg(msg)
}

// Adapter debug fields can include whole event payloads; do not log user data.
func (l transportLogger) Debug(string, watermill.LogFields) {}
func (l transportLogger) Trace(string, watermill.LogFields) {}
func (l transportLogger) With(fields watermill.LogFields) watermill.LoggerAdapter {
	return transportLogger{l.log.With().Fields(map[string]interface{}(fields)).Logger()}
}
