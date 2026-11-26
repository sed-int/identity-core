// Package app is the identity service's composition root: it opens
// infrastructure connections, wires the layers together, and runs the servers.
// main() should do nothing beyond config + logger + App.
package app

import (
	"context"
	"database/sql"
	"errors"
	"net"
	"net/http"
	"time"

	"github.com/ThreeDotsLabs/watermill/message"
	"github.com/redis/go-redis/v9"
	"github.com/rs/zerolog"
	"google.golang.org/grpc"

	_ "github.com/go-sql-driver/mysql"

	"identity-service/pkg/eventbus"
	"identity-service/pkg/redisconn"
	"identity-service/services/identity/internal/config"
	deliverygrpc "identity-service/services/identity/internal/delivery/grpc"
	deliveryhttp "identity-service/services/identity/internal/delivery/http"
	"identity-service/services/identity/internal/devverify"
	"identity-service/services/identity/internal/otp"
	"identity-service/services/identity/internal/outbox"
	mysqlrepo "identity-service/services/identity/internal/repo/mysql"
	"identity-service/services/identity/internal/rtr"
	"identity-service/services/identity/internal/token"
	"identity-service/services/identity/internal/usecase"
)

type App struct {
	cfg        config.Config
	log        zerolog.Logger
	db         *sql.DB
	rdb        *redis.Client
	publisher  message.Publisher
	relay      *outbox.Relay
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
	rdb, err := openRedis(ctx, cfg.RedisAddr, cfg.RedisURL)
	if err != nil {
		return nil, err
	}
	defer func() {
		if !ready {
			rdb.Close()
		}
	}()
	publisher, err := eventbus.NewPublisher(ctx, cfg.Events, log)
	if err != nil {
		return nil, err
	}
	defer func() {
		if !ready {
			publisher.Close()
		}
	}()
	key, err := token.LoadSigningKey(cfg.SigningKeyPath, cfg.SigningKeyPEM, cfg.DevMode)
	if err != nil {
		return nil, err
	}

	auth := usecase.NewAuth(
		mysqlrepo.NewUserRepo(db),
		otp.NewStore(rdb),
		rtr.NewStore(rdb),
		devverify.NewLimiter(rdb),
		token.NewIssuer(key, cfg.Issuer),
		log,
		cfg.DevMode,
	)

	httpHandler, err := deliveryhttp.NewHandler(ctx, cfg.Issuer, cfg.GRPCAddr, key)
	if err != nil {
		return nil, err
	}

	ready = true
	return &App{
		cfg:        cfg,
		log:        log,
		db:         db,
		rdb:        rdb,
		publisher:  publisher,
		relay:      outbox.NewRelay(db, publisher, cfg.Events.Topic, log),
		grpcServer: deliverygrpc.NewServer(log, auth),
		httpServer: &http.Server{Addr: cfg.HTTPAddr, Handler: httpHandler},
	}, nil
}

// Run serves gRPC and HTTP until ctx is cancelled or a server fails,
// then shuts down gracefully.
func (a *App) Run(ctx context.Context) (err error) {
	defer func() { err = errors.Join(err, a.publisher.Close(), a.rdb.Close(), a.db.Close()) }()
	lis, err := net.Listen("tcp", a.cfg.GRPCAddr)
	if err != nil {
		return err
	}

	relayCtx, stopRelay := context.WithCancel(context.Background())
	relayDone := make(chan struct{})
	go func() { defer close(relayDone); a.relay.Run(relayCtx) }()
	defer func() { stopRelay(); <-relayDone }()

	errCh := make(chan error, 2)
	go func() {
		a.log.Info().Str("addr", a.cfg.GRPCAddr).Msg("gRPC server listening")
		errCh <- a.grpcServer.Serve(lis)
	}()
	go func() {
		a.log.Info().Str("addr", a.cfg.HTTPAddr).Bool("dev_mode", a.cfg.DevMode).Msg("HTTP server listening")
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
	stopRelay()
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

func openRedis(ctx context.Context, addr, rawURL string) (*redis.Client, error) {
	opts, err := redisconn.Options(addr, rawURL)
	if err != nil {
		return nil, err
	}
	rdb := redis.NewClient(opts)
	if err := rdb.Ping(ctx).Err(); err != nil {
		rdb.Close()
		return nil, err
	}
	return rdb, nil
}
