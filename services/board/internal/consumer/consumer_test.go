package consumer

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/ThreeDotsLabs/watermill/message"
	"github.com/rs/zerolog"
)

type subscriber struct {
	messages chan *message.Message
	err      error
}

func (s *subscriber) Subscribe(context.Context, string) (<-chan *message.Message, error) {
	return s.messages, s.err
}
func (*subscriber) Close() error { return nil }

func TestRunAcknowledgesOnlySuccessfulDatabaseWrites(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := &subscriber{messages: make(chan *message.Message)}
	c := New(s, db, "events", zerolog.Nop())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx) }()
	// A failed insert must be retried; duplicate redelivery uses the same idempotent upsert.
	for _, fail := range []bool{true, false, false} {
		expectation := mock.ExpectExec("INSERT INTO authors .*ON DUPLICATE KEY UPDATE nickname = VALUES").WithArgs("7", "seven")
		if fail {
			expectation.WillReturnError(errors.New("DB unavailable"))
		} else {
			expectation.WillReturnResult(sqlmock.NewResult(7, 1))
		}
		m := message.NewMessage("identity-outbox-42", []byte(`{"user_id":7,"nickname":"seven"}`))
		m.Metadata.Set("event_type", "user.created")
		s.messages <- m
		select {
		case <-m.Acked():
			if fail {
				t.Fatal("acked failed database write")
			}
		case <-m.Nacked():
			if !fail {
				t.Fatal("nacked successful database write")
			}
		case <-time.After(time.Second):
			t.Fatal("message not acknowledged")
		}
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestRunRejectsMalformedEventsAndSkipsUnknownTypes(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := &subscriber{messages: make(chan *message.Message)}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- New(s, db, "events", zerolog.Nop()).Run(ctx) }()
	for _, tc := range []struct {
		typ, payload string
		ack          bool
	}{{"user.created", "invalid", false}, {"user.created", `{"user_id":7}`, false}, {"", `{}`, false}, {"future.event", `{}`, true}} {
		m := message.NewMessage("event", []byte(tc.payload))
		m.Metadata.Set("event_type", tc.typ)
		s.messages <- m
		select {
		case <-m.Acked():
			if !tc.ack {
				t.Fatal("acked malformed event")
			}
		case <-m.Nacked():
			if tc.ack {
				t.Fatal("nacked unknown event")
			}
		case <-time.After(time.Second):
			t.Fatal("message not acknowledged")
		}
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestRunReturnsSubscriptionFailures(t *testing.T) {
	want := errors.New("queue missing")
	if err := New(&subscriber{err: want}, nil, "events", zerolog.Nop()).Run(context.Background()); !errors.Is(err, want) {
		t.Fatalf("error=%v", err)
	}
	closed := make(chan *message.Message)
	close(closed)
	if err := New(&subscriber{messages: closed}, nil, "events", zerolog.Nop()).Run(context.Background()); err == nil {
		t.Fatal("unexpected stream closure hidden")
	}
}
