package segments

import (
	"context"
	"fmt"
	"strings"
	"time"

	"obzly/internal/telemetry"

	"github.com/google/uuid"
)

// repeatCheckRows is how many ids a cold merge compares at once: under 210 MB,
// where concatenating logs takes about 265 MB. A variable for tests.
var repeatCheckRows int64 = 4_000_000

// copyWithoutRepeatedIDs writes a cold merge's rows that where holds for to
// outputPath, one per CompactionUniqueColumn value, and returns how many rows
// it left out as copies. 0: none repeats and nothing was written, so that the
// merge (nearly every one) is the plain concatenation it always was.
//
// L1 merges drop the copies that meet there; the others were flushed up to a
// quarter of an hour apart and often meet here first. What is dropped is an
// exact list of rows, so a copy the check misses is kept, never a row lost.
func (c *Compactor) copyWithoutRepeatedIDs(
	stream, fromExpr string, args []any, where string, whereArgs []any, outputPath string, rows, rowBytes int64,
) (int64, error) {
	id, slices, err := c.slicesWithRepeats(stream, fromExpr, args, rows)
	if err != nil || len(slices) == 0 {
		return 0, err
	}

	// A table of the handle's in-memory database: a temporary one is only
	// seen by the connection that made it.
	table := "repeats_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err := c.db.Exec("CREATE TABLE " + table + " (file UBIGINT, file_row BIGINT, id_hash UBIGINT)"); err != nil {
		return 0, fmt.Errorf("failed to create the list of repeated rows: %w", err)
	}
	defer func() { _, _ = c.db.Exec("DROP TABLE IF EXISTS " + table) }()
	for _, slice := range slices {
		// By the id itself: a hash two ids share must not drop one of them.
		statement := fmt.Sprintf(`INSERT INTO %[1]s SELECT file_index, file_row_number, hash(%[2]s) FROM %[3]s
			WHERE %[4]s AND hash(%[2]s) IN (SELECT hash(%[2]s) FROM %[3]s WHERE %[4]s GROUP BY 1 HAVING count(*) > 1)
			QUALIFY row_number() OVER (PARTITION BY %[2]s ORDER BY file_index, file_row_number) > 1`,
			table, id, fromExpr, slice)
		if err := c.execGated(true, statement, append(append([]any{}, args...), args...)...); err != nil {
			return 0, fmt.Errorf("failed to list repeated rows: %w", err)
		}
	}
	var repeated int64
	if err := c.db.QueryRow("SELECT count(*) FROM " + table).Scan(&repeated); err != nil || repeated == 0 {
		return 0, err
	}

	// The hash makes sure that only a row with a repeated id is ever dropped,
	// whatever numbers DuckDB gives the files.
	query := fmt.Sprintf(`SELECT source.* FROM %s AS source ANTI JOIN %s AS repeats ON source.file_index = repeats.file
		AND source.file_row_number = repeats.file_row AND hash(source.%s) = repeats.id_hash`, fromExpr, table, id)
	if where != "" {
		query = "SELECT * FROM (" + query + ") WHERE " + where
		args = append(append([]any{}, args...), whereArgs...)
	}
	// Alone for the memory of the list, on one thread for the order of the rows.
	alone := admission{weight: sortingWeight, threads: compactorBaseThreads}
	if err := c.copyToSegment(query, args, outputPath, alone, rowBytes); err != nil {
		return 0, fmt.Errorf("failed to merge without repeated rows: %w", err)
	}
	telemetry.CompactionRepeatedRows.WithLabelValues(stream).Add(float64(repeated))
	return repeated, nil
}

// slicesWithRepeats returns stream's quoted id column and the conditions of the
// slices of fromExpr (rows rows) in which an id repeats, or a hash of one does.
func (c *Compactor) slicesWithRepeats(
	stream, fromExpr string, args []any, rows int64,
) (id string, repeating []string, err error) {
	column, timeColumn := CompactionUniqueColumn[stream], CompactionTimeColumn[stream]
	if column == "" {
		return "", nil, nil
	}
	present, err := columnsOf(c.db, fromExpr, args)
	if err != nil || !present[column] || !present[timeColumn] {
		return "", nil, err
	}
	if err := c.gate.Acquire(context.Background(), streamingWeight); err != nil {
		return "", nil, err
	}
	defer c.gate.Release(streamingWeight)

	id = `"` + column + `"`
	slices, err := c.repeatSlices(id, `"`+timeColumn+`"`, fromExpr, args, rows)
	if err != nil {
		return "", nil, fmt.Errorf("failed to slice merge for repeated ids: %w", err)
	}
	for _, slice := range slices {
		var repeats bool
		query := fmt.Sprintf("SELECT count(*) > count(DISTINCT hash(%s)) FROM %s WHERE %s", id, fromExpr, slice)
		if err := c.db.QueryRow(query, args...).Scan(&repeats); err != nil {
			return "", nil, fmt.Errorf("failed to check merge for repeated ids: %w", err)
		}
		if repeats {
			repeating = append(repeating, slice)
		}
	}
	return id, repeating, nil
}

// repeatSlices are conditions that split fromExpr's rows with an id into parts
// of about repeatCheckRows, both copies of a row in the same one. They have the
// same time, and a file covers few of the minutes, so a part reads only some
// row groups. Only a minute with more rows is split by the id's hash, which
// reads all of them for every part.
func (c *Compactor) repeatSlices(
	id, timeColumn, fromExpr string, args []any, rows int64,
) ([]string, error) {
	withID := id + " IS NOT NULL"
	if rows <= repeatCheckRows {
		return []string{withID}, nil
	}
	minutes, err := c.db.Query(fmt.Sprintf(`SELECT date_trunc('minute', %s::TIMESTAMP), count(*)
		FROM %s WHERE %s IS NOT NULL GROUP BY 1 ORDER BY 1`, timeColumn, fromExpr, timeColumn), args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = minutes.Close() }()

	var slices []string
	var from, to time.Time
	var inSlice int64
	add := func() {
		slice := fmt.Sprintf("%s AND %s >= TIMESTAMP '%s' AND %s < TIMESTAMP '%s'",
			withID, timeColumn, from.Format(time.DateTime), timeColumn, to.Format(time.DateTime))
		parts := (inSlice + repeatCheckRows - 1) / repeatCheckRows
		if parts <= 1 {
			slices = append(slices, slice)
			return
		}
		for part := range parts {
			slices = append(slices, fmt.Sprintf("%s AND hash(%s) %% %d = %d", slice, id, parts, part))
		}
	}
	for minutes.Next() {
		var start time.Time
		var count int64
		if err := minutes.Scan(&start, &count); err != nil {
			return nil, err
		}
		if inSlice > 0 && inSlice+count > repeatCheckRows {
			add()
			inSlice = 0
		}
		if inSlice == 0 {
			from = start.UTC()
		}
		to = start.UTC().Add(time.Minute)
		inSlice += count
	}
	if inSlice > 0 {
		add()
	}
	return slices, minutes.Err()
}
