package otlp

import (
	"encoding/base64"
	"encoding/hex"
)

const (
	traceIDSize = 16
	spanIDSize  = 8
)

// JSONTraceID and JSONSpanID are the id a sender meant by one decoded from
// OTLP JSON. The OTLP spec writes ids in hex there, but protojson reads every
// bytes field as base64, which makes other, longer bytes of the hex digits.
// Encoding those again gives the digits back. An id that was sent as base64
// has the right size already and stays.
func JSONTraceID(id []byte) []byte { return hexID(id, traceIDSize) }

// JSONSpanID: see JSONTraceID.
func JSONSpanID(id []byte) []byte { return hexID(id, spanIDSize) }

func hexID(id []byte, size int) []byte {
	if len(id) != base64.StdEncoding.DecodedLen(hex.EncodedLen(size)) {
		return id
	}
	decoded, err := hex.DecodeString(base64.StdEncoding.EncodeToString(id))
	if err != nil {
		return id
	}
	return decoded
}
