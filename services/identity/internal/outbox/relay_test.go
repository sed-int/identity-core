package outbox

import (
	"context"
	"errors"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/ThreeDotsLabs/watermill/message"
	"github.com/rs/zerolog"
)

type publisher struct {
	messages []*message.Message
	err      error
	topic    string
}

func (p *publisher) Publish(topic string, messages ...*message.Message) error {
	p.topic = topic
	p.messages = append(p.messages, messages...)
	return p.err
}
func (*publisher) Close() error { return nil }

func TestPublishBatchRetriesUnmarkedRowWithStableEventID(t *testing.T) {
	for _, failure := range []string{"publish", "mark"} {
		t.Run(failure, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			p := &publisher{}
			relay := NewRelay(db, p, "user-events", zerolog.Nop())
			query := func() {
				mock.ExpectQuery("SELECT id, aggregate_type").WithArgs(100).WillReturnRows(sqlmock.NewRows([]string{"id", "aggregate_type", "aggregate_id", "event_type", "payload"}).AddRow(42, "user", "7", "user.created", `{"user_id":7,"nickname":"seven"}`))
			}
			query()
			failureErr := errors.New("unavailable")
			if failure == "publish" {
				p.err = failureErr
			} else {
				mock.ExpectExec("UPDATE outbox").WithArgs(int64(42)).WillReturnError(failureErr)
			}
			if err := relay.publishBatch(context.Background()); !errors.Is(err, failureErr) {
				t.Fatalf("first attempt error=%v", err)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
			p.err = nil
			query()
			mock.ExpectExec("UPDATE outbox").WithArgs(int64(42)).WillReturnResult(sqlmock.NewResult(0, 1))
			if err := relay.publishBatch(context.Background()); err != nil {
				t.Fatal(err)
			}
			if len(p.messages) != 2 || p.topic != "user-events" {
				t.Fatalf("published %+v", p)
			}
			for _, m := range p.messages {
				if m.UUID != "identity-outbox-42" || m.Metadata.Get("outbox_id") != "42" || m.Metadata.Get("event_type") != "user.created" || m.Metadata.Get("aggregate_id") != "7" || string(m.Payload) != `{"user_id":7,"nickname":"seven"}` {
					t.Fatalf("wrong event: %+v", m)
				}
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}
