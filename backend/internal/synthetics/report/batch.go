package report

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"obzly/internal/synthetics/spec"
)

const (
	// batchTryTimeout is one try at one chunk: a slow uplink may need minutes for it.
	batchTryTimeout = 5 * time.Minute
	batchTries      = 5
	batchFirstWait  = 5 * time.Second
	batchMaxWait    = 5 * time.Minute
	// A Site that is still storing a batch is asked again after storingFirstWait, then less often.
	storingFirstWait = 10 * time.Second
	storingMaxWait   = time.Minute
)

// BatchTooLargeCode marks a Site's 413 for a batch it can never store, unlike a proxy's for one request.
const BatchTooLargeCode = "batch_too_large"

// ErrNotSupported: the Site is older than v1.3.11 and keeps no progress.
var ErrNotSupported = errors.New("the Site doesn't keep a connection's progress")

// TooLarge is the Site's reason when err is its answer that a batch is larger than it can store.
func TooLarge(err error) (string, bool) {
	var refused *StatusError
	var answer struct{ Error, Code string }
	if !errors.As(err, &refused) || refused.Status != http.StatusRequestEntityTooLarge ||
		json.Unmarshal([]byte(refused.Body), &answer) != nil || answer.Code != BatchTooLargeCode {
		return "", false
	}
	return answer.Error, true
}

// batchAnswer is a Site's answer to a chunk. Applying (since v1.3.11): it has every chunk and is
// still storing the batch.
type batchAnswer struct {
	Applied  bool `json:"applied"`
	Applying bool `json:"applying"`
}

// sendBatch sends chunks 1..total and returns once the Site has stored the batch. A chunk that got
// lost is sent again: the Site keeps each only once, and reading the data again may cost money.
func (s *Sender) sendBatch(
	ctx context.Context, destination spec.Destination, path string, total int, chunk func(seq int) any,
) error {
	target := strings.TrimRight(destination.OTLPURL, "/") + path
	for seq := 1; seq <= total; seq++ {
		body, err := gzipJSON(chunk(seq))
		if err != nil {
			return err
		}
		answer, err := s.sendChunk(ctx, target, destination.APIKey, body)
		for wait := storingFirstWait; err == nil && answer.Applying; wait = min(2*wait, storingMaxWait) {
			if err = s.pause(ctx, wait); err != nil {
				return fmt.Errorf("the Site is still storing the batch: %w", err)
			}
			answer, err = s.sendChunk(ctx, target, destination.APIKey, body)
		}
		if err != nil {
			return err
		}
		if answer.Applied {
			return nil
		}
	}
	return errors.New("the Site took the batch but didn't store it")
}

func (s *Sender) sendChunk(ctx context.Context, target, apiKey string, body []byte) (batchAnswer, error) {
	wait := batchFirstWait
	for try := 1; ; try++ {
		var answer batchAnswer
		data, err := s.request(ctx, http.MethodPost, target, apiKey, body)
		if err == nil {
			if json.Unmarshal(data, &answer) != nil {
				return answer, fmt.Errorf("%s gave an answer that isn't a Site's", target)
			}
			return answer, nil
		}
		var refused *StatusError
		if isStatus := errors.As(err, &refused); try == batchTries || (isStatus && !refused.Retryable()) {
			return answer, err
		}
		pause := wait
		if refused != nil {
			pause = max(pause, refused.RetryAfter)
		}
		if s.pause(ctx, min(pause, batchMaxWait)) != nil {
			return answer, err
		}
		wait *= 2
	}
}

