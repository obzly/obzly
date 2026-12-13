// Package screenshots keeps the failure screenshots of browser monitors on the Site their results
// go to: in object storage, or on local disk without it. See docs/SYNTHETICS.md "Browser checks".
package screenshots

import (
	"time"

	"github.com/google/uuid"
)

// screenshot is a stored picture; Path is its object key, or its file below the local directory.
type screenshot struct {
	ID        uuid.UUID
	ProjectID *uuid.UUID
	Path      string
	InBucket  bool
	SizeBytes int
	CreatedAt time.Time
}

func (screenshot) TableName() string { return "synthetic_screenshots" }
