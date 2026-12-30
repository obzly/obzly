package otlp

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func Test_RecoverPanic_WhenAHandlerPanics_AnswersInternalInsteadOfCrashing(t *testing.T) {
	info := &grpc.UnaryServerInfo{FullMethod: "/contoso.Logs/Export"}

	resp, err := recoverPanic(context.Background(), nil, info, func(context.Context, any) (any, error) {
		panic("nil map")
	})

	assert.Nil(t, resp)
	assert.Equal(t, codes.Internal, status.Code(err))
	assert.NotContains(t, err.Error(), "nil map", "no internals to the client")

	resp, err = recoverPanic(context.Background(), "in", info, func(_ context.Context, req any) (any, error) {
		return req, nil
	})
	assert.NoError(t, err)
	assert.Equal(t, "in", resp)
}
