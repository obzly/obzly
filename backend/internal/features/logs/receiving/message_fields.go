package logs_receiving

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"obzly/internal/util/attrnames"
)

const (
	// Limits for fields taken from a message: the message itself is stored
	// whole, so anything past them is still searchable there.
	maxParsedFields     = 64
	maxParsedValueBytes = 1024
	maxParsedJSONDepth  = 3
	// key=value pairs are looked for in this much of a message.
	maxKVScanBytes = 16 * 1024
)

// kvPair matches key=value after a separator (start, whitespace, , ; ( [ { |),
// so a URL's ?a=b&c=d is not split into fields. The value is quoted, or runs
// to whitespace or a closing separator.
var kvPair = regexp.MustCompile(
	`(?:^|[\s,;(\[{|])([A-Za-z_][A-Za-z0-9_.\-]{0,63})=("(?:[^"\\]|\\.)*"|'[^']*'|[^\s,;)\]}|]+)`,
)

// skippedParsedKeys repeat what a log already has as its own columns
// (a logstash-style JSON line carries its message, level and time).
var skippedParsedKeys = map[string]bool{
	"message":    true,
	"msg":        true,
	"level":      true,
	"timestamp":  true,
	"_timestamp": true, // @timestamp
	"_version":   true, // @version
}

// messageLevelKeys are the keys a JSON message may carry its level in, in the
// order they're looked for (case ignored): logstash/logback, Serilog, Python,
// ECS's log.level, flat or nested.
var messageLevelKeys = []string{"level", "severity", "loglevel", "log_level", "levelname", "log.level"}

// pinoLevels are pino's and bunyan's numeric levels.
var pinoLevels = map[string]string{
	"10": "trace", "20": "debug", "30": "info", "40": "warn", "50": "error", "60": "fatal",
}

// decodeJSONMessage decodes a message that is one JSON object or array.
// Numbers stay json.Number, so a long numeric id is never rounded.
func decodeJSONMessage(message string) (any, bool) {
	if message == "" || (message[0] != '{' && message[0] != '[') {
		return nil, false
	}
	decoder := json.NewDecoder(strings.NewReader(message))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, false
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return nil, false
	}
	return value, true
}

// jsonMessageFields flattens a JSON object's scalars into fields, nested
// keys joined with "_" down to maxParsedJSONDepth; deeper objects and arrays
// become compact JSON text.
func jsonMessageFields(value any) map[string]string {
	object, ok := value.(map[string]any)
	if !ok {
		return nil
	}
	fields := make(map[string]string)
	flattenJSONObject(fields, "", object, 1)
	return fields
}

// jsonMessageLevel is the level a JSON object message names, as sent (normalized
// by the caller), or "" when it names none.
func jsonMessageLevel(value any) string {
	object, ok := value.(map[string]any)
	if !ok {
		return ""
	}
	best, level := len(messageLevelKeys), ""
	for key, keyValue := range object {
		rank := slices.IndexFunc(messageLevelKeys, func(name string) bool { return strings.EqualFold(key, name) })
		if rank < 0 && strings.EqualFold(key, "log") {
			if log, isObject := keyValue.(map[string]any); isObject {
				rank, keyValue = len(messageLevelKeys)-1, log["level"]
			}
		}
		if rank < 0 || rank >= best {
			continue
		}
		if found := messageLevelValue(keyValue); found != "" {
			best, level = rank, found
		}
	}
	return level
}

func messageLevelValue(value any) string {
	switch level := value.(type) {
	case string:
		return strings.TrimSpace(level)
	case json.Number:
		return pinoLevels[level.String()]
	}
	return ""
}

// kvMessageFields takes key=value pairs from a plain-text message.
func kvMessageFields(message string) map[string]string {
	if len(message) > maxKVScanBytes {
		message = truncateUTF8(message, maxKVScanBytes)
	}
	fields := make(map[string]string)
	for _, match := range kvPair.FindAllStringSubmatch(message, -1) {
		if len(fields) >= maxParsedFields {
			break
		}
		addParsedField(fields, match[1], unquoteKVValue(match[2]))
	}
	return fields
}

// truncateUTF8 cuts s to at most n bytes without splitting a character.
func truncateUTF8(s string, n int) string {
	if n <= 0 {
		return ""
	}
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

func flattenJSONObject(dest map[string]string, prefix string, object map[string]any, depth int) {
	keys := make([]string, 0, len(object))
	for key := range object {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	for _, key := range keys {
		if len(dest) >= maxParsedFields {
			return
		}
		name := key
		if prefix != "" {
			name = prefix + "_" + key
		}
		switch value := object[key].(type) {
		case nil:
		case map[string]any:
			if depth < maxParsedJSONDepth {
				flattenJSONObject(dest, name, value, depth+1)
			} else {
				addParsedField(dest, name, compactJSON(value))
			}
		case []any:
			addParsedField(dest, name, compactJSON(value))
		case string:
			addParsedField(dest, name, value)
		case json.Number:
			addParsedField(dest, name, value.String())
		case bool:
			addParsedField(dest, name, strconv.FormatBool(value))
		}
	}
}

// addParsedField keeps the first value for a name and leaves out the keys a
// log already has as columns.
func addParsedField(dest map[string]string, key, value string) {
	name := attrnames.Normalize(key)
	if name == "" || skippedParsedKeys[name] {
		return
	}
	if _, taken := dest[name]; taken {
		return
	}
	dest[name] = truncateUTF8(value, maxParsedValueBytes)
}

func compactJSON(value any) string {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return ""
	}
	return strings.TrimSuffix(buffer.String(), "\n")
}

func unquoteKVValue(value string) string {
	if len(value) < 2 {
		return value
	}
	switch value[0] {
	case '"':
		if unquoted, err := strconv.Unquote(value); err == nil {
			return unquoted
		}
		return value[1 : len(value)-1]
	case '\'':
		return value[1 : len(value)-1]
	}
	return value
}
