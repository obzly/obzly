package api_keys

import (
	"database/sql/driver"
	"fmt"
	"slices"
	"strings"
)

type ApiKeyStatus string

// Scopes are stored as space-separated text, like access token scopes.
type Scopes []string

const (
	ApiKeyStatusActive   ApiKeyStatus = "ACTIVE"
	ApiKeyStatusDisabled ApiKeyStatus = "DISABLED"
	ApiKeyStatusNotFound ApiKeyStatus = "NOT_FOUND"
)

const (
	// ScopeIngest: every key has it; it sends logs, metrics and traces.
	ScopeIngest = "ingest"
	// ScopeCloud: the cloud cost, advice and posture receivers, which replace stored data.
	ScopeCloud = "cloud"
	// ScopeRead: the key's own project through the Prometheus and Jaeger read
	// APIs, for readers that can't hold a user token (Sites behind a control plane).
	ScopeRead = "read"
	// ScopeRelay: OTLP sent through the control plane's relay, for a Site the
	// senders can't reach (ingestrelay).
	ScopeRelay = "relay"
)

// MissingCloudScopeMessage is the cloud receivers' 403.
const MissingCloudScopeMessage = `this API key lacks the "cloud" scope that cloud cost, advice and posture ` +
	`data need: turn on "Cloud data" for it under the project's API keys, or use a key that has it`

// MissingRelayScopeMessage is the relayed OTLP receivers' 403.
const MissingRelayScopeMessage = `this API key lacks the "relay" scope that sending through the control plane ` +
	`needs: turn on "Send via control plane" for it under the project's API keys, or use a key that has it`

// knownScopes in display order.
var knownScopes = []string{ScopeIngest, ScopeCloud, ScopeRead, ScopeRelay}

func (s Scopes) Has(scope string) bool {
	return slices.Contains(s, scope)
}

func (s Scopes) String() string {
	return strings.Join(s, " ")
}

func (s Scopes) Value() (driver.Value, error) {
	return s.String(), nil
}

func (s *Scopes) Scan(src any) error {
	switch value := src.(type) {
	case string:
		*s = strings.Fields(value)
	case []byte:
		*s = strings.Fields(string(value))
	case nil:
		*s = nil
	default:
		return fmt.Errorf("api key scopes: unsupported type %T", src)
	}
	return nil
}

// NormalizeScopes validates requested scopes and adds ingest, which every key has.
func NormalizeScopes(requested []string) (Scopes, error) {
	for _, scope := range requested {
		if !slices.Contains(knownScopes, scope) {
			return nil, fmt.Errorf("unknown API key scope %q", scope)
		}
	}
	scopes := Scopes{}
	for _, scope := range knownScopes {
		if scope == ScopeIngest || slices.Contains(requested, scope) {
			scopes = append(scopes, scope)
		}
	}
	return scopes, nil
}
