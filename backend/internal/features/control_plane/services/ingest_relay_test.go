package control_plane_services

import (
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"obzly/internal/config"
	control_plane_models "obzly/internal/features/control_plane/models"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const relayKey = "lb_0123456789abcdef0123456789abcdef"

func Test_IngestRelay_UnknownSites_DontReachTheDatabase(t *testing.T) {
	var queries atomic.Int64
	s := NewIngestRelayService(signingKeyService, func() ([]*control_plane_models.Site, error) {
		queries.Add(1)
		return []*control_plane_models.Site{{ID: "a", Enabled: true, IngestRelay: true}}, nil
	})

	for i := range 1000 {
		site, err := s.Site(t.Context(), fmt.Sprintf("site-%d", i))
		require.NoError(t, err)
		assert.Nil(t, site)
	}
	known, err := s.Site(t.Context(), "a")

	require.NoError(t, err)
	assert.NoError(t, s.Admit(known, relayKey, "203.0.113.7", 1))
	assert.EqualValues(t, 1, queries.Load())
}

func Test_IngestRelay_ASitesSwitch_AppliesWithoutARestart(t *testing.T) {
	row := control_plane_models.Site{ID: "a", Enabled: true, IngestRelay: true}
	s := NewIngestRelayService(signingKeyService, func() ([]*control_plane_models.Site, error) {
		current := row
		return []*control_plane_models.Site{&current}, nil
	})
	admit := func() error {
		site, err := s.Site(t.Context(), "a")
		require.NoError(t, err)
		return s.Admit(site, relayKey, "203.0.113.7", 1)
	}
	require.NoError(t, admit())

	row.IngestRelay = false
	s.sites.age(5 * time.Minute)

	var rejected *RelayRejection
	require.ErrorAs(t, admit(), &rejected)
	assert.Equal(t, http.StatusNotFound, rejected.Status)
}

// A 404 would make an OTLP sender drop its data.
func Test_IngestRelay_DatabaseDownAtStart_IsNotAnUnknownSite(t *testing.T) {
	s := NewIngestRelayService(signingKeyService, func() ([]*control_plane_models.Site, error) {
		return nil, errors.New("no connection")
	})

	_, err := s.Site(t.Context(), "a")

	assert.Error(t, err)
}

func Test_IngestRelay_AddressLimit_IsPerAddress(t *testing.T) {
	s := NewIngestRelayService(signingKeyService, nil)
	site := &control_plane_models.Site{ID: "a", Enabled: true, IngestRelay: true}
	limited := func(address string, times int) (count int) {
		for range times {
			var rejected *RelayRejection
			if errors.As(s.Admit(site, relayKey, address, 1), &rejected) {
				assert.Equal(t, http.StatusTooManyRequests, rejected.Status)
				count++
			}
		}
		return count
	}
	burst := 2 * config.GetEnv().IngestRelayRequestsPerSecond

	assert.Zero(t, limited("203.0.113.7", burst))
	assert.Positive(t, limited("203.0.113.7", 2*burst))
	assert.Zero(t, limited("203.0.113.8", burst))
}

func Test_RejectedKeys_ExpireAndForgetTheOldestWhenFull(t *testing.T) {
	var keys rejectedKeys
	now := time.Now()
	id := func(i int) rejectedKey { return rejectedKeyID("a", fmt.Sprint(i)) }
	for i := range relayMaxRejectedKeys + 10 {
		keys.add(id(i), now.Add(time.Minute))
		keys.add(id(i), now.Add(time.Minute)) // again: takes no second place
	}

	assert.Len(t, keys.until, relayMaxRejectedKeys)
	assert.Len(t, keys.order, relayMaxRejectedKeys)
	assert.False(t, keys.has(id(9), now))
	assert.True(t, keys.has(id(10), now))
	assert.True(t, keys.has(id(relayMaxRejectedKeys+9), now))
	assert.False(t, keys.has(id(10), now.Add(2*time.Minute)))
	assert.False(t, keys.has(rejectedKeyID("b", "10"), now), "another Site may accept it")
}
