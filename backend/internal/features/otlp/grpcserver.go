// Package otlp holds what every OTLP signal receiver shares: one gRPC server
// and port (each signal registers its service on it) and the HTTP body reader.
package otlp

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"runtime/debug"

	"obzly/internal/telemetry"
	"obzly/internal/util/logger"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"

	// Registers the gzip codec, the OTel Collector exporter's default. gRPC checks
	// MaxRecvMsgSize against the decompressed size.
	_ "google.golang.org/grpc/encoding/gzip"
)

// NewGRPCServer builds the shared OTLP gRPC server; callers register their
// services on it. MaxRecvMsgSize matches ReadBody's cap (gRPC's default is
// 4 MiB); the API key is checked before a message is read (AuthorizeStream).
// A nil tlsConfig serves plaintext.
func NewGRPCServer(tlsConfig *tls.Config) *grpc.Server {
	options := []grpc.ServerOption{
		grpc.MaxRecvMsgSize(MaxBodyBytes),
		grpc.ChainUnaryInterceptor(telemetry.UnaryServerInterceptor(), recoverPanic),
		grpc.InTapHandle(AuthorizeStream),
	}
	if tlsConfig != nil {
		options = append(options, grpc.Creds(credentials.NewTLS(tlsConfig)))
	}
	return grpc.NewServer(options...)
}

// recoverPanic answers a call whose handler panicked with Internal, as the
// HTTP receivers answer 500: gRPC has no recovery of its own, so one bad
// request would end the process.
func recoverPanic(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler,
) (resp any, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			logger.GetLogger().Error("OTLP gRPC handler panicked", "method", info.FullMethod,
				"panic", fmt.Sprint(recovered), "stack", string(debug.Stack()))
			resp, err = nil, status.Error(codes.Internal, "internal server error")
		}
	}()
	return handler(ctx, req)
}

// Listen opens the OTLP gRPC listener, separately so a bind failure surfaces
// before background workers start.
func Listen(port string) (net.Listener, error) {
	listener, err := net.Listen("tcp", ":"+port)
	if err != nil {
		return nil, fmt.Errorf("failed to listen on OTLP gRPC port %s: %w", port, err)
	}
	return listener, nil
}
