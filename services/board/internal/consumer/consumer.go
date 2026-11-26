// Package consumer maintains Board read models from Watermill events.
// Delivery is at-least-once; author writes are idempotent upserts.
package consumer

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/ThreeDotsLabs/watermill/message"
	"github.com/rs/zerolog"
)

type Consumer struct {
	subscriber message.Subscriber
	db         *sql.DB
	topic      string
	log        zerolog.Logger
}

func New(subscriber message.Subscriber, db *sql.DB, topic string, log zerolog.Logger) *Consumer {
	return &Consumer{subscriber: subscriber, db: db, topic: topic, log: log.With().Str("component", "event-consumer").Logger()}
}

// Run returns startup and unexpected subscription failures to the application.
// Handler failures are Nacked: SQS controls retries and dead-letter delivery.
func (c *Consumer) Run(ctx context.Context) error {
	messages, err := c.subscriber.Subscribe(ctx, c.topic)
	if err != nil {
		return fmt.Errorf("subscribe to events: %w", err)
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case msg, ok := <-messages:
			if !ok {
				if ctx.Err() != nil {
					return nil
				}
				return errors.New("event subscription closed unexpectedly")
			}
			// Keep processing below the production queue's 60-second visibility timeout.
			handlerCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			err := c.handle(handlerCtx, msg)
			cancel()
			if err != nil {
				c.log.Warn().Err(err).Str("event_id", msg.UUID).Msg("event handling failed; retry requested")
				msg.Nack()
			} else {
				msg.Ack()
			}
		}
	}
}

func (c *Consumer) handle(ctx context.Context, msg *message.Message) error {
	switch eventType := msg.Metadata.Get("event_type"); eventType {
	case "user.created":
		return c.upsertAuthor(ctx, msg.Payload)
	case "":
		return errors.New("event_type metadata is missing")
	default:
		c.log.Info().Str("event_type", eventType).Str("event_id", msg.UUID).Msg("event skipped")
		return nil
	}
}

func (c *Consumer) upsertAuthor(ctx context.Context, payload []byte) error {
	var evt struct {
		UserID   json.Number `json:"user_id"`
		Nickname string      `json:"nickname"`
	}
	if err := json.Unmarshal(payload, &evt); err != nil {
		return err
	}
	if evt.UserID.String() == "" || evt.Nickname == "" {
		return errors.New("user.created payload missing user_id or nickname")
	}
	_, err := c.db.ExecContext(ctx, `
		INSERT INTO authors (user_id, nickname) VALUES (?, ?)
		ON DUPLICATE KEY UPDATE nickname = VALUES(nickname)`,
		evt.UserID.String(), evt.Nickname)
	if err == nil {
		c.log.Info().Str("user_id", evt.UserID.String()).Str("nickname", evt.Nickname).
			Msg("author read model updated")
	}
	return err
}
