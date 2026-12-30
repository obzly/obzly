package cloudcost

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"obzly/internal/features/cloudstaging"
	"obzly/internal/synthetics/spec"
)

const (
	maxBatchChunks  = 1000
	maxBatchDays    = 400
	insertBatchSize = 2000
	// maxChunkRows is what a probe sends at once; it bounds the memory of applying a batch.
	maxChunkRows = 20_000
)

var currencyPattern = regexp.MustCompile(`^[A-Z]{3}$`)

// ErrInvalidBatch: the probe sent something this Site won't store.
var ErrInvalidBatch = errors.New("invalid cost batch")

// Receive stores one chunk of a batch for project; once all chunks are here the batch replaces its
// days (costQueue).
func (s *Service) Receive(ctx context.Context, projectID uuid.UUID, batch spec.CostBatch) (cloudstaging.Result, error) {
	if err := validateBatch(batch); err != nil {
		return cloudstaging.Result{}, fmt.Errorf("%w: %v", ErrInvalidBatch, err)
	}
	payload, err := json.Marshal(batch)
	if err != nil {
		return cloudstaging.Result{}, err
	}
	return s.costBatches.Receive(ctx, projectID, cloudstaging.Chunk{
		BatchID: batch.BatchID, Seq: batch.Seq, Total: batch.Total, ConnectionID: uuid.MustParse(batch.ConnectionID),
		Payload: payload, Items: len(batch.Rows),
	})
}

func (s *Service) costQueue() *cloudstaging.Queue {
	return cloudstaging.NewQueue(&cloudstaging.Queue{
		Table: cloudstaging.CostTable, MaxBytes: cloudstaging.CostMaxBytes, Apply: s.applyCost, Log: s.log,
		// Both sources: export rows replace API rows, so they can't apply side by side.
		Locks: func(_, connectionID uuid.UUID) []string {
			return []string{
				"cloud-cost-connection:" + connectionID.String() + ":" + spec.CostSourceAPI,
				"cloud-cost-connection:" + connectionID.String() + ":" + spec.CostSourceExport,
			}
		},
	})
}

// applyCost replaces the batch's days with its rows, a chunk at a time, in the queue's transaction.
func (s *Service) applyCost(tx *gorm.DB, batch cloudstaging.Batch) (func(context.Context), error) {
	var head spec.CostBatch
	var forecast []spec.CostForecast
	rows, viaExport := 0, false
	err := batch.Each(tx, func(payload []byte) error {
		var chunk spec.CostBatch
		if err := json.Unmarshal(payload, &chunk); err != nil {
			return fmt.Errorf("%w: %v", cloudstaging.ErrUnusable, err)
		}
		if len(chunk.Forecast) > 0 {
			forecast = chunk.Forecast
		}
		if head.BatchID == "" {
			head = chunk
			head.Rows = nil
			var err error
			if viaExport, err = hasExport(tx, batch, chunk.Source); err != nil {
				return err
			}
			if err := deleteDays(tx, batch, head); err != nil {
				return err
			}
		}
		rows += len(chunk.Rows)
		return insertRows(tx, batch, head, chunk.Rows, viaExport)
	})
	if err != nil {
		return nil, err
	}
	if err := settleSources(tx, batch, head, viaExport); err != nil {
		return nil, err
	}
	if err := storeSource(tx, batch, head, rows); err != nil {
		return nil, err
	}
	if err := storeForecast(tx, batch, forecast); err != nil {
		return nil, err
	}
	// A connection that delivers again is live again.
	if err := tx.Exec(`DELETE FROM cloud_cost_retired WHERE project_id = ? AND connection_id = ?`, batch.ProjectID,
		batch.ConnectionID).Error; err != nil {
		return nil, err
	}
	if head.From == "" {
		return nil, nil
	}
	if err := recheckRetired(tx, batch.ProjectID, batch.ConnectionID, head.From, head.To); err != nil {
		return nil, err
	}
	return func(ctx context.Context) {
		if err := s.detectAnomalies(ctx, batch.ProjectID, batch.ConnectionID, s.now()); err != nil {
			s.log.Warn("Cost anomaly detection failed", "connection", head.ConnectionName, "error", err)
		}
	}, nil
}

