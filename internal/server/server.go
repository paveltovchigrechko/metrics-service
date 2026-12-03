// Package server assembles the metrics HTTP server: it picks the storage,
// sets up audit, registers the routes from package handler and runs the
// server with graceful shutdown.
package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/go-chi/chi/v5"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/paveltovchigrechko/metrics-service/internal/audit"
	"github.com/paveltovchigrechko/metrics-service/internal/config"
	"github.com/paveltovchigrechko/metrics-service/internal/config/db"
	"github.com/paveltovchigrechko/metrics-service/internal/grpcserver"
	"github.com/paveltovchigrechko/metrics-service/internal/handler"
	pb "github.com/paveltovchigrechko/metrics-service/internal/proto"
	"github.com/paveltovchigrechko/metrics-service/internal/repository"
	"google.golang.org/grpc"
)

const (
	auditQueueSize  = 1024
	shutdownTimeout = 5 * time.Second

	forceStopTimeout = time.Second

	readHeaderTimeout = 5 * time.Second
	idleTimeout       = 120 * time.Second
)

type storageMode int

const (
	postgresMode storageMode = iota
	fileMode
	memoryMode
)

// Server is the metrics HTTP server. Create it with New, start it with Run,
// and release its resources with StopAudit and then StopDB after Run returns.
type Server struct {
	cfg         *config.ServerConfig
	handler     *handler.AppHandler
	router      *chi.Mux
	storage     repository.Storage
	fileStorage *repository.FileStorage
	closer      io.Closer // This is for closing database
	auditCloser io.Closer // Flushes queued audit events; nil if audit is disabled.

	grpcInterceptors []grpc.UnaryServerInterceptor

	shutdownTimeout  time.Duration
	forceStopTimeout time.Duration
}

// New creates a Server from the config. The storage is chosen by the first
// setting that is present:
//   - DatabaseDSN: PostgreSQL. New connects and runs the migrations.
//   - FileStoragePath: in-memory storage saved to the file. With Restore the
//     metrics are loaded from the file first; a missing file is not an error.
//     With StoreInterval == 0 the file is saved after every update, otherwise
//     Run saves it every StoreInterval.
//   - Neither: in-memory storage only.
//
// If AuditFilePath or AuditURL is set, every successful update sends an audit
// event there asynchronously.
//
// The middlewares wrap every route, in the order given. New returns an error
func New(c *config.ServerConfig, middlewares ...func(http.Handler) http.Handler) (*Server, error) {
	if err := checkGRPCPolicy(c); err != nil {
		return nil, err
	}

	mode := defineMode(c)

	// Set up storage
	var database *sql.DB
	var storage repository.Storage
	var fs *repository.FileStorage
	var updateFunc func() error
	var err error
	var closer io.Closer

	switch mode {
	case postgresMode:
		database, err = db.OpenDB(c.DatabaseDSN)
		if err != nil {
			return nil, err
		}
		err = db.RunMigrations(database)
		if err != nil {
			database.Close()
			return nil, err
		}
		storage = repository.NewPostgresStorage(database)
		closer = database
	case fileMode:
		storage = repository.NewMemStorage()
		fs, err = repository.NewFileStorage(c.FileStoragePath)
		if err != nil {
			return nil, err
		}

		if c.Restore {
			err = fs.Load(storage)
			if err != nil && !errors.Is(err, os.ErrNotExist) { // We accept that file doesn't exist on first startup.
				return nil, err
			}
		}

		if c.StoreInterval == 0 {
			updateFunc = func() error {
				return fs.Save(storage)
			}
		}
	case memoryMode:
		storage = repository.NewMemStorage()
	}

	var pinger handler.Pinger
	if database != nil {
		pinger = database
	}

	notifier, auditCloser, err := newAuditNotifier(c)
	if err != nil {
		if closer != nil {
			closer.Close()
		}
		return nil, err
	}
	h := handler.NewHandler(storage, pinger, updateFunc, notifier)

	r := chi.NewRouter()

	s := &Server{
		cfg:         c,
		handler:     h,
		router:      r,
		storage:     storage,
		fileStorage: fs,
		closer:      closer,
		auditCloser: auditCloser,

		shutdownTimeout:  shutdownTimeout,
		forceStopTimeout: forceStopTimeout,
	}

	s.useMiddlewares(middlewares...) // Set middlewares before setting handlers
	s.setHandlers()                  // Set handlers

	return s, nil
}

