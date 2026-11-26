// Package outbox relays transactional outbox rows through Watermill (PRD §4.2).
//
// Publish-then-mark: a crash between publish and the published_at update means
// the row is re-published on restart — delivery is at-least-once and
// consumers must be idempotent.
package outbox

import (
	"context"
	"database/sql"
	"strconv"
	"time"

	"github.com/ThreeDotsLabs/watermill/message"
	"github.com/rs/zerolog"
)

const (
	pollInterval = time.Second
	batchSize    = 100
)

type Relay struct {
	db        *sql.DB
	publisher message.Publisher
	topic     string
	log       zerolog.Logger
}

func NewRelay(db *sql.DB, publisher message.Publisher, topic string, log zerolog.Logger) *Relay {
	return &Relay{db: db, publisher: publisher, topic: topic, log: log.With().Str("component", "outbox-relay").Logger()}
}

// Run polls until ctx is cancelled.
func (r *Relay) Run(ctx context.Context) {
	r.log.Info().Str("topic", r.topic).Msg("outbox relay started")
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			r.log.Info().Msg("outbox relay stopped")
			return
		case <-ticker.C:
			if err := r.publishBatch(ctx); err != nil && ctx.Err() == nil {
				r.log.Warn().Err(err).Msg("outbox publish batch failed; will retry")
			}
		}
	}
}

type row struct {
	id            int64
	aggregateType string
	aggregateID   string
	eventType     string
	payload       []byte
}

func (r *Relay) publishBatch(ctx context.Context) error {
	rows, err := r.db.QueryContext(ctx, `
		SELECT id, aggregate_type, aggregate_id, event_type, payload
		FROM outbox WHERE published_at IS NULL ORDER BY id LIMIT ?`, batchSize)
	if err != nil {
		return err
	}
	var batch []row
	for rows.Next() {
		var o row
		if err := rows.Scan(&o.id, &o.aggregateType, &o.aggregateID, &o.eventType, &o.payload); err != nil {
			rows.Close()
			return err
		}
		batch = append(batch, o)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	for _, o := range batch {
		id := strconv.FormatInt(o.id, 10)
		msg := message.NewMessage("identity-outbox-"+id, o.payload)
		msg.SetContext(ctx)
		msg.Metadata.Set("outbox_id", id)
		msg.Metadata.Set("aggregate_type", o.aggregateType)
		msg.Metadata.Set("aggregate_id", o.aggregateID)
		msg.Metadata.Set("event_type", o.eventType)
		if err := r.publisher.Publish(r.topic, msg); err != nil {
			return err
		}
		if _, err := r.db.ExecContext(ctx,
			`UPDATE outbox SET published_at = NOW(6) WHERE id = ?`, o.id); err != nil {
			return err
		}
		r.log.Info().Int64("outbox_id", o.id).Str("event_type", o.eventType).
			Str("aggregate_id", o.aggregateID).Msg("event published")
	}
	return nil
}
