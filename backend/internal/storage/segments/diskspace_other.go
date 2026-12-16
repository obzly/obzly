//go:build !unix

package segments

// diskSpace isn't known here: callers go by their configured limits.
func diskSpace(string) (total, free int64, ok bool) { return 0, 0, false }
