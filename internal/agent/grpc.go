package agent

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/paveltovchigrechko/metrics-service/internal/config"
	"github.com/paveltovchigrechko/metrics-service/internal/model"
	pb "github.com/paveltovchigrechko/metrics-service/internal/proto"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
)

// grpcCallTimeout limits one UpdateMetrics call, including its retries.
const grpcCallTimeout = 15 * time.Second

// grpcServiceConfig makes gRPC retry a call that failed with UNAVAILABLE (the
// server is down or restarting): up to 4 attempts, with a delay that grows
// from 1 to 5 seconds. It matches the retries of the HTTP client. Errors the
// server answered with, such as PERMISSION_DENIED, are not retried.
const grpcServiceConfig = `{
	"methodConfig": [{
		"name": [{"service": "metrics.Metrics"}],
		"retryPolicy": {
			"maxAttempts": 4,
			"initialBackoff": "1s",
			"maxBackoff": "5s",
			"backoffMultiplier": 2,
			"retryableStatusCodes": ["UNAVAILABLE"]
		}
	}]
}`

var errGRPCUnsupportedOption = errors.New("is not supported with gRPC: the metrics are not encrypted or signed on this transport")

// newGRPCClient connects to cfg.GRPCAddress. The connection is established
// lazily, so an unreachable server is not an error here: the calls fail and
// are retried instead.
//
// The gRPC transport sends plain protobuf. Rather than silently dropping a
// requested protection, it refuses a config with a body encryption key or an
// HMAC key.
func newGRPCClient(cfg *config.AgentConfig) (*grpc.ClientConn, error) {
	if cfg.CryptoKey != "" {
		return nil, fmt.Errorf("crypto key %w", errGRPCUnsupportedOption)
	}
	if cfg.Key != "" {
		return nil, fmt.Errorf("signing key %w", errGRPCUnsupportedOption)
	}

	conn, err := grpc.NewClient(cfg.GRPCAddress,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDefaultServiceConfig(grpcServiceConfig),
	)
	if err != nil {
		return nil, fmt.Errorf("create gRPC client for %s: %w", cfg.GRPCAddress, err)
	}

	return conn, nil
}

// Close releases the gRPC connection, if the agent uses gRPC. Call it after
// Run returns. It is safe to call on an agent that uses HTTP.
func (a *Agent) Close() error {
	if a.grpcConn == nil {
		return nil
	}

	return a.grpcConn.Close()
}

// targetAddr is the server address the agent sends to: the gRPC address if
// gRPC is configured, otherwise the HTTP one.
func (a *Agent) targetAddr() string {
	if a.cfg.GRPCAddress != "" {
		return a.cfg.GRPCAddress
	}

	return a.cfg.ServerAddress
}

// send delivers one batch of metrics over the configured transport.
func (a *Agent) send(metrics []model.Metrics) error {
	if a.grpcClient != nil {
		return a.sendMetricsGRPC(metrics)
	}

	return a.sendMetricsJSON(metrics, true)
}

// sendMetricsGRPC sends all metrics in one UpdateMetrics call, with the agent
// address in the x-real-ip metadata.
func (a *Agent) sendMetricsGRPC(metrics []model.Metrics) error {
	if len(metrics) == 0 {
		return nil
	}

	protoMetrics, err := pb.FromModel(metrics)
	if err != nil {
		return err
	}

	ip, err := a.hostIP()
	if err != nil {
		return err
	}

	// A call that is already started must finish even if the agent is being
	// stopped, so it does not use the context of Run.
	ctx, cancel := context.WithTimeout(context.Background(), a.grpcTimeout)
	defer cancel()
	ctx = metadata.AppendToOutgoingContext(ctx, pb.RealIPMetadataKey, ip)

	_, err = a.grpcClient.UpdateMetrics(ctx, &pb.UpdateMetricsRequest{Metrics: protoMetrics})
	if err != nil {
		return fmt.Errorf("gRPC UpdateMetrics: %w", err)
	}

	return nil
}
