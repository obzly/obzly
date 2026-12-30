package segments

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"obzly/internal/util/logger"

	"github.com/google/uuid"
)

// RollupSourcePlaceholder marks where a rollup query reads the source
// segment (any number of times); RollupPartsPlaceholder where a combining
// query reads the parts' rows.
const (
	RollupSourcePlaceholder = "{{rollup_source}}"
	RollupPartsPlaceholder  = "{{rollup_parts}}"
)

// rollupTimeSlices: the parts a statement grouping by timestamp is run in after
// running out of memory, as a small worker can't hold every group of a segment.
var rollupTimeSlices = []int{4, 16}

// BuildRollupQuery writes stream's rollup of one segment of sourceStream:
// query's rows, with the segment (read as sourceStream's current schema,
// legacy files included) at each RollupSourcePlaceholder. The result has a
// timestamp column; it's a final-level segment whose stats name record as
// its source, nil when the query returns no rows. joins: the query holds
// the segment in memory (a self-join), so it takes a sort's share of the
// compactor's memory.
func (c *Compactor) BuildRollupQuery(
	record *SegmentRecord, sourceStream, stream, query, dataDir string, joins bool,
) (*Segment, error) {
	return c.BuildRollupQueries(record, sourceStream, stream, []string{query}, "", dataDir, joins)
}

// BuildRollupQueries is BuildRollupQuery over parts: each query writes its
// rows on its own (a part of a join too big to hold at once), and combine
// (at RollupPartsPlaceholder; "" for all rows by timestamp) merges them.
func (c *Compactor) BuildRollupQueries(
	record *SegmentRecord, sourceStream, stream string, queries []string, combine, dataDir string, joins bool,
) (*Segment, error) {
	source, sourceArgs := SourceExpr(sourceStream, []ResolvedFile{{Path: record.Path, Legacy: record.IsLegacy()}})
	return c.buildRollup(record, source, sourceArgs, stream, queries, combine, dataDir, joins)
}

// MergeGroupedRollups writes merged's stream rollup from its sources'
// rollups (rollups, all of stream): SELECT selectList FROM them GROUP BY
// groupBy, which re-adds their counts. A merge that only concatenates its
// sources (a cold merge without RepeatedRows) has exactly their rows, so this
// equals a rollup of merged itself without reading it (often a download of up
// to 1 GB).
func (c *Compactor) MergeGroupedRollups(
	merged *SegmentRecord, rollups []*SegmentRecord, stream, selectList, groupBy, dataDir string,
) (*Segment, error) {
	if len(rollups) == 0 {
		return nil, fmt.Errorf("no %s rollups to merge", stream)
	}
	paths := make([]string, len(rollups))
	for i, rollup := range rollups {
		if rollup.Stream != stream {
			return nil, fmt.Errorf("rollup %s is not of stream %s", rollup.ID, stream)
		}
		paths[i] = rollup.Path
	}
	source, sourceArgs := ParquetFilesExpr(paths)
	query := "SELECT " + selectList + " FROM " + RollupSourcePlaceholder + " GROUP BY " + groupBy
	return c.buildRollup(merged, source, sourceArgs, stream, []string{query}, "", dataDir, false)
}