// Run listens on ServerAddress and serves requests until the process gets
// SIGINT, SIGTERM or SIGQUIT. Then it stops accepting connections, waits up
// to 5 seconds for in-flight requests to finish, and, when file storage is
// enabled, writes every metric that is still only in memory.
//
// A client must send the request headers within 5 seconds, and an idle
// keep-alive connection is closed after 2 minutes.
//
// Run returns nil after a clean shutdown, or the error that stopped the
// listener, the shutdown or the final save. It does not flush audit events
// or close the database; call StopAudit and StopDB for that.
func (s *Server) Run() error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM, syscall.SIGQUIT)
	defer stop()

	return s.serve(ctx)
}

// serve runs the HTTP server and the periodic file saver until ctx is
// cancelled or the listener stops. On the way out it saves file storage.
func (s *Server) serve(ctx context.Context) error {
	// Listen before starting anything, so a busy gRPC port fails early.
	var grpcSrv *grpc.Server
	var grpcListener net.Listener
	if s.cfg.GRPCAddress != "" {
		var err error
		grpcListener, err = net.Listen("tcp", s.cfg.GRPCAddress)
		if err != nil {
			return fmt.Errorf("listen gRPC: %w", err)
		}
		grpcSrv = s.newGRPCServer()
	}

	loopCtx, stopLoop := context.WithCancel(ctx)
	defer stopLoop()

	var storeLoop sync.WaitGroup
	if s.cfg.StoreInterval > 0 && s.fileStorage != nil {
		storeLoop.Add(1)
		go func() {
			defer storeLoop.Done()
			s.runStoreLoop(loopCtx)
		}()
	}

	srv := &http.Server{
		Addr:              s.cfg.ServerAddress,
		Handler:           s.router,
		ReadHeaderTimeout: readHeaderTimeout,
		IdleTimeout:       idleTimeout,
	}

	errCh := make(chan error, 2)
	go func() {
		errCh <- srv.ListenAndServe()
	}()
	if grpcSrv != nil {
		go func() {
			errCh <- grpcSrv.Serve(grpcListener)
		}()
	}

	// Wait for a signal or for one of the servers to fail.
	var runErr error
	select {
	case runErr = <-errCh:
	case <-ctx.Done():
	}

	// Stop both servers at the same time, so each gets the full timeout and
	// every in-flight request is saved before the final write below.
	shutdownCtx, cancel := context.WithTimeout(context.Background(), s.shutdownTimeout)
	var grpcErr error
	grpcStopped := make(chan struct{})
	go func() {
		defer close(grpcStopped)
		grpcErr = stopGRPC(shutdownCtx, grpcSrv, s.forceStopTimeout)
	}()
	if err := srv.Shutdown(shutdownCtx); runErr == nil {
		runErr = err
	}
	<-grpcStopped
	cancel()
	if grpcErr != nil {
		runErr = errors.Join(runErr, grpcErr)
	}

	// The periodic saver and the final write must not share the file.
	stopLoop()
	storeLoop.Wait()

	if s.fileStorage != nil {
		if err := s.fileStorage.Save(s.storage); err != nil {
			err = fmt.Errorf("save metrics: %w", err)
			if runErr != nil {
				return errors.Join(runErr, err)
			}
			return err
		}
	}

	return runErr
}

func (s *Server) UseGRPCInterceptors(interceptors ...grpc.UnaryServerInterceptor) {
	s.grpcInterceptors = append(s.grpcInterceptors, interceptors...)
}

var errGRPCUnsupportedOption = errors.New("is not supported together with the gRPC server: it would accept metrics without the signature or encryption the HTTP API requires")

func checkGRPCPolicy(c *config.ServerConfig) error {
	if c.GRPCAddress == "" {
		return nil
	}
	if c.Key != "" {
		return fmt.Errorf("signing key (-k, KEY) %w", errGRPCUnsupportedOption)
	}
	if c.CryptoKey != "" {
		return fmt.Errorf("crypto key (-crypto-key, CRYPTO_KEY) %w", errGRPCUnsupportedOption)
	}

	return nil
}

