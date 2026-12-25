package control_plane_services

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_RumPlaces_AFreedPlace_GoesToTheLongestWaitingWhoMayHaveIt(t *testing.T) {
	p := newRumPlaces()
	address := func(i int) string { return fmt.Sprintf("203.0.113.%d", i) }
	take := func(app string, i int) bool {
		return p.take(app, addressPrefix(parseVisitorAddress(address(i)), 32, 64))
	}
	give := func(app string, i int) { p.give(app, addressPrefix(parseVisitorAddress(address(i)), 32, 64)) }
	waiting := func(n int) {
		require.Eventually(t, func() bool {
			p.mu.Lock()
			defer p.mu.Unlock()
			return len(p.waiting) == n
		}, 5*time.Second, time.Millisecond)
	}
	for i := range rumMaxInFlightPerApp {
		require.True(t, take("a", i))
		require.True(t, take("b", 100+i))
	}

	got := make(chan string, 2)
	var waiters sync.WaitGroup
	for i, app := range []string{"a", "c"} {
		waiters.Go(func() {
			if take(app, 200+i) {
				got <- app
			}
		})
		waiting(i + 1)
	}
	give("b", 100)
	assert.Equal(t, "c", <-got, "web app a is at its own limit")
	give("a", 0)
	assert.Equal(t, "a", <-got)
	waiters.Wait()
	assert.Equal(t, rumMaxInFlightPerSite, p.inUse())
}

func Test_RumPlaces_WhoWaitsTooLong_IsRefusedAndLeavesNothingBehind(t *testing.T) {
	p := newRumPlaces()
	visitor := addressPrefix(parseVisitorAddress("203.0.113.7"), 32, 64)
	for range rumMaxInFlightPerAddress {
		require.True(t, p.take("a", visitor))
	}

	start := time.Now()
	assert.False(t, p.take("a", visitor))
	assert.GreaterOrEqual(t, time.Since(start), rumPlaceWait)
	assert.Empty(t, p.waiting)
	for range rumMaxInFlightPerAddress {
		p.give("a", visitor)
	}
	assert.Zero(t, p.inUse())
	assert.Empty(t, p.byApp)
	assert.Empty(t, p.byAddress)
}

func Test_RumPlaces_UnderLoad_NeverOverALimitAndAllGivenBack(t *testing.T) {
	p := newRumPlaces()
	var senders sync.WaitGroup
	for i := range 200 {
		app := fmt.Sprint(i % 3)
		visitor := addressPrefix(parseVisitorAddress(fmt.Sprintf("203.0.113.%d", i%20)), 32, 64)
		senders.Go(func() {
			for range 50 {
				if !p.take(app, visitor) {
					continue
				}
				p.mu.Lock()
				over := p.total > rumMaxInFlightPerSite || p.byApp[app] > rumMaxInFlightPerApp ||
					p.byAddress[visitor] > rumMaxInFlightPerAddress
				p.mu.Unlock()
				assert.False(t, over)
				p.give(app, visitor)
			}
		})
	}
	senders.Wait()
	assert.Zero(t, p.inUse())
	assert.Empty(t, p.waiting)
	assert.Empty(t, p.byApp)
	assert.Empty(t, p.byAddress)
}

func (p *rumPlaces) inUse() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.total
}
