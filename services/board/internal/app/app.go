// Package app is the board service's composition root — same shape as the
// identity service: main() only does config + logger + App.
package app

import (
	"context"
	"database/sql"
	"errors"
	"net"
	"net/http"
	"time"

	"github.com/ThreeDotsLabs/watermill/message"
	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"github.com/rs/zerolog"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	_ "github.com/go-sql-driver/mysql"

	boardv1 "identity-service/api/gen/board/v1"
	"identity-service/pkg/eventbus"
	"identity-service/pkg/jwks"
	"identity-service/services/board/internal/config"
	"identity-service/services/board/internal/consumer"
	deliverygrpc "identity-service/services/board/internal/delivery/grpc"
	mysqlrepo "identity-service/services/board/internal/repo/mysql"
	"identity-service/services/board/internal/usecase"
)

type App struct {
	cfg        config.Config
	log        zerolog.Logger
	db         *sql.DB
	subscriber message.Subscriber
	consumer   *consumer.Consumer
	grpcServer *grpc.Server
	httpServer *http.Server
}

func New(ctx context.Context, cfg config.Config, log zerolog.Logger) (*App, error) {
	if err := cfg.Events.Validate(); err != nil {
		return nil, err
	}
	db, err := openMySQL(ctx, cfg.MySQLDSN)
	if err != nil {
		return nil, err
	}

	ready := false
	defer func() {
		if !ready {
			db.Close()
		}
	}()
	subscriber, err := eventbus.NewSubscriber(ctx, cfg.Events, log)
	if err != nil {
		return nil, err
	}
	defer func() {
		if !ready {
			subscriber.Close()
		}
	}()

	// The ONLY link to the identity service: its public keys over HTTP, and
	// its events over the queue — never its database or its APIs.
	verifier := jwks.New(cfg.JWKSURL, cfg.Issuer, cfg.Audience)
	board := usecase.NewBoard(mysqlrepo.NewPostRepo(db))

	gwMux := runtime.NewServeMux()
	if err := boardv1.RegisterBoardServiceHandlerFromEndpoint(
		ctx, gwMux, cfg.GRPCAddr,
		[]grpc.DialOption{grpc.WithTransportCredentials(insecure.NewCredentials())},
	); err != nil {
		return nil, err
	}

	ready = true
	return &App{
		cfg:        cfg,
		log:        log,
		db:         db,
		subscriber: subscriber,
		consumer:   consumer.New(subscriber, db, cfg.Events.Topic, log),
		grpcServer: deliverygrpc.NewServer(log, board, verifier),
		httpServer: &http.Server{Addr: cfg.HTTPAddr, Handler: gwMux},
	}, nil
}

// Run serves gRPC and HTTP until ctx is cancelled or a server fails.
func (a *App) Run(ctx context.Context) (err error) {
	defer func() { err = errors.Join(err, a.subscriber.Close(), a.db.Close()) }()
	lis, err := net.Listen("tcp", a.cfg.GRPCAddr)
	if err != nil {
		return err
	}

	consumerCtx, stopConsumer := context.WithCancel(context.Background())
	consumerDone := make(chan struct{})
	errCh := make(chan error, 3)
	go func() {
		defer close(consumerDone)
		if err := a.consumer.Run(consumerCtx); err != nil {
			errCh <- err
		}
	}()
	defer func() { stopConsumer(); <-consumerDone }()
	go func() {
		a.log.Info().Str("addr", a.cfg.GRPCAddr).Msg("gRPC server listening")
		errCh <- a.grpcServer.Serve(lis)
	}()
	go func() {
		a.log.Info().Str("addr", a.cfg.HTTPAddr).Msg("HTTP server listening")
		if err := a.httpServer.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	select {
	case <-ctx.Done():
		a.log.Info().Msg("shutting down")
		err = nil
	case err = <-errCh:
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	stopConsumer()
	shutdownErr := a.httpServer.Shutdown(shutdownCtx)
	if shutdownErr != nil {
		shutdownErr = errors.Join(shutdownErr, a.httpServer.Close())
	}
	grpcDone := make(chan struct{})
	go func() { a.grpcServer.GracefulStop(); close(grpcDone) }()
	select {
	case <-grpcDone:
	case <-shutdownCtx.Done():
		a.grpcServer.Stop()
		<-grpcDone
		shutdownErr = errors.Join(shutdownErr, shutdownCtx.Err())
	}
	err = errors.Join(err, shutdownErr)
	return err
}

func openMySQL(ctx context.Context, dsn string) (*sql.DB, error) {
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		return nil, err
	}
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}
