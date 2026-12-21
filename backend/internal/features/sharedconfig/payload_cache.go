package sharedconfig

import (
	"strconv"
	"sync"
	"time"

	"obzly/internal/storage"
)

// payloadMarkerStep: the marker changes at least this often, so content that
// depends on the time (maintenance occurrences entering the 48-hour horizon)
// or a write that leaves updated_at alone is picked up within it.
const payloadMarkerStep = 10 * time.Minute

// payloadCache keeps each Site's built payload while what it is built from
// is unchanged (inputsMarker), so every Site pod's poll no longer reloads,
// decrypts and rebuilds it.
type payloadCache struct {
	mu     sync.Mutex
	marker string
	bySite map[string]builtPayload
	// builds counts payloads built (not served from the cache), for tests.
	builds int64
}

type builtPayload struct {
	plain   []byte
	version string
}

var (
	payloads = &payloadCache{bySite: map[string]builtPayload{}}
	// inputsMarkerFor is what the payload's feature-owned parts (Synthetics
	// monitors and maintenance) are built from (main.go; avoids an import cycle).
	inputsMarkerFor func() (string, error)
)

// SetInputsMarker registers a cheap marker that changes whenever the monitor
// alerts or maintenance a Site receives may have changed.
func SetInputsMarker(marker func() (string, error)) { inputsMarkerFor = marker }

// get is siteID's payload and version, from the cache while the inputs are
// unchanged. source is shared by the calls of one status page.
func (c *payloadCache) get(siteID string, source *payloadSource, now time.Time) ([]byte, string, error) {
	marker, err := inputsMarker(now)
	if err != nil {
		return nil, "", err
	}
	c.mu.Lock()
	if marker != c.marker {
		c.marker, c.bySite = marker, map[string]builtPayload{}
	}
	if built, ok := c.bySite[siteID]; ok {
		c.mu.Unlock()
		return built.plain, built.version, nil
	}
	c.mu.Unlock()

	plain, version, err := source.payloadFor(siteID)
	if err != nil {
		return nil, "", err
	}
	c.mu.Lock()
	c.builds++
	if marker == c.marker {
		c.bySite[siteID] = builtPayload{plain: plain, version: version}
	}
	c.mu.Unlock()
	return plain, version, nil
}

// inputsMarker changes when any table a payload is built from changes (a
// row count or the newest updated_at), and every payloadMarkerStep.
func inputsMarker(now time.Time) (string, error) {
	var marker string
	err := storage.GetDb().Raw(`SELECT concat_ws('|',
		(SELECT count(*) || ':' || coalesce(max(updated_at)::text, '') FROM shared_channels),
		(SELECT count(*) || ':' || coalesce(max(updated_at)::text, '') FROM smtp_settings WHERE source = ?),
		(SELECT count(*) || ':' || coalesce(max(updated_at)::text, '') FROM notification_templates
			WHERE source = ?))`, SourceCentral, SourceCentral).Scan(&marker).Error
	if err != nil {
		return "", err
	}
	if inputsMarkerFor != nil {
		features, err := inputsMarkerFor()
		if err != nil {
			return "", err
		}
		marker += "|" + features
	}
	return marker + "|" + strconv.FormatInt(now.Unix()/int64(payloadMarkerStep/time.Second), 10), nil
}
