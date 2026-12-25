package rum_receiving

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"strconv"

	rum_core "obzly/internal/features/rum/core"
)

// envelope is a request's body (docs/RUM.md). Fields it doesn't name are
// ignored.
type envelope struct {
	Version int       `json:"v"`
	Now     number    `json:"now"`
	Session string    `json:"sid"`
	Release string    `json:"rel"`
	Events  eventList `json:"events"`
}

type event struct {
	Type string `json:"t"`
	At   number `json:"at"`
	View string `json:"vid"`
	Path string `json:"path"`

	Nav  string `json:"nav"`
	Load number `json:"load"`

	LCP        number `json:"lcp"`
	INP        number `json:"inp"`
	CLS        number `json:"cls"`
	FCP        number `json:"fcp"`
	TTFB       number `json:"ttfb"`
	LCPTTFB    number `json:"lcpTtfb"`
	LCPDelay   number `json:"lcpDelay"`
	LCPLoad    number `json:"lcpLoad"`
	LCPRender  number `json:"lcpRender"`
	LCPElement string `json:"lcpEl"`

	Kind    string `json:"kind"`
	Name    string `json:"name"`
	Message string `json:"msg"`
	Stack   string `json:"stack"`

	Method   string `json:"m"`
	URL      string `json:"url"`
	Status   number `json:"st"`
	Duration number `json:"dur"`
	TraceID  string `json:"tid"`

	// raw seeds the row's id, so a resent event is stored once.
	raw []byte
	// bad: a field of the wrong type. The event is dropped, not the request.
	bad bool
}

type eventList []event

// number is a finite value of 0 or more; known is false for anything else and
// for null or a missing field.
type number struct {
	value float64
	known bool
}

// maxDepth: events are three levels deep; the rest is room for later fields.
const maxDepth = 8

var (
	errMalformed     = errors.New("not a RUM request")
	errTooManyEvents = fmt.Errorf("over %d events", rum_core.MaxEvents)
)

// decode reads a body of at most rum_core.MaxBodyBytes.
func decode(body []byte) (*envelope, error) {
	if deeperThan(body, maxDepth) {
		return nil, errMalformed
	}
	var request envelope
	if err := json.Unmarshal(body, &request); err != nil {
		if errors.Is(err, errTooManyEvents) {
			return nil, errTooManyEvents
		}
		return nil, errMalformed
	}
	if request.Version != rum_core.WireVersion || !request.Now.known || !isLowerHex(request.Session, 32) {
		return nil, errMalformed
	}
	return &request, nil
}

// UnmarshalJSON stops at rum_core.MaxEvents, before the rest is allocated.
func (l *eventList) UnmarshalJSON(data []byte) error {
	*l = nil
	decoder := json.NewDecoder(bytes.NewReader(data))
	if start, err := decoder.Token(); err != nil || start != json.Delim('[') {
		return errMalformed
	}
	for decoder.More() {
		if len(*l) == rum_core.MaxEvents {
			return errTooManyEvents
		}
		var raw json.RawMessage
		if err := decoder.Decode(&raw); err != nil {
			return errMalformed
		}
		var item event
		item.bad = json.Unmarshal(raw, &item) != nil
		item.raw = raw
		*l = append(*l, item)
	}
	return nil
}

func (n *number) UnmarshalJSON(data []byte) error {
	*n = number{}
	if string(data) == "null" {
		return nil
	}
	if data[0] != '-' && (data[0] < '0' || data[0] > '9') {
		return &json.UnmarshalTypeError{Value: "non-number", Type: reflect.TypeFor[number]()}
	}
	// Too large a number parses to infinity with an error: not a measurement.
	value, err := strconv.ParseFloat(string(data), 64)
	if err == nil && value >= 0 {
		*n = number{value: value, known: true}
	}
	return nil
}

// atMost is the value with a ceiling.
func (n number) atMost(ceiling float64) number {
	n.value = math.Min(n.value, ceiling)
	return n
}

// deeperThan counts open brackets outside strings.
func deeperThan(body []byte, limit int) bool {
	depth, inString := 0, false
	for i := 0; i < len(body); i++ {
		switch c := body[i]; {
		case inString && c == '\\':
			i++
		case c == '"':
			inString = !inString
		case inString:
		case c == '{' || c == '[':
			if depth++; depth > limit {
				return true
			}
		case c == '}' || c == ']':
			depth--
		}
	}
	return false
}

func isLowerHex(s string, length int) bool {
	if len(s) != length {
		return false
	}
	for i := range len(s) {
		if c := s[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
