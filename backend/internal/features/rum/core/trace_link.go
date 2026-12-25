package rum_core

// FieldParentSpanID keeps the browser's span id on a span whose parent was one.
const FieldParentSpanID = "rum_parent_span_id"

var parentSpanMask = [8]byte{'o', 'b', 'z', 'l', 'y', 'r', 'u', 'm'}

// IsBrowserParent reports whether parentSpanID is the one the browser script
// derives from traceID. No span is stored for the browser, so a server span
// under it is really its trace's root; without this it would look like a child
// of a missing span and drop out of every root-span count.
func IsBrowserParent(traceID, parentSpanID []byte) bool {
	if len(traceID) != 16 || len(parentSpanID) != 8 {
		return false
	}
	for i := range parentSpanID {
		if parentSpanID[i] != traceID[i]^parentSpanMask[i] {
			return false
		}
	}
	return true
}
