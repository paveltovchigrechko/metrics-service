package server

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/paveltovchigrechko/metrics-service/internal/config"
	"github.com/paveltovchigrechko/metrics-service/internal/grpcserver"
	"github.com/paveltovchigrechko/metrics-service/internal/model"
	pb "github.com/paveltovchigrechko/metrics-service/internal/proto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// runServe starts srv.serve and returns a function that stops it and returns
// the error of serve.
func runServe(t *testing.T, srv *Server) (stop func() error) {
	t.Helper()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.serve(ctx) }()

	stopped := false
	stop = func() error {
		stopped = true
		cancel()
		select {
		case err := <-done:
			return err
		case <-time.After(5 * time.Second):
			t.Fatal("server did not stop")
			return nil
		}
	}
	t.Cleanup(func() {
		if !stopped {
			_ = stop()
		}
	})

	return stop
}

// dialGRPC returns a client for addr. Calls wait until the server is ready.
func dialGRPC(t *testing.T, addr string) pb.MetricsClient {
	t.Helper()

	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { conn.Close() })

	return pb.NewMetricsClient(conn)
}

func update(client pb.MetricsClient, ctx context.Context, metrics ...*pb.Metric) error {
	callCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	_, err := client.UpdateMetrics(callCtx, &pb.UpdateMetricsRequest{Metrics: metrics}, grpc.WaitForReady(true))
	return err
}

func TestServe_GRPC(t *testing.T) {
	t.Run("a gRPC update is visible through the HTTP API", func(t *testing.T) {
		cfg := &config.ServerConfig{ServerAddress: freeAddr(t), GRPCAddress: freeAddr(t)}
		srv, err := New(cfg)
		require.NoError(t, err)
		runServe(t, srv)
		client := dialGRPC(t, cfg.GRPCAddress)

		require.NoError(t, update(client, context.Background(),
			&pb.Metric{Id: "PollCount", Type: pb.Metric_COUNTER, Delta: 3},
			&pb.Metric{Id: "Alloc", Type: pb.Metric_GAUGE, Value: 42.5},
		))
		require.NoError(t, update(client, context.Background(),
			&pb.Metric{Id: "PollCount", Type: pb.Metric_COUNTER, Delta: 4},
		))

		for path, want := range map[string]string{
			"/value/counter/PollCount": "7",
			"/value/gauge/Alloc":       "42.5",
		} {
			w := httptest.NewRecorder()
			srv.router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
			require.Equal(t, http.StatusOK, w.Code, path)
			assert.Equal(t, want, w.Body.String(), path)
		}
	})

	t.Run("an invalid metric is InvalidArgument and is not stored", func(t *testing.T) {
		cfg := &config.ServerConfig{ServerAddress: freeAddr(t), GRPCAddress: freeAddr(t)}
		srv, err := New(cfg)
		require.NoError(t, err)
		runServe(t, srv)
		client := dialGRPC(t, cfg.GRPCAddress)

		err = update(client, context.Background(),
			&pb.Metric{Id: "Good", Type: pb.Metric_GAUGE, Value: 1},
			&pb.Metric{Id: "", Type: pb.Metric_GAUGE, Value: 2},
		)

		assert.Equal(t, codes.InvalidArgument, status.Code(err))
		all, getErr := srv.storage.GetAllMetrics(context.Background())
		require.NoError(t, getErr)
		assert.Empty(t, all, "a batch with an invalid metric must not be stored partly")
	})

	t.Run("the file is saved after every update when StoreInterval is 0", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "metrics.json")
		cfg := &config.ServerConfig{ServerAddress: freeAddr(t), GRPCAddress: freeAddr(t), FileStoragePath: path}
		srv, err := New(cfg)
		require.NoError(t, err)
		runServe(t, srv)
		client := dialGRPC(t, cfg.GRPCAddress)

		require.NoError(t, update(client, context.Background(), &pb.Metric{Id: "Hits", Type: pb.Metric_COUNTER, Delta: 9}))

		data, err := os.ReadFile(path)
		require.NoError(t, err)
		var saved []model.Metrics
		require.NoError(t, json.Unmarshal(data, &saved))
		require.Len(t, saved, 1)
		assert.Equal(t, "Hits", saved[0].ID)
		assert.Equal(t, int64(9), *saved[0].Delta)
	})

	t.Run("unsaved metrics are written when the server stops", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "metrics.json")
		cfg := &config.ServerConfig{
			ServerAddress:   freeAddr(t),
			GRPCAddress:     freeAddr(t),
			FileStoragePath: path,
			StoreInterval:   time.Hour, // The ticker must not be what writes the file.
		}
		srv, err := New(cfg)
		require.NoError(t, err)
		stop := runServe(t, srv)
		client := dialGRPC(t, cfg.GRPCAddress)

		require.NoError(t, update(client, context.Background(), &pb.Metric{Id: "Hits", Type: pb.Metric_COUNTER, Delta: 5}))
		_, err = os.Stat(path)
		require.ErrorIs(t, err, os.ErrNotExist)

		require.NoError(t, stop())

		data, err := os.ReadFile(path)
		require.NoError(t, err)
		var saved []model.Metrics
		require.NoError(t, json.Unmarshal(data, &saved))
		require.Len(t, saved, 1)
		assert.Equal(t, int64(5), *saved[0].Delta)
	})

	t.Run("without GRPCAddress nothing listens for gRPC", func(t *testing.T) {
		cfg := &config.ServerConfig{ServerAddress: freeAddr(t)}
		srv, err := New(cfg)
		require.NoError(t, err)
		stop := runServe(t, srv)

		assert.NoError(t, stop())
	})
}

