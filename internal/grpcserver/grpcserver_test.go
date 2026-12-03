package grpcserver

import (
	"context"
	"errors"
	"net"
	"sync"
	"testing"

	"github.com/paveltovchigrechko/metrics-service/internal/model"
	pb "github.com/paveltovchigrechko/metrics-service/internal/proto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

// fakeUpdater records the batches it gets.
type fakeUpdater struct {
	mu      sync.Mutex
	batches [][]model.Metrics
	ips     []string
	err     error
}

func (f *fakeUpdater) UpdateBatch(_ context.Context, metrics []model.Metrics, clientIP string) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.batches = append(f.batches, metrics)
	f.ips = append(f.ips, clientIP)

	return f.err
}

func (f *fakeUpdater) calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return len(f.batches)
}

// startServer serves the Metrics service over an in-memory connection and
// returns a client for it.
func startServer(t *testing.T, updater BatchUpdater, interceptors ...grpc.UnaryServerInterceptor) pb.MetricsClient {
	t.Helper()

	listener := bufconn.Listen(1 << 20)
	srv := grpc.NewServer(grpc.ChainUnaryInterceptor(interceptors...))
	pb.RegisterMetricsServer(srv, New(updater))
	go srv.Serve(listener)
	t.Cleanup(srv.Stop)

	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return listener.Dial() }),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	require.NoError(t, err)
	t.Cleanup(func() { conn.Close() })

	return pb.NewMetricsClient(conn)
}

func request(metrics ...*pb.Metric) *pb.UpdateMetricsRequest {
	return &pb.UpdateMetricsRequest{Metrics: metrics}
}

func withIP(ctx context.Context, ip string) context.Context {
	return metadata.AppendToOutgoingContext(ctx, pb.RealIPMetadataKey, ip)
}

func TestServer_UpdateMetrics(t *testing.T) {
	t.Run("passes the batch to the updater as model metrics", func(t *testing.T) {
		updater := &fakeUpdater{}
		client := startServer(t, updater)

		_, err := client.UpdateMetrics(context.Background(), request(
			&pb.Metric{Id: "PollCount", Type: pb.Metric_COUNTER, Delta: 4},
			&pb.Metric{Id: "Alloc", Type: pb.Metric_GAUGE, Value: 2.5},
		))

		require.NoError(t, err)
		require.Equal(t, 1, updater.calls())
		batch := updater.batches[0]
		require.Len(t, batch, 2)
		assert.Equal(t, "PollCount", batch[0].ID)
		assert.Equal(t, model.Counter, batch[0].MType)
		assert.Equal(t, int64(4), *batch[0].Delta)
		assert.Nil(t, batch[0].Value)
		assert.Equal(t, "Alloc", batch[1].ID)
		assert.Equal(t, model.Gauge, batch[1].MType)
		assert.Equal(t, 2.5, *batch[1].Value)
		assert.Nil(t, batch[1].Delta)
	})

	t.Run("an empty request is accepted", func(t *testing.T) {
		updater := &fakeUpdater{}
		client := startServer(t, updater)

		_, err := client.UpdateMetrics(context.Background(), request())

		require.NoError(t, err)
		require.Equal(t, 1, updater.calls())
		assert.Empty(t, updater.batches[0])
	})

	t.Run("an unknown metric type is InvalidArgument", func(t *testing.T) {
		updater := &fakeUpdater{}
		client := startServer(t, updater)

		_, err := client.UpdateMetrics(context.Background(), request(&pb.Metric{Id: "X", Type: pb.Metric_MType(9)}))

		assert.Equal(t, codes.InvalidArgument, status.Code(err))
		assert.Zero(t, updater.calls())
	})

	t.Run("a validation error of the updater is InvalidArgument", func(t *testing.T) {
		updater := &fakeUpdater{err: model.ErrEmptyMetricsID}
		client := startServer(t, updater)

		_, err := client.UpdateMetrics(context.Background(), request(&pb.Metric{Type: pb.Metric_GAUGE}))

		assert.Equal(t, codes.InvalidArgument, status.Code(err))
	})

	t.Run("a storage failure is Internal", func(t *testing.T) {
		updater := &fakeUpdater{err: errors.New("disk is gone")}
		client := startServer(t, updater)

		_, err := client.UpdateMetrics(context.Background(), request(&pb.Metric{Id: "A", Type: pb.Metric_GAUGE}))

		assert.Equal(t, codes.Internal, status.Code(err))
	})
}

func TestPeerIP(t *testing.T) {
	testCases := []struct {
		name string
		addr net.Addr
		want string
	}{
		{"IPv4 with port", &net.TCPAddr{IP: net.ParseIP("192.168.1.9"), Port: 5555}, "192.168.1.9"},
		{"IPv6 with port", &net.TCPAddr{IP: net.ParseIP("2001:db8::1"), Port: 5555}, "2001:db8::1"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := peer.NewContext(context.Background(), &peer.Peer{Addr: tc.addr})

			assert.Equal(t, tc.want, peerIP(ctx))
		})
	}

	t.Run("no peer", func(t *testing.T) {
		assert.Empty(t, peerIP(context.Background()))
	})
}