// PostureLastRead is when the Site's newest refresh of the connection was read, zero without one.
func (s *Sender) PostureLastRead(
	ctx context.Context, destination spec.Destination, connectionID string,
) (time.Time, error) {
	target := strings.TrimRight(destination.OTLPURL, "/") + PosturePath + "?connection=" + url.QueryEscape(connectionID)
	data, err := s.progressRequest(ctx, http.MethodGet, target, destination.APIKey, nil)
	if err != nil {
		return time.Time{}, err
	}
	var last spec.PostureLastRead
	if json.Unmarshal(data, &last) != nil || last.ConnectionID == "" {
		return time.Time{}, ErrNotSupported
	}
	if last.ScannedAt == nil {
		return time.Time{}, nil
	}
	return *last.ScannedAt, nil
}

// CostProgress is the state saved for the connection, nil without one.
func (s *Sender) CostProgress(
	ctx context.Context, destination spec.Destination, connectionID string,
) (json.RawMessage, error) {
	target := strings.TrimRight(destination.OTLPURL, "/") + CostPath + "?connection=" + url.QueryEscape(connectionID)
	data, err := s.progressRequest(ctx, http.MethodGet, target, destination.APIKey, nil)
	if err != nil {
		return nil, err
	}
	var progress spec.CostProgress
	if json.Unmarshal(data, &progress) != nil || progress.ConnectionID == "" {
		return nil, ErrNotSupported
	}
	if string(progress.State) == "null" {
		return nil, nil
	}
	return progress.State, nil
}

// SaveCostProgress saves a connection's state on its Site, or tells the Site that the connection no
// longer reads cost into it.
func (s *Sender) SaveCostProgress(
	ctx context.Context, destination spec.Destination, progress spec.CostProgress,
) error {
	body, err := json.Marshal(progress)
	if err != nil {
		return err
	}
	target := strings.TrimRight(destination.OTLPURL, "/") + CostPath
	data, err := s.progressRequest(ctx, http.MethodPut, target, destination.APIKey, body)
	if err != nil {
		return err
	}
	var answer struct {
		Saved bool `json:"saved"`
	}
	if json.Unmarshal(data, &answer) != nil || !answer.Saved {
		return ErrNotSupported
	}
	return nil
}

func (s *Sender) progressRequest(ctx context.Context, method, target, apiKey string, body []byte) ([]byte, error) {
	data, err := s.request(ctx, method, target, apiKey, body)
	var refused *StatusError
	if errors.As(err, &refused) &&
		(refused.Status == http.StatusNotFound || refused.Status == http.StatusMethodNotAllowed) {
		return nil, ErrNotSupported
	}
	return data, err
}

// request is one try, a POST with a gzipped body; anything but a 200 is a *StatusError.
func (s *Sender) request(ctx context.Context, method, target, apiKey string, body []byte) ([]byte, error) {
	request, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	if len(body) > 0 {
		request.Header.Set("Content-Type", "application/json")
	}
	if method == http.MethodPost {
		request.Header.Set("Content-Encoding", "gzip")
	}
	request.Header.Set("X-API-Key", apiKey)
	client := *s.Client
	client.Timeout = batchTryTimeout
	response, err := client.Do(request)
	if err != nil {
		return nil, err
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		answer, _ := io.ReadAll(io.LimitReader(response.Body, 512))
		seconds, _ := strconv.Atoi(response.Header.Get("Retry-After"))
		return nil, &StatusError{
			URL: target, Status: response.StatusCode, Body: strings.TrimSpace(string(answer)),
			RetryAfter: time.Duration(max(seconds, 0)) * time.Second,
		}
	}
	return io.ReadAll(io.LimitReader(response.Body, 1<<20))
}

// pause waits, or returns ctx's error when that ends first.
func (s *Sender) pause(ctx context.Context, wait time.Duration) error {
	if s.sleep != nil {
		return s.sleep(ctx, wait)
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func gzipJSON(body any) ([]byte, error) {
	var compressed bytes.Buffer
	writer := gzip.NewWriter(&compressed)
	if err := json.NewEncoder(writer).Encode(body); err != nil {
		return nil, err
	}
	if err := writer.Close(); err != nil {
		return nil, err
	}
	return compressed.Bytes(), nil
}
