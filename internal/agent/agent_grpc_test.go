package agent

import (
	"context"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/paveltovchigrechko/metrics-service/internal/config"
	"github.com/paveltovchigrechko/metrics-service/internal/encryption/encryptiontest"
	"github.com/paveltovchigrechko/metrics-service/internal/grpcserver"
	pb "github.com/paveltovchigrechko/metrics-service/internal/proto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// capturedCall is one UpdateMetrics call seen by fakeMetricsServer.
type capturedCall struct {
	req *pb.UpdateMetricsRequest
	md  metadata.MD
}

// fakeMetricsServer records the calls it gets.
type fakeMetricsServer struct {
	pb.UnimplementedMetricsServer

	mu    sync.Mutex
	calls []capturedCall
}

func (f *fakeMetricsServer) UpdateMetrics(ctx context.Context, req *pb.UpdateMetricsRequest) (*pb.UpdateMetricsResponse, error) {
	md, _ := metadata.FromIncomingContext(ctx)

	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, capturedCall{req: req, md: md})

	return &pb.UpdateMetricsResponse{}, nil
}

func (f *fakeMetricsServer) captured() []capturedCall {
	f.mu.Lock()
	defer f.mu.Unlock()

	return append([]capturedCall(nil), f.calls...)
}

// startFakeGRPCServer serves a fakeMetricsServer on a free local port.
func startFakeGRPCServer(t *testing.T, interceptors ...grpc.UnaryServerInterceptor) (addr string, fake *fakeMetricsServer) {
	t.Helper()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	return listener.Addr().String(), serveFakeGRPC(t, listener, interceptors...)
}

// serveFakeGRPC serves a fakeMetricsServer on listener.
func serveFakeGRPC(t *testing.T, listener net.Listener, interceptors ...grpc.UnaryServerInterceptor) *fakeMetricsServer {
	t.Helper()

	fake := &fakeMetricsServer{}
	srv := grpc.NewServer(grpc.ChainUnaryInterceptor(interceptors...))
	pb.RegisterMetricsServer(srv, fake)
	go srv.Serve(listener)
	t.Cleanup(srv.Stop)

	return fake
}

func newTestGRPCAgent(t *testing.T, addr string, args ...string) *Agent {
	t.Helper()

	a := newTestAgent(t, append([]string{"-g", addr}, args...)...)
	t.Cleanup(func() { a.Close() })
	a.grpcTimeout = 3 * time.Second

	return a
}

func TestSendMetricsGRPC(t *testing.T) {
	t.Run("all metrics go in one request", func(t *testing.T) {
		addr, fake := startFakeGRPCServer(t)
		a := newTestGRPCAgent(t, addr)

		require.NoError(t, a.send(testMetrics(t)))

		calls := fake.captured()
		require.Len(t, calls, 1, "the batch must be sent in a single call")
		require.Len(t, calls[0].req.Metrics, 2)
		counter, gauge := calls[0].req.Metrics[0], calls[0].req.Metrics[1]
		assert.Equal(t, "PollCount", counter.Id)
		assert.Equal(t, pb.Metric_COUNTER, counter.Type)
		assert.Equal(t, int64(3), counter.Delta)
		assert.Equal(t, "Alloc", gauge.Id)
		assert.Equal(t, pb.Metric_GAUGE, gauge.Type)
		assert.Equal(t, 42.5, gauge.Value)
	})

	t.Run("the request carries the host address in x-real-ip", func(t *testing.T) {
		addr, fake := startFakeGRPCServer(t)
		a := newTestGRPCAgent(t, addr)
		wantIP, err := a.hostIP()
		require.NoError(t, err)

		require.NoError(t, a.send(testMetrics(t)))

		calls := fake.captured()
		require.Len(t, calls, 1)
		assert.Equal(t, []string{wantIP}, calls[0].md.Get(pb.RealIPMetadataKey))
		assert.Equal(t, "127.0.0.1", wantIP, "the local server is reached through the loopback interface")
	})

	t.Run("an empty batch sends nothing", func(t *testing.T) {
		addr, fake := startFakeGRPCServer(t)
		a := newTestGRPCAgent(t, addr)

		require.NoError(t, a.send(nil))

		assert.Empty(t, fake.captured())
	})

	t.Run("an unknown metric type is not sent", func(t *testing.T) {
		addr, fake := startFakeGRPCServer(t)
		a := newTestGRPCAgent(t, addr)
		metrics := testMetrics(t)
		metrics[0].MType = "histogram"

		assert.Error(t, a.send(metrics))
		assert.Empty(t, fake.captured())
	})

	t.Run("gRPC is used instead of HTTP when both addresses are set", func(t *testing.T) {
		httpAddr, lastHTTP := newCaptureServer(t)
		addr, fake := startFakeGRPCServer(t)
		a := newTestGRPCAgent(t, addr, "-a", httpAddr)

		require.NoError(t, a.send(testMetrics(t)))

		assert.Len(t, fake.captured(), 1)
		assert.Empty(t, lastHTTP().body, "no HTTP request is expected")
	})
}

