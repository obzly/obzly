package otlp

import (
	"context"
	"strings"

	api_keys "obzly/internal/features/api_keys"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/tap"
)

// APIKeyMetadataKey carries the API key in gRPC metadata, the X-API-Key
// header lowercased (gRPC lowercases metadata keys).
const APIKeyMetadataKey = "x-api-key"

// collectorServicePrefix names the OTLP collector services on the shared
// gRPC server.
const collectorServicePrefix = "/opentelemetry.proto.collector."

type projectContextKey struct{}

// AuthorizeStream is the gRPC server's tap: it refuses an OTLP export with a
// missing or invalid x-api-key before its message is read or decoded. It
// runs on the connection's reader goroutine; a key lookup is nearly always a
// cache hit, and on a miss only that client's connection waits.
func AuthorizeStream(ctx context.Context, info *tap.Info) (context.Context, error) {
	if !strings.HasPrefix(info.FullMethodName, collectorServicePrefix) {
		return ctx, nil
	}
	values := info.Header.Get(APIKeyMetadataKey)
	if len(values) == 0 || values[0] == "" {
		return nil, status.Error(codes.Unauthenticated, "API key required for OTLP ingestion")
	}
	resolved, err := api_keys.GetApiKeyService().ResolveProjectFromApiKey(values[0])
	if err != nil {
		return nil, status.Error(codes.Unavailable, api_keys.LookupUnavailableMessage)
	}
	if !resolved.IsValid {
		return nil, status.Error(codes.Unauthenticated, "invalid API key")
	}
	return context.WithValue(ctx, projectContextKey{}, resolved.ProjectID), nil
}

// ProjectFromContext is the project AuthorizeStream resolved for this export.
func ProjectFromContext(ctx context.Context) (uuid.UUID, bool) {
	projectID, ok := ctx.Value(projectContextKey{}).(uuid.UUID)
	return projectID, ok
}
