package cloudstaging

import (
	"bytes"
	"unicode/utf8"
)

// Cut shortens text to at most limit bytes without splitting a character:
// Postgres refuses half of one, and with it the whole batch.
func Cut(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	for limit > 0 && !utf8.RuneStart(text[limit]) {
		limit--
	}
	return text[:limit]
}

// withoutNUL drops the \u0000 escapes from JSON text: JSONB can't hold them.
func withoutNUL(payload []byte) []byte {
	nul := []byte(`\u0000`)
	if !bytes.Contains(payload, nul) {
		return payload
	}
	out := make([]byte, 0, len(payload))
	for i := 0; i < len(payload); {
		if payload[i] != '\\' || i+1 >= len(payload) {
			out = append(out, payload[i])
			i++
			continue
		}
		if bytes.HasPrefix(payload[i:], nul) {
			i += len(nul)
			continue
		}
		// An escaped backslash must not make the next characters look like an escape.
		out = append(out, payload[i], payload[i+1])
		i += 2
	}
	return out
}
