package dashboards_services

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	dashboards_models "obzly/internal/features/dashboards/models"
)

// obzlyExportVersion is the "obzlyDashboard" version the UI's Export writes.
const obzlyExportVersion = 1

const maxTitleRunes = 255

// obzlyExport is a dashboard as Export writes it: the create request's fields
// and "obzlyDashboard". A dashboard read from the API imports too; its id,
// project, folder and pin are left behind.
type obzlyExport struct {
	Version     int                          `json:"obzlyDashboard"`
	Title       string                       `json:"title"`
	Description string                       `json:"description"`
	Tabs        []dashboards_models.Tab      `json:"tabs"`
	Variables   []dashboards_models.Variable `json:"variables"`
}

// importObzlyDashboard keeps everything, queries included; the caller
// validates the tabs and variables as it would for a new dashboard.
func importObzlyDashboard(rawJSON string) (*obzlyExport, []string, error) {
	var export obzlyExport
	if err := json.Unmarshal([]byte(rawJSON), &export); err != nil {
		return nil, nil, fmt.Errorf("invalid JSON: %w", err)
	}
	if export.Tabs == nil {
		return nil, nil, errors.New("this isn't an Obzly dashboard export: it has no tabs")
	}

	var warnings []string
	if export.Version > obzlyExportVersion {
		warnings = append(warnings, "This export comes from a newer Obzly: settings this version "+
			"doesn't know were left out.")
	}

	export.Title = strings.TrimSpace(export.Title)
	if export.Title == "" {
		export.Title = "Imported dashboard"
	}
	if utf8.RuneCountInString(export.Title) > maxTitleRunes {
		export.Title = string([]rune(export.Title)[:maxTitleRunes])
	}
	return &export, warnings, nil
}