// hasExport: the connection's days come from an export too, so the API's names follow the export's.
func hasExport(tx *gorm.DB, batch cloudstaging.Batch, source string) (bool, error) {
	if source == spec.CostSourceExport {
		return true, nil
	}
	var count int64
	err := tx.Raw(`SELECT count(*) FROM cloud_cost_sources WHERE project_id = ? AND connection_id = ?
		AND source = 'export'`, batch.ProjectID, batch.ConnectionID).Scan(&count).Error
	return count > 0, err
}

// deleteDays: export rows replace both sources for their days, as a day holds one source.
func deleteDays(tx *gorm.DB, batch cloudstaging.Batch, head spec.CostBatch) error {
	if head.From == "" {
		return nil
	}
	sources := []string{head.Source}
	if head.Source == spec.CostSourceExport {
		sources = append(sources, spec.CostSourceAPI)
	}
	return tx.Exec(`DELETE FROM cloud_cost_daily WHERE project_id = ? AND connection_id = ? AND source IN ?
		AND day BETWEEN ? AND ?`, batch.ProjectID, batch.ConnectionID, sources, head.From, head.To).Error
}

func insertRows(
	tx *gorm.DB, batch cloudstaging.Batch, head spec.CostBatch, incoming []spec.CostRow, viaExport bool,
) error {
	if head.From == "" {
		return nil
	}
	rows := make([]costDaily, 0, len(incoming))
	for _, row := range incoming {
		if row.Day < head.From || row.Day > head.To {
			continue
		}
		rows = append(rows, costDaily{
			ProjectID: batch.ProjectID, ConnectionID: batch.ConnectionID, Source: head.Source, Day: row.Day,
			Provider: head.Provider, BillingAccount: clip(row.BillingAccount),
			SubAccount: clip(subAccountName(head.Provider, row.SubAccount)), SubAccountName: clip(row.SubAccountName),
			Service: clip(serviceName(head.Provider, head.Source, row.Service, viaExport)),
			Region:  clip(regionName(head.Provider, row.Region)), Resource: clipLong(row.Resource),
			ChargeCategory: clip(row.ChargeCategory), PricingCategory: clip(row.PricingCategory),
			Currency: row.Currency, Billed: microsText(row.BilledMicros), Effective: microsText(row.EffectiveMicros),
			List: microsText(row.ListMicros), Tags: jsonMap(row.Tags), Estimated: row.Estimated,
		})
	}
	if len(rows) == 0 {
		return nil
	}
	return tx.CreateInBatches(rows, insertBatchSize).Error
}

// settleSources keeps API rows next to an export's: the export's days stay the export's, and the
// other days use its names.
func settleSources(tx *gorm.DB, batch cloudstaging.Batch, head spec.CostBatch, viaExport bool) error {
	if head.From != "" && head.Source == spec.CostSourceAPI {
		if err := tx.Exec(`DELETE FROM cloud_cost_daily d WHERE d.project_id = ? AND d.connection_id = ?
			AND d.source = 'api' AND d.day BETWEEN ? AND ? AND EXISTS (SELECT 1 FROM cloud_cost_daily e
			WHERE e.project_id = d.project_id AND e.connection_id = d.connection_id AND e.source = 'export'
			AND e.day = d.day)`, batch.ProjectID, batch.ConnectionID, head.From, head.To).Error; err != nil {
			return err
		}
	}
	return renameAPIRows(tx, batch, head.Provider, viaExport)
}