// newGRPCServer creates the gRPC server with the Metrics service registered.
func (s *Server) newGRPCServer() *grpc.Server {
	srv := grpc.NewServer(grpc.ChainUnaryInterceptor(s.grpcInterceptors...))
	pb.RegisterMetricsServer(srv, grpcserver.New(s.handler))

	return srv
}

var errGRPCForceStopTimeout = errors.New("forced stop of the gRPC server did not finish in time")

func stopGRPC(ctx context.Context, srv *grpc.Server, forceTimeout time.Duration) error {
	if srv == nil {
		return nil
	}

	graceful := make(chan struct{})
	go func() {
		srv.GracefulStop()
		close(graceful)
	}()

	select {
	case <-graceful:
		return nil
	case <-ctx.Done():
	}

	timeoutErr := fmt.Errorf("stop gRPC server gracefully: %w", ctx.Err())

	forced := make(chan struct{})
	go func() {
		srv.Stop()
		close(forced)
	}()

	timer := time.NewTimer(forceTimeout)
	defer timer.Stop()

	select {
	case <-forced:
		return timeoutErr
	case <-timer.C:
		return errors.Join(timeoutErr, errGRPCForceStopTimeout)
	}
}

// StopAudit waits until all queued audit events are delivered and stops the
// audit workers. Call it after Run returns, so no new events are queued.
// It does nothing if audit is disabled.
func (s *Server) StopAudit() error {
	if s.auditCloser == nil {
		return nil
	}

	return s.auditCloser.Close()
}

// StopDB closes the database connection. It does nothing if the server does
// not use PostgreSQL.
func (s *Server) StopDB() error {
	if s.closer == nil { // Use storage(type).PostgresStorage.db
		return nil
	}
	return s.closer.Close()
}

func (s *Server) useMiddlewares(middlewares ...func(http.Handler) http.Handler) {
	s.router.Use(middlewares...)
}

func (s *Server) setHandlers() {
	s.router.Post("/update/{metricsType}/{metricsName}/{metricsValue}", s.handler.PostMetrics)
	s.router.Post("/update", s.handler.UpdateEndpoint)
	s.router.Post("/update/", s.handler.UpdateEndpoint) // Keep for autotests
	s.router.Post("/updates", s.handler.UpdatesEndpoint)
	s.router.Post("/updates/", s.handler.UpdatesEndpoint) // Keep for autotests
	s.router.Post("/value", s.handler.ValueEndpoint)
	s.router.Post("/value/", s.handler.ValueEndpoint) // Keep for autotests
	s.router.Get("/", s.handler.MainPage)
	s.router.Get("/value/{metricsType}/{metricsName}", s.handler.MetricsValue)
	s.router.Get("/ping", s.handler.PingEndpoint)
}

func (s *Server) runStoreLoop(ctx context.Context) {
	ticker := time.NewTicker(s.cfg.StoreInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := s.fileStorage.Save(s.storage); err != nil {
				log.Printf("save metrics error: %v", err)
			}
		}
	}
}

func defineMode(c *config.ServerConfig) storageMode {
	if c.DatabaseDSN != "" {
		return postgresMode
	}

	if c.FileStoragePath != "" {
		return fileMode
	}

	return memoryMode
}

// newAuditNotifier builds the audit publisher from the config.
// Every receiver is wrapped in an AsyncObserver, so audit never blocks request handling.
// It returns nils (audit disabled) if neither the audit file nor the audit URL is set,
// and an error if the audit file cannot be opened.
// The returned io.Closer must be closed on shutdown to flush the queued events and close the file.
func newAuditNotifier(c *config.ServerConfig) (audit.Notifier, io.Closer, error) {
	var observers []audit.Observer
	if c.AuditFilePath != "" {
		fo, err := audit.NewFileObserver(c.AuditFilePath)
		if err != nil {
			return nil, nil, err
		}
		observers = append(observers, audit.NewAsyncObserver(fo, auditQueueSize))
	}
	if c.AuditURL != "" {
		observers = append(observers, audit.NewAsyncObserver(audit.NewHTTPObserver(c.AuditURL), auditQueueSize))
	}

	if len(observers) == 0 {
		return nil, nil, nil
	}

	p := audit.NewPublisher(observers...)

	return p, p, nil
}
