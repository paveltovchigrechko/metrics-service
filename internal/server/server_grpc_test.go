package server

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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