func TestServer_UpdateMetrics_AuditsPeerAddress(t *testing.T) {
	updater := &fakeUpdater{}
	srv := New(updater)
	ctx := peer.NewContext(context.Background(), &peer.Peer{Addr: &net.TCPAddr{IP: net.ParseIP("10.1.2.3"), Port: 4321}})

	_, err := srv.UpdateMetrics(ctx, request(&pb.Metric{Id: "A", Type: pb.Metric_GAUGE}))

	require.NoError(t, err)
	assert.Equal(t, []string{"10.1.2.3"}, updater.ips)
}

func TestTrustedSubnetInterceptor(t *testing.T) {
	testCases := []struct {
		name     string
		cidr     string
		md       []string // key/value pairs for the call metadata
		wantCode codes.Code
	}{
		{"address inside the subnet", "192.168.1.0/24", []string{pb.RealIPMetadataKey, "192.168.1.77"}, codes.OK},
		{"first address", "192.168.1.0/24", []string{pb.RealIPMetadataKey, "192.168.1.0"}, codes.OK},
		{"last address", "192.168.1.0/24", []string{pb.RealIPMetadataKey, "192.168.1.255"}, codes.OK},
		{"address outside the subnet", "192.168.1.0/24", []string{pb.RealIPMetadataKey, "192.168.2.1"}, codes.PermissionDenied},
		{"address with spaces", "192.168.1.0/24", []string{pb.RealIPMetadataKey, " 192.168.1.5 "}, codes.OK},
		{"missing metadata", "192.168.1.0/24", nil, codes.PermissionDenied},
		{"other metadata only", "192.168.1.0/24", []string{"x-other", "192.168.1.5"}, codes.PermissionDenied},
		{"malformed address", "192.168.1.0/24", []string{pb.RealIPMetadataKey, "not-an-ip"}, codes.PermissionDenied},
		{"list of addresses", "192.168.1.0/24", []string{pb.RealIPMetadataKey, "192.168.1.5, 10.0.0.1"}, codes.PermissionDenied},
		{"IPv6 inside the subnet", "2001:db8::/32", []string{pb.RealIPMetadataKey, "2001:db8::1"}, codes.OK},
		{"IPv6 outside the subnet", "2001:db8::/32", []string{pb.RealIPMetadataKey, "2001:dead::1"}, codes.PermissionDenied},
		{"IPv4 against an IPv6 subnet", "2001:db8::/32", []string{pb.RealIPMetadataKey, "192.168.1.5"}, codes.PermissionDenied},
		{"single-address subnet", "10.1.2.3/32", []string{pb.RealIPMetadataKey, "10.1.2.3"}, codes.OK},
		{"empty subnet allows everyone", "", []string{pb.RealIPMetadataKey, "8.8.8.8"}, codes.OK},
		{"empty subnet allows missing metadata", "", nil, codes.OK},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			interceptor, err := TrustedSubnetInterceptor(tc.cidr)
			require.NoError(t, err)
			updater := &fakeUpdater{}
			client := startServer(t, updater, interceptor)

			ctx := context.Background()
			if tc.md != nil {
				ctx = metadata.AppendToOutgoingContext(ctx, tc.md...)
			}
			_, err = client.UpdateMetrics(ctx, request(&pb.Metric{Id: "A", Type: pb.Metric_GAUGE, Value: 1}))

			assert.Equal(t, tc.wantCode, status.Code(err), "error: %v", err)
			if tc.wantCode == codes.OK {
				assert.Equal(t, 1, updater.calls())
			} else {
				assert.Zero(t, updater.calls(), "the handler must not run for a refused call")
			}
		})
	}
}

func TestTrustedSubnetInterceptor_DeniedMessage(t *testing.T) {
	interceptor, err := TrustedSubnetInterceptor("10.0.0.0/8")
	require.NoError(t, err)
	client := startServer(t, &fakeUpdater{}, interceptor)

	_, err = client.UpdateMetrics(withIP(context.Background(), "192.168.1.1"), request())

	st, ok := status.FromError(err)
	require.True(t, ok)
	assert.Equal(t, codes.PermissionDenied, st.Code())
	assert.Contains(t, st.Message(), "trusted subnet")
}

func TestTrustedSubnetInterceptor_InvalidCIDR(t *testing.T) {
	for _, cidr := range []string{"192.168.1.1", "192.168.1.0/33", "nope", "192.168.1.0/"} {
		t.Run(cidr, func(t *testing.T) {
			interceptor, err := TrustedSubnetInterceptor(cidr)

			assert.Error(t, err)
			assert.Nil(t, interceptor)
		})
	}
}
