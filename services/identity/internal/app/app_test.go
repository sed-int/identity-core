package app

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/ThreeDotsLabs/watermill/message"
	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/rs/zerolog"
	"google.golang.org/grpc"
	"identity-service/services/identity/internal/config"
	"identity-service/services/identity/internal/outbox"
)

type blockingPublisher struct{ entered, release, closed chan struct{} }

func (p *blockingPublisher) Publish(string, ...*message.Message) error {
	close(p.entered)
	<-p.release
	return errors.New("publish interrupted")
}
func (p *blockingPublisher) Close() error { close(p.closed); return nil }

func TestShutdownWaitsForRelayBeforeClosingPublisherAndDatabase(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	mock.ExpectQuery("SELECT id, aggregate_type").WithArgs(100).WillReturnRows(sqlmock.NewRows([]string{"id", "aggregate_type", "aggregate_id", "event_type", "payload"}).AddRow(1, "user", "7", "user.created", `{}`))
	mock.ExpectClose()
	redisServer := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: redisServer.Addr()})
	p := &blockingPublisher{entered: make(chan struct{}), release: make(chan struct{}), closed: make(chan struct{})}
	app := &App{cfg: config.Config{GRPCAddr: "127.0.0.1:0"}, log: zerolog.Nop(), db: db, rdb: rdb, publisher: p, relay: outbox.NewRelay(db, p, "events", zerolog.Nop()), grpcServer: grpc.NewServer(), httpServer: &http.Server{Addr: "127.0.0.1:0"}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- app.Run(ctx) }()
	select {
	case <-p.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("relay did not start")
	}
	cancel()
	select {
	case <-p.closed:
		t.Fatal("publisher closed while relay still active")
	case <-done:
		t.Fatal("Run returned while relay still active")
	case <-time.After(30 * time.Millisecond):
	}
	close(p.release)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("shutdown did not complete")
	}
	select {
	case <-p.closed:
	default:
		t.Fatal("publisher not closed")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