func TestSendMetricsGRPC_TrustedSubnet(t *testing.T) {
	newServer := func(t *testing.T, cidr string) (string, *fakeMetricsServer) {
		t.Helper()

		interceptor, err := grpcserver.TrustedSubnetInterceptor(cidr)
		require.NoError(t, err)

		return startFakeGRPCServer(t, interceptor)
	}

	t.Run("accepted when the agent is in the trusted subnet", func(t *testing.T) {
		addr, fake := newServer(t, "127.0.0.0/8")
		a := newTestGRPCAgent(t, addr)

		require.NoError(t, a.send(testMetrics(t)))

		assert.Len(t, fake.captured(), 1)
	})

	t.Run("PermissionDenied outside the subnet is returned and not retried", func(t *testing.T) {
		addr, fake := newServer(t, "10.0.0.0/8")
		a := newTestGRPCAgent(t, addr)

		start := time.Now()
		err := a.send(testMetrics(t))

		require.Error(t, err)
		assert.Equal(t, codes.PermissionDenied, status.Code(err), "the gRPC status must stay reachable through the wrapped error")
		assert.Empty(t, fake.captured())
		assert.Less(t, time.Since(start), time.Second, "a refused call must not be retried")
	})
}

func TestSendMetricsGRPC_UnreachableServer(t *testing.T) {
	// A closed port: grab a free one and release it.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := listener.Addr().String()
	require.NoError(t, listener.Close())

	a := newTestGRPCAgent(t, addr)
	a.grpcTimeout = 300 * time.Millisecond

	start := time.Now()
	err = a.send(testMetrics(t))

	require.Error(t, err)
	assert.Contains(t, err.Error(), "gRPC UpdateMetrics")
	assert.Less(t, time.Since(start), 3*time.Second, "the call must fail fast and not be retried")
}

// TestSendMetricsGRPC_UnavailableIsNotRetried: UNAVAILABLE can mean the server
// applied the batch and the response was lost, so the agent must send it once.
func TestSendMetricsGRPC_UnavailableIsNotRetried(t *testing.T) {
	var calls atomic.Int32
	failing := func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, _ grpc.UnaryHandler) (any, error) {
		calls.Add(1)
		return nil, status.Error(codes.Unavailable, "connection dropped")
	}
	addr, _ := startFakeGRPCServer(t, failing)
	a := newTestGRPCAgent(t, addr)

	err := a.send(testMetrics(t))

	require.Error(t, err)
	assert.Equal(t, codes.Unavailable, status.Code(err))
	assert.Equal(t, int32(1), calls.Load(), "a counter delta must not be sent twice")
}

func TestNewAgent_GRPC(t *testing.T) {
	t.Run("uses gRPC when the address is set", func(t *testing.T) {
		a := newTestAgent(t, "-g", "localhost:3200")
		defer a.Close()

		assert.NotNil(t, a.grpcClient)
		assert.Equal(t, "localhost:3200", a.targetAddr())
		assert.Equal(t, grpcCallTimeout, a.grpcTimeout)
	})

	t.Run("uses HTTP without the address", func(t *testing.T) {
		a := newTestAgent(t, "-a", "localhost:8081")

		assert.Nil(t, a.grpcClient)
		assert.Equal(t, "localhost:8081", a.targetAddr())
		assert.NoError(t, a.Close(), "closing an HTTP agent is a no-op")
	})

	t.Run("Close can be called twice on an HTTP agent", func(t *testing.T) {
		a := newTestAgent(t)

		assert.NoError(t, a.Close())
		assert.NoError(t, a.Close())
	})

	t.Run("refuses an encryption key", func(t *testing.T) {
		publicPath, _, _ := encryptiontest.WriteKeyFiles(t)
		cfg, err := config.SetAgentConfig([]string{"-g", "localhost:3200", "-crypto-key", publicPath})
		require.NoError(t, err)

		a, err := NewAgent(cfg)

		require.Error(t, err)
		assert.ErrorIs(t, err, errGRPCUnsupportedOption)
		assert.Contains(t, err.Error(), "crypto key")
		assert.Nil(t, a)
	})

	t.Run("refuses a signing key", func(t *testing.T) {
		cfg, err := config.SetAgentConfig([]string{"-g", "localhost:3200", "-k", "secret"})
		require.NoError(t, err)

		a, err := NewAgent(cfg)

		require.Error(t, err)
		assert.ErrorIs(t, err, errGRPCUnsupportedOption)
		assert.Contains(t, err.Error(), "signing key")
		assert.Nil(t, a)
	})
}

func TestRun_GRPC(t *testing.T) {
	addr, fake := startFakeGRPCServer(t)
	a := newTestGRPCAgent(t, addr, "-l", "1")
	a.cfg.ReportInterval = 20 * time.Millisecond
	a.cfg.PollInterval = 10 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		a.Run(ctx)
		close(done)
	}()

	require.Eventually(t, func() bool { return len(fake.captured()) > 0 }, 3*time.Second, 10*time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("agent did not stop")
	}

	call := fake.captured()[0]
	assert.Greater(t, len(call.req.Metrics), 2, "a whole batch of runtime metrics is sent at once")
	assert.NotEmpty(t, call.md.Get(pb.RealIPMetadataKey))
	require.NoError(t, a.Close())
}
