// Package grpcserver implements the gRPC side of the metrics server: the
// Metrics service that accepts batches from agents, and the interceptor that
// admits only agents from a trusted subnet.
package grpcserver

import (
	"context"
	"errors"
	"net"
	"strings"

	"github.com/paveltovchigrechko/metrics-service/internal/model"
	pb "github.com/paveltovchigrechko/metrics-service/internal/proto"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

// BatchUpdater saves a batch of metrics. 
type BatchUpdater interface {
	UpdateBatch(ctx context.Context, metrics []model.Metrics, clientIP string) error
}

// Server implements the Metrics gRPC service.
type Server struct {
	pb.UnimplementedMetricsServer
	updater BatchUpdater
}

// New returns a Server that saves metrics with updater.
func New(updater BatchUpdater) *Server {
	return &Server{updater: updater}
}

// UpdateMetrics saves the metrics of the request as one batch.
func (s *Server) UpdateMetrics(ctx context.Context, req *pb.UpdateMetricsRequest) (*pb.UpdateMetricsResponse, error) {
	metrics, err := pb.ToModel(req.GetMetrics())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	if err := s.updater.UpdateBatch(ctx, metrics, peerIP(ctx)); err != nil {
		if model.IsValidationError(err) {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
		return nil, status.Error(codes.Internal, err.Error())
	}

	return &pb.UpdateMetricsResponse{}, nil
}

// peerIP returns the address of the connection the call came from, without
// the port.
func peerIP(ctx context.Context) string {
	p, ok := peer.FromContext(ctx)
	if !ok || p.Addr == nil {
		return ""
	}

	host, _, err := net.SplitHostPort(p.Addr.String())
	if err != nil {
		return p.Addr.String()
	}

	return host
}

var errUntrustedIP = errors.New("agent address is not in the trusted subnet")

// TrustedSubnetInterceptor returns a unary interceptor that lets a call
// through only if the agent address in the proto.RealIPMetadataKey metadata is
// inside the CIDR subnet.
func TrustedSubnetInterceptor(cidr string) (grpc.UnaryServerInterceptor, error) {
	cidr = strings.TrimSpace(cidr)
	if cidr == "" {
		return func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
			return handler(ctx, req)
		}, nil
	}

	_, subnet, err := net.ParseCIDR(cidr)
	if err != nil {
		return nil, err
	}

	return func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		ip := agentIP(ctx)
		if ip == nil || !subnet.Contains(ip) {
			return nil, status.Error(codes.PermissionDenied, errUntrustedIP.Error())
		}

		return handler(ctx, req)
	}, nil
}

// agentIP returns the address from the request metadata, or nil if it is
// missing or not a single IP address.
func agentIP(ctx context.Context) net.IP {
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return nil
	}

	values := md.Get(pb.RealIPMetadataKey)
	if len(values) == 0 {
		return nil
	}

	return net.ParseIP(strings.TrimSpace(values[0]))
}
