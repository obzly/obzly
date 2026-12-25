package rum_core

import "hash/fnv"

// Sampled reports whether the session sid is kept when percent (1..100) of
// sessions are. The browser script makes the same decision with the same hash.
func Sampled(sid string, percent int) bool {
	h := fnv.New32a()
	_, _ = h.Write([]byte(sid))
	return int(h.Sum32()%10_000) < percent*100
}
