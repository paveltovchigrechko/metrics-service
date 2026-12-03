package agent

import (
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/paveltovchigrechko/metrics-service/internal/grpcserver"
	"github.com/paveltovchigrechko/metrics-service/internal/middleware"
	pb "github.com/paveltovchigrechko/metrics-service/internal/proto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// listenIPv6Only listens on [::1] only: nothing accepts connections on
// 127.0.0.1 at this port. The tests that use it need the name "localhost" to
// resolve to both families, as it does on most hosts, so that a probe has the
// wrong choice to make. They are skipped where that does not hold.
func listenIPv6Only(t *testing.T) (listener net.Listener, localhostAddr string) {
	t.Helper()

	listener, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		t.Skipf("IPv6 loopback is not available: %v", err)
	}
	t.Cleanup(func() { listener.Close() })

	addrs, err := net.LookupHost("localhost")
	if err != nil || !slices.Contains(addrs, "::1") || !slices.Contains(addrs, "127.0.0.1") {
		t.Skipf("localhost does not resolve to both 127.0.0.1 and ::1: %v %v", addrs, err)
	}

	_, port, err := net.SplitHostPort(listener.Addr().String())
	require.NoError(t, err)

	return listener, net.JoinHostPort("localhost", port)
}

// startHTTPOn serves handler on an existing listener.
func startHTTPOn(t *testing.T, listener net.Listener, handler http.Handler) {
	t.Helper()

	server := httptest.NewUnstartedServer(handler)
	require.NoError(t, server.Listener.Close())
	server.Listener = listener
	server.Start()
	t.Cleanup(server.Close)
}

// TestHostIP_IPv6OnlyServer: the agent reaches "localhost" through ::1 because
// the server listens nowhere else, so ::1 is the address the server sees.
func TestHostIP_IPv6OnlyServer(t *testing.T) {
	listener, addr := listenIPv6Only(t)
	startHTTPOn(t, listener, http.NotFoundHandler())
	a := newTestAgent(t, "-a", addr)

	ip, err := a.hostIP()

	require.NoError(t, err)
	assert.Equal(t, "::1", ip)
}

func TestSendMetricsJSON_IPv6OnlyServer_TrustedSubnet(t *testing.T) {
	metrics := testMetrics(t)

	newServer := func(t *testing.T, cidr string) (addr string, handled *int) {
		t.Helper()

		listener, addr := listenIPv6Only(t)
		count := 0
		mw, err := middleware.TrustedSubnetMiddleware(cidr)
		require.NoError(t, err)
		startHTTPOn(t, listener, mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			count++
		})))

		return addr, &count
	}

	t.Run("accepted by an IPv6 subnet", func(t *testing.T) {
		addr, handled := newServer(t, "::1/128")
		a := newTestAgent(t, "-a", addr)

		require.NoError(t, a.sendMetricsJSON(metrics, true))
		assert.Equal(t, 1, *handled)
	})

	t.Run("refused by an IPv4 subnet", func(t *testing.T) {
		addr, handled := newServer(t, "127.0.0.0/8")
		a := newTestAgent(t, "-a", addr)

		err := a.sendMetricsJSON(metrics, true)

		require.Error(t, err)
		assert.Contains(t, err.Error(), "403")
		assert.Zero(t, *handled)
	})
}

func TestSendMetricsGRPC_IPv6OnlyServer_TrustedSubnet(t *testing.T) {
	newServer := func(t *testing.T, cidr string) (addr string, fake *fakeMetricsServer) {
		t.Helper()

		listener, addr := listenIPv6Only(t)
		interceptor, err := grpcserver.TrustedSubnetInterceptor(cidr)
		require.NoError(t, err)

		return addr, serveFakeGRPC(t, listener, interceptor)
	}

	t.Run("accepted by an IPv6 subnet", func(t *testing.T) {
		addr, fake := newServer(t, "::1/128")
		a := newTestGRPCAgent(t, addr)

		require.NoError(t, a.send(testMetrics(t)))

		calls := fake.captured()
		require.Len(t, calls, 1)
		assert.Equal(t, []string{"::1"}, calls[0].md.Get(pb.RealIPMetadataKey))
	})

	t.Run("refused by an IPv4 subnet", func(t *testing.T) {
		addr, fake := newServer(t, "127.0.0.0/8")
		a := newTestGRPCAgent(t, addr)

		assert.Error(t, a.send(testMetrics(t)))
		assert.Empty(t, fake.captured())
	})
}

// TestHostIP_UnreachableServer: with nobody to connect to, hostIP still gives
// an address, so the request can fail and be retried the usual way.
func TestHostIP_UnreachableServer(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := listener.Addr().String()
	require.NoError(t, listener.Close())
	a := newTestAgent(t, "-a", addr)

	ip, err := a.hostIP()

	require.NoError(t, err)
	assert.NotNil(t, net.ParseIP(ip), "hostIP returned %q", ip)
}

// TestSendMetricsJSON_RealIPOnEveryAttempt: the first attempt fails and the
// retry succeeds. Both carry X-Real-IP, which is set again before each attempt.
func TestSendMetricsJSON_RealIPOnEveryAttempt(t *testing.T) {
	var (
		mu       sync.Mutex
		attempts []string
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		attempts = append(attempts, r.Header.Get(middleware.RealIPHeader))
		first := len(attempts) == 1
		mu.Unlock()

		if first {
			// Drop the connection without an answer.
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				conn.Close()
			}
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)

	a := newTestAgent(t, "-a", server.Listener.Addr().String())
	a.client.SetRetryWaitTime(10 * time.Millisecond).SetRetryMaxWaitTime(20 * time.Millisecond)

	require.NoError(t, a.sendMetricsJSON(testMetrics(t), true))

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, attempts, 2, "the first attempt must have been retried")
	for i, got := range attempts {
		assert.NotNil(t, net.ParseIP(got), "attempt %s has X-Real-IP %q", strconv.Itoa(i+1), got)
	}
}
