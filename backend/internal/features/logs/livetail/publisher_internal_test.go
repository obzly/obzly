package logs_livetail

import (
	"context"
	"io"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	logs_core "obzly/internal/features/logs/core"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stuckBus never finishes a publish until released, like a hung transport.
type stuckBus struct {
	started  atomic.Int32
	release  chan struct{}
	interest bool
	got      chan [][]byte
}

func (b *stuckBus) wanted(uuid.UUID) bool { return b.interest }

func (b *stuckBus) publish(_ context.Context, _ uuid.UUID, _ []*logs_core.LogItem, encoded [][]byte) error {
	b.started.Add(1)
	if b.got != nil {
		b.got <- encoded
	}
	<-b.release
	return nil
}

func (b *stuckBus) subscribe(context.Context, uuid.UUID, func(), func([]*logs_core.LogItem)) error {
	return nil
}

// Each accepted batch started a goroutine of its own; with a hung transport
// they piled up without limit.
func Test_PublishAsync_WithAHungTransport_RunsAtMostTheBoundAtOnce(t *testing.T) {
	transport := &stuckBus{release: make(chan struct{}), interest: true}
	defer close(transport.release)
	publisher := newTestPublisher(transport)
	items := []*logs_core.LogItem{{Message: "m"}}

	for range 3 * maxInFlightPublishes {
		publisher.PublishAsync(uuid.New(), items, nil)
	}

	require.Eventually(t, func() bool { return transport.started.Load() == maxInFlightPublishes },
		2*time.Second, 10*time.Millisecond)
	time.Sleep(50 * time.Millisecond)
	assert.Equal(t, int32(maxInFlightPublishes), transport.started.Load())
}

func Test_PublishAsync_WithoutAnOpenTail_StartsNothing(t *testing.T) {
	transport := &stuckBus{release: make(chan struct{})}
	defer close(transport.release)
	publisher := newTestPublisher(transport)

	publisher.PublishAsync(uuid.New(), []*logs_core.LogItem{{Message: "m"}}, nil)

	assert.Empty(t, publisher.slots)
	assert.Zero(t, transport.started.Load())
}

func Test_PublishAsync_WithTheItemsJSON_SendsItAsIs(t *testing.T) {
	transport := &stuckBus{release: make(chan struct{}), interest: true, got: make(chan [][]byte, 1)}
	close(transport.release)
	publisher := newTestPublisher(transport)
	encoded := [][]byte{[]byte(`{"message":"as published"}`)}

	publisher.PublishAsync(uuid.New(), []*logs_core.LogItem{{Message: "m"}}, encoded)

	assert.Equal(t, encoded, <-transport.got)
	data, err := itemJSON(&logs_core.LogItem{Message: "m"}, encoded, 0)
	require.NoError(t, err)
	assert.Equal(t, encoded[0], data)
}

func newTestPublisher(transport bus) *Publisher {
	publisher := NewPublisher(nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	publisher.busFor = func() bus { return transport }
	return publisher
}
