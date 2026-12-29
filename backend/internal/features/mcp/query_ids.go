package mcp_server

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
	"time"

	"obzly/internal/cache"
	logs_queryjobs "obzly/internal/features/logs/queryjobs"
	"obzly/internal/util/logger"

	"github.com/google/uuid"
	"github.com/valkey-io/valkey-go"
)

// Short query ids (docs/MCP_ASYNC_QUERIES.md): a queryId is "q_" and 12
// random characters naming the job's handle, kept in Valkey for its user
// until the job's result expires. Models copy long opaque strings badly, so
// the handle stays here. The long form (base64 JSON of the handle) is still
// read for one release, and issued when Valkey can't keep a handle.

const (
	shortIDChars       = 12
	handleKeyPrefix    = "mcp:query:"
	handleJobKeyPrefix = "mcp:queryjob:"
	handleStoreTimeout = 2 * time.Second
	maxHandleTTL       = 25 * time.Hour
	shortIDAlphabet    = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
)

var (
	shortQueryIDPattern = regexp.MustCompile(`^q_[A-Za-z0-9]{12}$`)
	errQueryIDExpired   = &callError{kind: kindQueryID, message: "unknown or expired queryId - results are kept " +
		"for a limited time; run the query again"}
)

// issueQueryID names a job's handle with a short id: the id the job already
// has when a start re-attached to it, with its first handle (window, fields).
// Without Valkey it falls back to the long form.
func issueQueryID(ctx context.Context, userID uuid.UUID, handle queryHandle, expires time.Time) (string, queryHandle) {
	client := cache.GetCache()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), handleStoreTimeout)
	defer cancel()
	jobKey := handleJobKeyPrefix + userID.String() + ":" + handle.Site + ":" + handle.Job
	if existing, err := client.Do(ctx, client.B().Get().Key(jobKey).Build()).ToString(); err == nil {
		if known, err := loadHandle(ctx, userID, existing); err == nil && known.Job == handle.Job {
			return existing, known
		}
	}

	id, err := newShortID()
	encoded, encodeErr := json.Marshal(handle)
	if err == nil {
		err = encodeErr
	}
	if err == nil {
		ttl := min(max(time.Until(expires), time.Minute), maxHandleTTL)
		for _, result := range client.DoMulti(ctx,
			client.B().Set().Key(handleKeyPrefix+userID.String()+":"+id).Value(string(encoded)).Px(ttl).Build(),
			client.B().Set().Key(jobKey).Value(id).Px(ttl).Build(),
		) {
			if err == nil {
				err = result.Error()
			}
		}
	}
	if err != nil {
		logger.GetLogger().Warn("mcp: could not keep a query handle, using a long queryId", "error", err)
		return encodeQueryID(handle), handle
	}
	return id, handle
}

// resolveQueryID reads a queryId, short or long. A short one names a handle
// of this user only.
func resolveQueryID(ctx context.Context, userID uuid.UUID, queryID string) (queryHandle, error) {
	queryID = strings.TrimSpace(queryID)
	if !shortQueryIDPattern.MatchString(queryID) {
		return decodeQueryID(queryID)
	}
	ctx, cancel := context.WithTimeout(ctx, handleStoreTimeout)
	defer cancel()
	handle, err := loadHandle(ctx, userID, queryID)
	if err == nil {
		noteJob(ctx, &logs_queryjobs.JobDTO{ID: handle.Job})
	}
	return handle, err
}

// encodeJobCursor is a cursor into a job's kept rows: its short queryId and
// the next row, e.g. q_7Hk2Lm9Qx3Za.200.
func encodeJobCursor(queryID string, offset int) string {
	return queryID + "." + strconv.Itoa(offset)
}

// decodeJobCursor reads a cursor encodeJobCursor made; ok is false for any
// other cursor (a Site's, or the long form).
func decodeJobCursor(cursor string) (string, int, bool) {
	queryID, offset, found := strings.Cut(strings.TrimSpace(cursor), ".")
	if !found || !shortQueryIDPattern.MatchString(queryID) {
		return "", 0, false
	}
	n, err := strconv.Atoi(offset)
	if err != nil || n < 0 || strconv.Itoa(n) != offset {
		return "", 0, false
	}
	return queryID, n, true
}

func loadHandle(ctx context.Context, userID uuid.UUID, queryID string) (queryHandle, error) {
	client := cache.GetCache()
	raw, err := client.Do(ctx, client.B().Get().Key(handleKeyPrefix+userID.String()+":"+queryID).Build()).ToString()
	if valkey.IsValkeyNil(err) {
		return queryHandle{}, errQueryIDExpired
	}
	if err != nil {
		return queryHandle{}, &callError{kind: kindInternal,
			message: "could not read this queryId right now - retry in a few seconds"}
	}
	var handle queryHandle
	if json.Unmarshal([]byte(raw), &handle) != nil || !validHandle(handle) {
		return queryHandle{}, errQueryIDInvalid
	}
	return handle, nil
}

func newShortID() (string, error) {
	id := make([]byte, 0, shortIDChars)
	random := make([]byte, 32)
	for len(id) < shortIDChars {
		if _, err := rand.Read(random); err != nil {
			return "", err
		}
		for _, b := range random {
			// Below a multiple of 62, so every character is equally likely.
			if b < 248 && len(id) < shortIDChars {
				id = append(id, shortIDAlphabet[int(b)%len(shortIDAlphabet)])
			}
		}
	}
	return "q_" + string(id), nil
}