// buildRollup is BuildRollupQueries reading source (with sourceArgs) at
// each RollupSourcePlaceholder, for record.
func (c *Compactor) buildRollup(
	record *SegmentRecord, source string, sourceArgs []any, stream string, queries []string, combine,
	dataDir string, joins bool,
) (*Segment, error) {
	segmentDir := filepath.Join(dataDir, stream, record.ProjectID.String())
	if err := os.MkdirAll(segmentDir, 0o755); err != nil {
		return nil, fmt.Errorf("failed to create rollup directory: %w", err)
	}
	outputPath := filepath.Join(segmentDir, fmt.Sprintf("%d_%s.parquet", time.Now().UnixNano(), uuid.NewString()[:8]))

	var parts []string
	defer func() {
		for _, part := range parts {
			_ = os.Remove(part)
		}
	}()
	for i, query := range queries {
		reads := strings.Count(query, RollupSourcePlaceholder)
		if reads == 0 {
			return nil, fmt.Errorf("%s rollup query doesn't read its source", stream)
		}
		var args []any
		for range reads {
			args = append(args, sourceArgs...)
		}
		path := outputPath
		if len(queries) > 1 {
			path = fmt.Sprintf("%s.part%d", outputPath, i)
			parts = append(parts, path)
		}
		query = strings.ReplaceAll(query, RollupSourcePlaceholder, source)
		var err error
		if joins {
			err = c.execGated(true, compactionCopySQL(query, path), args...)
		} else {
			err = c.writeGrouped(record, query, args, path, false)
		}
		if err != nil {
			_ = os.Remove(outputPath)
			return nil, fmt.Errorf("failed to build %s rollup of segment %s: %w", stream, record.ID, err)
		}
	}
	if len(parts) > 0 {
		if combine == "" {
			combine = "SELECT * FROM " + RollupPartsPlaceholder + " ORDER BY timestamp"
		}
		files, args := ParquetFilesExpr(parts)
		if err := c.writeGrouped(record, strings.Replace(combine, RollupPartsPlaceholder, files, 1), args,
			outputPath, true); err != nil {
			_ = os.Remove(outputPath)
			return nil, fmt.Errorf("failed to combine %s rollup parts of segment %s: %w", stream, record.ID, err)
		}
	}

	var rows int64
	var minTime, maxTime *time.Time
	if err := c.db.QueryRow("SELECT count(*), min(timestamp), max(timestamp) FROM read_parquet(?)", outputPath).
		Scan(&rows, &minTime, &maxTime); err != nil {
		_ = os.Remove(outputPath)
		return nil, fmt.Errorf("failed to read rollup of segment %s: %w", record.ID, err)
	}
	if rows == 0 || minTime == nil || maxTime == nil {
		_ = os.Remove(outputPath)
		return nil, nil
	}
	info, err := os.Stat(outputPath)
	if err != nil {
		return nil, fmt.Errorf("failed to stat rollup: %w", err)
	}
	return &Segment{
		Path:          outputPath,
		ProjectID:     record.ProjectID,
		Stream:        stream,
		RowCount:      int(rows),
		SizeBytes:     info.Size(),
		RawSizeBytes:  info.Size(),
		MinTime:       minTime.UTC(),
		MaxTime:       maxTime.UTC(),
		CreatedAt:     time.Now().UTC(),
		SchemaVersion: CurrentSchemaVersion,
		Stats:         &SegmentStats{Source: record.ID.String()},
		Level:         LevelCold,
	}, nil
}

// writeGrouped writes the rows of query, which groups or orders by its
// timestamp column, to path: at once, or part by part when that takes more
// memory than there is.
func (c *Compactor) writeGrouped(record *SegmentRecord, query string, args []any, path string, sorts bool) error {
	err := c.execGated(sorts, compactionCopySQL(query, path), args...)
	for _, slices := range rollupTimeSlices {
		if !isOutOfMemory(err) {
			break
		}
		logger.GetLogger().Info("rollup ran out of memory, building it in parts",
			"segmentId", record.ID, "parts", slices)
		err = c.writeSlices(timeSlices(query, record, slices), args, path, sorts)
	}
	return err
}

func (c *Compactor) writeSlices(queries []string, args []any, path string, sorts bool) error {
	parts := make([]string, len(queries))
	for i := range queries {
		parts[i] = fmt.Sprintf("%s.slice%d", path, i)
	}
	defer func() {
		for _, part := range parts {
			_ = os.Remove(part)
		}
	}()
	for i, query := range queries {
		if err := c.execGated(sorts, compactionCopySQL(query, parts[i]), args...); err != nil {
			return err
		}
	}
	files, fileArgs := ParquetFilesExpr(parts)
	return c.execGated(true, compactionCopySQL("SELECT * FROM "+files+" ORDER BY timestamp", path), fileArgs...)
}

// timeSlices is query, which groups by its timestamp column, as slices
// queries that each build the groups of a part of record's time. A plain range
// on that column is applied before grouping (DuckDB keeps a hash of it above),
// and no group is in two of them.
func timeSlices(query string, record *SegmentRecord, slices int) []string {
	width := record.MaxTime.Sub(record.MinTime) / time.Duration(slices)
	queries := make([]string, slices)
	for slice := range slices {
		var bounds []string
		if slice > 0 {
			bounds = append(bounds, "timestamp >= "+timestampSQL(record.MinTime.Add(time.Duration(slice)*width)))
		}
		if slice < slices-1 {
			bounds = append(bounds, "timestamp < "+timestampSQL(record.MinTime.Add(time.Duration(slice+1)*width)))
		}
		queries[slice] = "SELECT * FROM (" + query + ") WHERE " + strings.Join(bounds, " AND ")
	}
	return queries
}

func timestampSQL(at time.Time) string {
	return "TIMESTAMP '" + at.UTC().Format("2006-01-02 15:04:05.000000") + "'"
}