func TestServe_GRPCTrustedSubnet(t *testing.T) {
	newServer := func(t *testing.T, cidr string) (*Server, pb.MetricsClient) {
		t.Helper()

		cfg := &config.ServerConfig{ServerAddress: freeAddr(t), GRPCAddress: freeAddr(t), TrustedSubnet: cidr}
		srv, err := New(cfg)
		require.NoError(t, err)
		interceptor, err := grpcserver.TrustedSubnetInterceptor(cidr)
		require.NoError(t, err)
		srv.UseGRPCInterceptors(interceptor)
		runServe(t, srv)

		return srv, dialGRPC(t, cfg.GRPCAddress)
	}
	metric := &pb.Metric{Id: "Hits", Type: pb.Metric_COUNTER, Delta: 1}

	t.Run("a trusted agent is accepted", func(t *testing.T) {
		srv, client := newServer(t, "10.0.0.0/8")
		ctx := metadata.AppendToOutgoingContext(context.Background(), pb.RealIPMetadataKey, "10.1.2.3")

		require.NoError(t, update(client, ctx, metric))

		all, err := srv.storage.GetAllMetrics(context.Background())
		require.NoError(t, err)
		assert.Len(t, all, 1)
	})

	t.Run("an untrusted agent gets PermissionDenied and nothing is stored", func(t *testing.T) {
		srv, client := newServer(t, "10.0.0.0/8")
		ctx := metadata.AppendToOutgoingContext(context.Background(), pb.RealIPMetadataKey, "192.168.1.1")

		err := update(client, ctx, metric)

		assert.Equal(t, codes.PermissionDenied, status.Code(err))
		all, getErr := srv.storage.GetAllMetrics(context.Background())
		require.NoError(t, getErr)
		assert.Empty(t, all)
	})

	t.Run("an agent without an address gets PermissionDenied", func(t *testing.T) {
		_, client := newServer(t, "10.0.0.0/8")

		err := update(client, context.Background(), metric)

		assert.Equal(t, codes.PermissionDenied, status.Code(err))
	})
}

// blockingInterceptor holds every call until release is closed. It ignores the
// context of the call on purpose, like a handler stuck in a call that cannot
// be cancelled. entered is closed when the first call gets here.
func blockingInterceptor(entered chan<- struct{}, release <-chan struct{}) grpc.UnaryServerInterceptor {
	var once sync.Once

	return func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, next grpc.UnaryHandler) (any, error) {
		once.Do(func() { close(entered) })
		<-release

		return next(ctx, req)
	}
}

