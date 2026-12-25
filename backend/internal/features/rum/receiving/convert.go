package rum_receiving

import (
	"math"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	logs_core "obzly/internal/features/logs/core"
	rum_core "obzly/internal/features/rum/core"
	"obzly/internal/ingest"
	"obzly/internal/util/useragent"
)

const (
	maxMs  = 600_000
	maxCLS = 100

	maxReleaseLength = 64
	maxElementLength = 200
	maxNameLength    = 100
	maxMessageLength = 1024
	maxStackLength   = 8192
	maxMethodLength  = 10

	// Encoded sizes: a character takes up to six bytes as JSON, and reading back
	// thousands of such stacks takes more memory than a summary has.
	maxMessageBytes = 2 << 10
	maxStackBytes   = 8 << 10
	maxAddressBytes = 1 << 10
	maxElementBytes = 600
)

// visitor is what a request says about its sender. Its address is not part of
// it: only the country is kept.
type visitor struct {
	agent   useragent.Agent
	country string
}

// toRows turns a request's valid events into rows and counts the others.
func toRows(app *rum_core.App, request *envelope, from visitor, arrival time.Time) ([]*logs_core.LogItem, int) {
	seed := ingest.NewRowIDSeed(app.ProjectID)
	seed.Write(app.ID[:])
	seed.Write([]byte(request.Session))
	for i := range request.Events {
		seed.Write(request.Events[i].raw)
	}
	ids := seed.RowIDs()

	release := rum_core.Truncate(clean(request.Release, false), maxReleaseLength)
	rows := make([]*logs_core.LogItem, 0, len(request.Events))
	invalid := 0
	for i := range request.Events {
		// Every event takes its id, so a resent request gives the same ones.
		id := ids.Next()
		item := &request.Events[i]
		at, ok := eventTime(arrival, request.Now, item.At)
		if item.bad || !ok || !isLowerHex(item.View, 16) {
			invalid++
			continue
		}
		row := &logs_core.LogItem{
			ID: id, ProjectID: app.ProjectID, Timestamp: at, Level: logs_core.LogLevelInfo,
			Message: rum_core.EventNamePrefix + item.Type, Fields: make(map[string]any, 24),
		}
		if !addEvent(row, item) {
			invalid++
			continue
		}
		set := setter(row.Fields)
		set("scope_name", logs_core.RUMScope)
		set("event_name", rum_core.EventNamePrefix+item.Type)
		set(rum_core.FieldApp, app.ID.String())
		set(rum_core.FieldServiceName, app.Name)
		set(rum_core.FieldSession, request.Session)
		set(rum_core.FieldView, item.View)
		set(rum_core.FieldPage, cutEncoded(rum_core.MaskPath(clean(item.Path, false)), maxAddressBytes))
		set(rum_core.FieldRelease, release)
		set(rum_core.FieldBrowser, from.agent.Browser)
		set(rum_core.FieldBrowserVersion, from.agent.BrowserVersion)
		set(rum_core.FieldOS, from.agent.OS)
		set(rum_core.FieldDevice, from.agent.Device)
		set(rum_core.FieldCountry, from.country)
		rows = append(rows, row)
	}
	return rows, invalid
}

// eventTime places an event by its age on the visitor's own clock, which may
// be wrong by years. False when it is over an hour old or not yet happened.
func eventTime(arrival time.Time, now, at number) (time.Time, bool) {
	age := now.value - at.value
	if !now.known || !at.known || age < 0 || age > float64(rum_core.MaxEventAge.Milliseconds()) {
		return time.Time{}, false
	}
	return arrival.Add(-time.Duration(age * float64(time.Millisecond))), true
}