// storeSource records what the source delivered and which days it has by now.
func storeSource(tx *gorm.DB, batch cloudstaging.Batch, head spec.CostBatch, rows int) error {
	var stored []CoveredDays
	if err := tx.Raw(`SELECT covered_from, covered_to, covered FROM cloud_cost_sources
		WHERE project_id = ? AND connection_id = ? AND source = ? FOR UPDATE`, batch.ProjectID, batch.ConnectionID,
		head.Source).Scan(&stored).Error; err != nil {
		return err
	}
	var ranges dayRanges
	if len(stored) > 0 {
		ranges = stored[0].ranges()
	}
	var from, to, finalThrough any
	if head.From != "" {
		from, to = head.From, head.To
		ranges = ranges.with(head.From, head.To)
	}
	if head.FinalThrough != "" {
		finalThrough = head.FinalThrough
	}
	return tx.Exec(`INSERT INTO cloud_cost_sources (project_id, connection_id, source, connection_name, provider,
			from_day, to_day, final_through, rows, covered_from, covered_to, covered, delivered_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NOW())
		ON CONFLICT (project_id, connection_id, source) DO UPDATE SET
			connection_name = EXCLUDED.connection_name, provider = EXCLUDED.provider,
			from_day = COALESCE(EXCLUDED.from_day, cloud_cost_sources.from_day),
			to_day = COALESCE(EXCLUDED.to_day, cloud_cost_sources.to_day),
			final_through = COALESCE(EXCLUDED.final_through, cloud_cost_sources.final_through),
			rows = CASE WHEN EXCLUDED.from_day IS NULL THEN cloud_cost_sources.rows ELSE EXCLUDED.rows END,
			covered_from = LEAST(cloud_cost_sources.covered_from, EXCLUDED.covered_from),
			covered_to = GREATEST(cloud_cost_sources.covered_to, EXCLUDED.covered_to),
			covered = EXCLUDED.covered,
			delivered_at = NOW()`,
		batch.ProjectID, batch.ConnectionID, head.Source, clip(head.ConnectionName), head.Provider, from, to,
		finalThrough, rows, from, to, ranges).Error
}

func storeForecast(tx *gorm.DB, batch cloudstaging.Batch, forecasts []spec.CostForecast) error {
	for _, forecast := range forecasts {
		month, err := time.Parse("2006-01", forecast.Month)
		if err != nil || !currencyPattern.MatchString(forecast.Currency) {
			continue
		}
		err = tx.Exec(`INSERT INTO cloud_cost_forecasts (project_id, connection_id, month, currency, actual, remaining,
				updated_at) VALUES (?, ?, ?, ?, 0, ?, NOW())
			ON CONFLICT (project_id, connection_id, month, currency) DO UPDATE SET
				remaining = EXCLUDED.remaining, updated_at = NOW()`,
			batch.ProjectID, batch.ConnectionID, month.Format(dayLayout), forecast.Currency,
			microsText(forecast.RemainingMicros)).Error
		if err != nil {
			return err
		}
	}
	return nil
}

func validateBatch(batch spec.CostBatch) error {
	if batch.BatchID == "" || len(batch.BatchID) > 64 {
		return errors.New("no batch ID")
	}
	if batch.Total < 1 || batch.Total > maxBatchChunks || batch.Seq < 1 || batch.Seq > batch.Total {
		return errors.New("bad chunk numbering")
	}
	if _, err := uuid.Parse(batch.ConnectionID); err != nil {
		return errors.New("the connection ID isn't a UUID")
	}
	if batch.Source != spec.CostSourceExport && batch.Source != spec.CostSourceAPI {
		return errors.New("source must be export or api")
	}
	if batch.Provider != spec.ProviderAWS && batch.Provider != spec.ProviderAzure {
		return errors.New("provider must be aws or azure")
	}
	if batch.From != "" {
		from, err := parseDay(batch.From)
		if err != nil {
			return err
		}
		to, err := parseDay(batch.To)
		if err != nil {
			return err
		}
		if to.Before(from) || to.Sub(from) > maxBatchDays*24*time.Hour {
			return fmt.Errorf("a batch covers 1 to %d days", maxBatchDays)
		}
	}
	if batch.FinalThrough != "" {
		if _, err := parseDay(batch.FinalThrough); err != nil {
			return err
		}
	}
	if len(batch.Rows) > maxChunkRows {
		return fmt.Errorf("a chunk has at most %d rows", maxChunkRows)
	}
	for _, row := range batch.Rows {
		if _, err := parseDay(row.Day); err != nil {
			return err
		}
		if !currencyPattern.MatchString(row.Currency) {
			return fmt.Errorf("%q isn't a currency code", row.Currency)
		}
		if len(row.Tags) > 20 {
			return errors.New("too many tags on a row")
		}
	}
	return nil
}

func clip(value string) string { return cloudstaging.Cut(value, 256) }

func clipLong(value string) string { return cloudstaging.Cut(value, 1024) }