// TestServe_BlockedRPCDoesNotHoldShutdown: an RPC that never finishes and does
// not react to cancellation must not stop the server from shutting down. The
// timeout bounds the wait, and the forced stop does not extend it.
func TestServe_BlockedRPCDoesNotHoldShutdown(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })

	cfg := &config.ServerConfig{ServerAddress: freeAddr(t), GRPCAddress: freeAddr(t)}
	srv, err := New(cfg)
	require.NoError(t, err)
	srv.shutdownTimeout = 200 * time.Millisecond
	srv.forceStopTimeout = 200 * time.Millisecond
	srv.UseGRPCInterceptors(blockingInterceptor(entered, release))

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	served := make(chan error, 1)
	go func() { served <- srv.serve(ctx) }()

	client := dialGRPC(t, cfg.GRPCAddress)
	rpcDone := make(chan error, 1)
	go func() {
		rpcDone <- update(client, context.Background(), &pb.Metric{Id: "Hits", Type: pb.Metric_COUNTER, Delta: 1})
	}()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("the RPC did not reach the handler")
	}

	start := time.Now()
	cancel()

	select {
	case err := <-served:
		assert.ErrorIs(t, err, context.DeadlineExceeded, "the shutdown must report that it ran out of time")
		assert.NotErrorIs(t, err, errGRPCForceStopTimeout, "the forced stop itself works here")
	case <-time.After(3 * time.Second):
		t.Fatal("serve did not return: a blocked RPC holds the shutdown")
	}
	assert.Less(t, time.Since(start), srv.shutdownTimeout+srv.forceStopTimeout+time.Second)

	select {
	case err := <-rpcDone:
		assert.Error(t, err, "the client of a cut RPC must get an error")
	case <-time.After(3 * time.Second):
		t.Fatal("the client of the blocked RPC is still waiting")
	}
}

type okMetricsServer struct{ pb.UnimplementedMetricsServer }

func (okMetricsServer) UpdateMetrics(context.Context, *pb.UpdateMetricsRequest) (*pb.UpdateMetricsResponse, error) {
	return &pb.UpdateMetricsResponse{}, nil
}

// startRawGRPC serves a trivial Metrics service with the given options and
// returns the server and its address.
func startRawGRPC(t *testing.T, opts ...grpc.ServerOption) (*grpc.Server, string) {
	t.Helper()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	srv := grpc.NewServer(opts...)
	pb.RegisterMetricsServer(srv, okMetricsServer{})
	go srv.Serve(listener)
	t.Cleanup(srv.Stop)

	return srv, listener.Addr().String()
}

func TestStopGRPC(t *testing.T) {
	const forceTimeout = 200 * time.Millisecond

	t.Run("nil server", func(t *testing.T) {
		assert.NoError(t, stopGRPC(context.Background(), nil, forceTimeout))
	})

	t.Run("an idle server stops gracefully", func(t *testing.T) {
		srv, _ := startRawGRPC(t)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		start := time.Now()

		require.NoError(t, stopGRPC(ctx, srv, forceTimeout))
		assert.Less(t, time.Since(start), time.Second)
	})

	t.Run("a call that finishes in time is waited for", func(t *testing.T) {
		entered := make(chan struct{})
		release := make(chan struct{})
		srv, addr := startRawGRPC(t, grpc.ChainUnaryInterceptor(blockingInterceptor(entered, release)))
		client := dialGRPC(t, addr)
		rpcDone := make(chan error, 1)
		go func() { rpcDone <- update(client, context.Background(), &pb.Metric{Id: "A", Type: pb.Metric_GAUGE}) }()
		<-entered

		time.AfterFunc(100*time.Millisecond, func() { close(release) })
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		require.NoError(t, stopGRPC(ctx, srv, forceTimeout), "a graceful stop is not an error")
		assert.NoError(t, <-rpcDone, "the call must not be cut")
	})

	t.Run("a call that ignores cancellation is cut when the time is over", func(t *testing.T) {
		entered := make(chan struct{})
		release := make(chan struct{})
		srv, addr := startRawGRPC(t, grpc.ChainUnaryInterceptor(blockingInterceptor(entered, release)))
		t.Cleanup(func() { close(release) }) // Cleanups run last to first: release before srv.Stop.
		client := dialGRPC(t, addr)
		rpcDone := make(chan error, 1)
		go func() { rpcDone <- update(client, context.Background(), &pb.Metric{Id: "A", Type: pb.Metric_GAUGE}) }()
		<-entered

		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		start := time.Now()

		err := stopGRPC(ctx, srv, forceTimeout)

		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.NotErrorIs(t, err, errGRPCForceStopTimeout)
		assert.Less(t, time.Since(start), 200*time.Millisecond+forceTimeout+time.Second, "the stuck handler must not extend the stop")
		assert.Error(t, <-rpcDone, "the client of a cut call gets an error")
	})

	t.Run("a stuck forced stop is bounded too", func(t *testing.T) {
		// WaitForHandlers makes Stop wait for the handlers, so with a handler
		// that never returns neither GracefulStop nor Stop can finish.
		entered := make(chan struct{})
		release := make(chan struct{})
		srv, addr := startRawGRPC(t,
			grpc.WaitForHandlers(true),
			grpc.ChainUnaryInterceptor(blockingInterceptor(entered, release)),
		)
		// Cleanups run last to first: the handler must be released before the
		// srv.Stop of startRawGRPC, which waits for it with WaitForHandlers.
		t.Cleanup(func() { close(release) })
		client := dialGRPC(t, addr)
		go func() { _ = update(client, context.Background(), &pb.Metric{Id: "A", Type: pb.Metric_GAUGE}) }()
		<-entered

		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		returned := make(chan error, 1)
		start := time.Now()

		go func() { returned <- stopGRPC(ctx, srv, forceTimeout) }()

		select {
		case err := <-returned:
			require.ErrorIs(t, err, context.DeadlineExceeded)
			require.ErrorIs(t, err, errGRPCForceStopTimeout)
			assert.Less(t, time.Since(start), 200*time.Millisecond+forceTimeout+time.Second)
		case <-time.After(3 * time.Second):
			t.Fatal("stopGRPC waits for a stuck Stop without a limit")
		}
	})
}