// addEvent sets the fields of the event's own type; false for an unknown type
// or one without what makes it useful.
func addEvent(row *logs_core.LogItem, item *event) bool {
	set := setter(row.Fields)
	ms := func(field string, value number) {
		if value.known {
			set(field, format(value.atMost(maxMs).value, 1))
		}
	}
	switch item.Type {
	case rum_core.EventView:
		if item.Nav == "load" || item.Nav == "route" {
			set(rum_core.FieldNav, item.Nav)
		}
		ms(rum_core.FieldLoadMs, item.Load)
	case rum_core.EventVitals:
		ms(rum_core.FieldLCP, item.LCP)
		ms(rum_core.FieldINP, item.INP)
		ms(rum_core.FieldFCP, item.FCP)
		ms(rum_core.FieldTTFB, item.TTFB)
		ms(rum_core.FieldLCPTTFB, item.LCPTTFB)
		ms(rum_core.FieldLCPDelay, item.LCPDelay)
		ms(rum_core.FieldLCPLoad, item.LCPLoad)
		ms(rum_core.FieldLCPRender, item.LCPRender)
		if item.CLS.known {
			set(rum_core.FieldCLS, format(item.CLS.atMost(maxCLS).value, 4))
		}
		set(rum_core.FieldLCPElement, cutEncoded(safeText(item.LCPElement, maxElementLength, false), maxElementBytes))
	case rum_core.EventError:
		addError(row, item)
	case rum_core.EventRequest:
		return addRequest(row, item, ms)
	case rum_core.EventLeave:
	default:
		return false
	}
	return true
}

func addError(row *logs_core.LogItem, item *event) {
	set := setter(row.Fields)
	name := safeText(item.Name, maxNameLength, false)
	if name == "" {
		name = "Error"
	}
	message := cutEncoded(safeText(item.Message, maxMessageLength, false), maxMessageBytes)
	stack := cutEncoded(safeText(item.Stack, maxStackLength, true), maxStackBytes)

	row.Level = logs_core.LogLevelError
	row.Message = message
	if strings.TrimSpace(message) == "" {
		row.Message = name
	}
	if item.Kind == "error" || item.Kind == "rejection" {
		set(rum_core.FieldErrorKind, item.Kind)
	}
	set(rum_core.FieldErrorName, name)
	set(rum_core.FieldErrorStack, stack)
	set(rum_core.FieldErrorGroup, errorGroup(name, message, stack))
}

// cutEncoded cuts s (valid UTF-8), never inside a character, so that it takes at
// most limit bytes inside a JSON string as encoding/json writes it.
func cutEncoded(s string, limit int) string {
	size := 0
	for i, r := range s {
		switch {
		case r == '"' || r == '\\' || r == '\n' || r == '\t':
			size += 2
		case r < ' ' || r == '<' || r == '>' || r == '&' || r == '\u2028' || r == '\u2029':
			size += 6
		default:
			size += utf8.RuneLen(r)
		}
		if size > limit {
			return s[:i]
		}
	}
	return s
}

func addRequest(row *logs_core.LogItem, item *event, ms func(string, number)) bool {
	set := setter(row.Fields)
	method := strings.ToUpper(item.Method)
	address, ok := rum_core.MaskURL(clean(item.URL, false))
	if !ok || !isMethod(method) {
		return false
	}
	set(rum_core.FieldMethod, method)
	set(rum_core.FieldURL, cutEncoded(address, maxAddressBytes))
	if status := item.Status; status.known && status.value <= 599 && status.value == math.Trunc(status.value) {
		set(rum_core.FieldStatus, format(status.value, 0))
	}
	ms(rum_core.FieldDurationMs, item.Duration)
	if isLowerHex(item.TraceID, 32) && strings.Trim(item.TraceID, "0") != "" {
		row.TraceID = item.TraceID
	}
	return true
}

func isMethod(method string) bool {
	if method == "" || len(method) > maxMethodLength {
		return false
	}
	return strings.Trim(method, "ABCDEFGHIJKLMNOPQRSTUVWXYZ-") == ""
}

// setter leaves out what isn't known: a reader must never take it for a value.
func setter(fields map[string]any) func(field, value string) {
	return func(field, value string) {
		if value != "" {
			fields[field] = value
		}
	}
}

// format writes a value as the store does, without the exponent or the
// trailing digits a float would bring.
func format(value float64, decimals int) string {
	scale := math.Pow10(decimals)
	return strconv.FormatFloat(math.Round(value*scale)/scale, 'f', -1, 64)
}
