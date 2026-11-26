package app

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/ThreeDotsLabs/watermill/message"
	"github.com/rs/zerolog"
	"google.golang.org/grpc"
	"identity-service/services/board/internal/config"
	"identity-service/services/board/internal/consumer"
)

type failedSubscriber struct {
	err    error
	closed bool
}

func (s *failedSubscriber) Subscribe(context.Context, string) (<-chan *message.Message, error) {
	return nil, s.err
}
func (s *failedSubscriber) Close() error { s.closed = true; return nil }

func TestRunReturnsConsumerStartupFailureAndClosesResources(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	mock.ExpectClose()
	want := errors.New("queue missing")
	s := &failedSubscriber{err: want}
	app := &App{cfg: config.Config{GRPCAddr: "127.0.0.1:0"}, log: zerolog.Nop(), db: db, subscriber: s, consumer: consumer.New(s, db, "events", zerolog.Nop()), grpcServer: grpc.NewServer(), httpServer: &http.Server{Addr: "127.0.0.1:0"}}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := app.Run(ctx); !errors.Is(err, want) {
		t.Fatalf("Run error=%v", err)
	}
	if !s.closed {
		t.Fatal("subscriber not closed")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