// TestNew_GRPCPolicy: the gRPC transport has neither HMAC nor body
// decryption, so the server must not start with gRPC and either key.
func TestNew_GRPCPolicy(t *testing.T) {
	t.Run("signing key with gRPC is rejected", func(t *testing.T) {
		srv, err := New(&config.ServerConfig{GRPCAddress: ":3200", Key: "secret"})

		require.ErrorIs(t, err, errGRPCUnsupportedOption)
		assert.Contains(t, err.Error(), "signing key")
		assert.Nil(t, srv)
	})

	t.Run("crypto key with gRPC is rejected", func(t *testing.T) {
		srv, err := New(&config.ServerConfig{GRPCAddress: ":3200", CryptoKey: "/keys/private.pem"})

		require.ErrorIs(t, err, errGRPCUnsupportedOption)
		assert.Contains(t, err.Error(), "crypto key")
		assert.Nil(t, srv)
	})

	t.Run("both keys with gRPC are rejected", func(t *testing.T) {
		_, err := New(&config.ServerConfig{GRPCAddress: ":3200", Key: "secret", CryptoKey: "/keys/private.pem"})

		assert.ErrorIs(t, err, errGRPCUnsupportedOption)
	})

	t.Run("the check runs before anything is opened", func(t *testing.T) {
		// A broken DSN would be a different error if New got as far as the database.
		_, err := New(&config.ServerConfig{GRPCAddress: ":3200", Key: "secret", DatabaseDSN: "not a dsn"})

		assert.ErrorIs(t, err, errGRPCUnsupportedOption)
	})

	t.Run("keys without gRPC are fine", func(t *testing.T) {
		srv, err := New(&config.ServerConfig{Key: "secret"})

		require.NoError(t, err)
		assert.NotNil(t, srv)
	})

	t.Run("gRPC without keys is fine", func(t *testing.T) {
		srv, err := New(&config.ServerConfig{GRPCAddress: ":3200"})

		require.NoError(t, err)
		assert.NotNil(t, srv)
	})
}

func TestServe_GRPCAddressInUse(t *testing.T) {
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { busy.Close() })

	srv, err := New(&config.ServerConfig{ServerAddress: freeAddr(t), GRPCAddress: busy.Addr().String()})
	require.NoError(t, err)

	err = srv.serve(context.Background())

	require.Error(t, err)
	assert.Contains(t, err.Error(), "listen gRPC")
}

func TestServe_HTTPAddressInUseStopsGRPC(t *testing.T) {
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { busy.Close() })

	grpcAddr := freeAddr(t)
	srv, err := New(&config.ServerConfig{ServerAddress: busy.Addr().String(), GRPCAddress: grpcAddr})
	require.NoError(t, err)

	done := make(chan error, 1)
	go func() { done <- srv.serve(context.Background()) }()

	select {
	case err := <-done:
		require.Error(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("serve did not return after the HTTP listener failed")
	}

	// The gRPC port must be free again.
	listener, err := net.Listen("tcp", grpcAddr)
	require.NoError(t, err)
	listener.Close()
}
