package report

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"obzly/internal/synthetics/spec"
)

// ScreenshotPath is where a Site receives browser monitors' screenshots.
const ScreenshotPath = "/v1/synthetics/screenshots"

// ScreenshotPassedParam set to true says the pictured run didn't fail. Sites before v1.3.7 ignore it.
const ScreenshotPassedParam = "passed"

// SendScreenshot stores a JPEG on the destination's Site and returns its ID; passed is for a run
// that didn't fail.
func (s *Sender) SendScreenshot(
	ctx context.Context, destination spec.Destination, picture []byte, passed bool,
) (string, error) {
	url := strings.TrimRight(destination.OTLPURL, "/") + ScreenshotPath
	if passed {
		url += "?" + ScreenshotPassedParam + "=true"
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(picture))
	if err != nil {
		return "", err
	}
	request.Header.Set("Content-Type", "image/jpeg")
	request.Header.Set("X-API-Key", destination.APIKey)
	response, err := s.Client.Do(request)
	if err != nil {
		return "", err
	}
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(response.Body, 4096))
	if err != nil {
		return "", err
	}
	if response.StatusCode == http.StatusNotFound || response.StatusCode == http.StatusMethodNotAllowed {
		return "", errors.New("the Site takes no screenshots (older than v1.3.1, or its ingress blocks " +
			ScreenshotPath + ")")
	}
	if response.StatusCode != http.StatusOK {
		return "", &StatusError{Status: response.StatusCode, URL: url, Body: strings.TrimSpace(string(body))}
	}
	var stored struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(body, &stored); err != nil || stored.ID == "" {
		return "", fmt.Errorf("the Site's answer named no screenshot: %.200s", body)
	}
	return stored.ID, nil
}
