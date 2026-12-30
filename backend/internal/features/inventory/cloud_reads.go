package inventory

import (
	"slices"
	"strings"
	"time"
)

// cloudReads are the scopes each connection's probe listed completely, by
// connection ID (the cloud_inventory_read_timestamp_seconds gauge). A
// resource not listed since its scope was read is gone. Nil: the query
// failed, so nothing is known to be gone.
type cloudReads map[string][]cloudRead

// cloudRead is one scope read completely at a time. An empty account,
// region or types means all of the connection's.
type cloudRead struct {
	account, region string
	types           []string
	at              time.Time
	// removed: the connection was deleted, or no longer inventories into
	// this project.
	removed bool
}

const (
	cloudReadMetric = "cloud_inventory_read_timestamp_seconds"
	// cloudReadsQuery is its value query's name.
	cloudReadsQuery = "cloud_reads"
	// cloudRemovedGrace: another probe group taking a connection over has
	// this long to list its resources again.
	cloudRemovedGrace = 30 * time.Minute
)

func cloudReadsOf(values map[string][]sample) cloudReads {
	samples, ok := values[cloudReadsQuery]
	if !ok {
		return nil
	}
	reads := cloudReads{}
	for _, s := range samples {
		read := cloudRead{
			account: s.labels["cloud_account_id"], region: s.labels["cloud_region"],
			at:      time.UnixMilli(int64(s.value * 1000)).UTC(),
			removed: s.labels["cloud_connection_removed"] == "true",
		}
		if types := s.labels["cloud_resource_types"]; types != "" {
			read.types = strings.Split(types, ",")
		}
		id := s.labels["cloud_connection_id"]
		reads[id] = append(reads[id], read)
	}
	return reads
}

// unlisted is why a is gone, "" when it isn't: the cloud was read after a
// was last seen, without a in it. A probe older than v1.3.11 doesn't say
// what it read; then the rest of a's account and region still reporting has
// to do.
func (r cloudReads) unlisted(a *Asset, reporting map[string]time.Time, now time.Time) string {
	if r == nil {
		return ""
	}
	seen := latest(a.LastSeen, cloudSeenAt(a))
	gone, stale := now.Sub(seen), cloudStaleAfter(a)
	notListed := cloudProvider(a) + " no longer lists it"
	reads, ok := r[a.Attributes["cloud_connection_id"]]
	if !ok || a.Attributes["cloud_connection_id"] == "" {
		if gone > max(removeReplacedAfter, stale) && now.Sub(reporting[cloudScope(a)]) < stale {
			return notListed
		}
		return ""
	}
	for _, read := range reads {
		switch {
		case !read.at.After(seen):
		case read.removed:
			if cloudOnly(a) && now.Sub(read.at) >= cloudRemovedGrace {
				return "Its cloud connection no longer lists resources here"
			}
		case gone >= stale && read.covers(a):
			return notListed
		}
	}
	return ""
}

func (r cloudRead) covers(a *Asset) bool {
	return (r.account == "" || r.account == a.Attributes["cloud_account_id"]) &&
		(r.region == "" || r.region == a.Attributes["cloud_region"]) &&
		(len(r.types) == 0 || slices.Contains(r.types, a.Attributes["cloud_resource_type"]))
}

// cloudSeenAt is when a cloud scan last listed a; zero when none is known.
func cloudSeenAt(a *Asset) time.Time {
	seen := a.cloudSeen
	if at, err := time.Parse(time.RFC3339, a.Attributes[attributeCloudLastSeen]); err == nil {
		seen = latest(seen, at)
	}
	if cloudOnly(a) {
		seen = latest(seen, a.LastSeen)
	}
	return seen
}

// cloudListed: the cloud still lists a, whatever its agent does.
func cloudListed(a *Asset, now time.Time) bool {
	seen := cloudSeenAt(a)
	return !seen.IsZero() && now.Sub(seen) < cloudStaleAfter(a)
}

func latest(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}
