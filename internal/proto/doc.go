// Package proto holds the gRPC protocol between the agent and the server.
//
// The Go code in metrics.pb.go and metrics_grpc.pb.go is generated from
// api/metrics.proto. After changing the .proto file, regenerate it with
//
//	go generate ./internal/proto
//
// This needs protoc, protoc-gen-go and protoc-gen-go-grpc in PATH:
//
//	go install google.golang.org/protobuf/cmd/protoc-gen-go@latest
//	go install google.golang.org/grpc/cmd/protoc-gen-go-grpc@latest
package proto

// RealIPMetadataKey is the gRPC metadata key in which the agent sends its own
// address. It is the counterpart of the X-Real-IP header of the HTTP API.
// gRPC metadata keys are lower case.
const RealIPMetadataKey = "x-real-ip"

//go:generate protoc -I ../../api --go_out=. --go_opt=paths=source_relative --go-grpc_out=. --go-grpc_opt=paths=source_relative metrics.proto
