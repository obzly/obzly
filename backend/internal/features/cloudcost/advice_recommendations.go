package cloudcost

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"obzly/internal/synthetics/spec"
)

// keysPerQuery bounds the keys in one statement (Postgres takes 65,535 parameters).
const keysPerQuery = 1000

// adviceScope is what a batch says about which recommendations it can speak for.
type adviceScope struct {
	batch spec.AdviceBatch
	// sources of the sections that came back ok: all a probe before v1.3.11 says.
	sources []string
}

// stores reports whether to keep what the batch recommends from source. A probe that says what it
// read sends only what it found: right, whatever else it couldn't read.
func (a adviceScope) stores(source string) bool {
	return a.batch.Scoped || slices.Contains(a.sources, source)
}

// read reports whether the batch looked where the recommendation was, so that missing means done.
func (a adviceScope) read(row recommendationRow) bool {
	if !a.batch.Scoped {
		return slices.Contains(a.sources, row.Source)
	}
	return slices.ContainsFunc(a.batch.Read, func(read spec.AdviceRead) bool {
		return slices.Contains(sectionSources[read.Section], row.Source) &&
			strings.EqualFold(read.Account, row.Account) &&
			(len(read.Regions) == 0 || slices.Contains(read.Regions, row.Region))
	})
}

// change identifies what a recommendation is about, whoever recommends it.
type change struct{ resource, kind string }

func changeOf(row recommendationRow) change { return change{row.ResourceKey, row.Kind} }

// replaceRecommendations stores what the batch recommends. A recommendation it no longer makes was
// acted on, but only where the batch looked; one of an account or region that is gone is dropped.
// The provider's recommendation replaces Obzly's own for the same change and takes over its state.
func (s *Service) replaceRecommendations(
	tx *gorm.DB, projectID, connectionID uuid.UUID, batch spec.AdviceBatch, sources []string, refreshed time.Time,
) error {
	scope := adviceScope{batch: batch, sources: sources}
	var previous []recommendationRow
	if err := tx.Where("project_id = ? AND connection_id = ?", projectID, connectionID).
		Find(&previous).
		Error; err != nil {
		return err
	}

	fresh := map[string]bool{}
	recommended := map[change]bool{}
	byProvider := map[change]string{}
	for _, rec := range batch.Recommendations {
		about := change{clipAdvice(rec.ResourceKey, 2048), rec.Kind}
		recommended[about] = true
		if scope.stores(rec.Source) {
			fresh[rec.Key] = true
			if rec.Source != spec.RecommendFromObzly {
				byProvider[about] = rec.Key
			}
		}
	}
	for _, row := range previous {
		about := changeOf(row)
		// One not read for long counts nowhere: Obzly's own takes over then.
		if row.Source != spec.RecommendFromObzly && !fresh[row.Key] && byProvider[about] == "" && !scope.read(row) &&
			row.RefreshedAt.After(refreshed.Add(-adviceStaleAfter)) &&
			spec.StillCovered(batch.Accounts, row.Account, row.Region) {
			byProvider[about] = row.Key
		}
	}

	rows := make([]recommendationRow, 0, len(batch.Recommendations))
	replacedBy := map[change]string{}
	fresh = map[string]bool{}
	for _, rec := range batch.Recommendations {
		if !scope.stores(rec.Source) || fresh[rec.Key] {
			continue
		}
		row, err := newRecommendation(tx, projectID, connectionID, batch, rec, refreshed)
		if err != nil {
			return err
		}
		if provider := byProvider[changeOf(row)]; provider != "" && row.Source == spec.RecommendFromObzly {
			continue
		}
		fresh[row.Key] = true
		replacedBy[changeOf(row)] = row.Key
		rows = append(rows, row)
	}
	for about, key := range byProvider {
		replacedBy[about] = key
	}

	var done []recommendationRow
	moved := map[string]string{}
	remove := make([]string, 0, len(previous))
	for _, row := range previous {
		successor := replacedBy[changeOf(row)]
		switch {
		case fresh[row.Key], !spec.StillCovered(batch.Accounts, row.Account, row.Region):
		case successor != "" && successor != row.Key:
			moved[row.Key] = successor
		case !scope.read(row), !batch.Scoped && recommended[changeOf(row)]:
			// Not looked at, or (a probe before v1.3.11) recommended by a section that didn't come back ok.
			continue
		default:
			done = append(done, row)
		}
		remove = append(remove, row.Key)
	}
	for keys := range slices.Chunk(remove, keysPerQuery) {
		if err := tx.Where("project_id = ? AND connection_id = ? AND key IN ?", projectID, connectionID, keys).
			Delete(&recommendationRow{}).Error; err != nil {
			return err
		}
	}
	if len(rows) > 0 {
		if err := tx.CreateInBatches(rows, 500).Error; err != nil {
			return err
		}
	}
	if err := moveStates(tx, projectID, moved, append(rows, previous...)); err != nil {
		return err
	}
	return markDone(tx, projectID, done, fresh, refreshed)
}

func newRecommendation(
	tx *gorm.DB, projectID, connectionID uuid.UUID, batch spec.AdviceBatch, rec spec.CostRecommendation,
	refreshed time.Time,
) (recommendationRow, error) {
	row := recommendationRow{
		ProjectID: projectID, ConnectionID: connectionID, Key: rec.Key, ConnectionName: batch.ConnectionName,
		Provider: batch.Provider, Source: rec.Source, Kind: rec.Kind, Account: rec.Account, Region: rec.Region,
		ResourceKey: clipAdvice(rec.ResourceKey, 2048), ResourceName: clipAdvice(rec.ResourceName, 300),
		ResourceType: clipAdvice(rec.ResourceType, 100), Action: clipAdvice(rec.Action, maxAdviceText),
		Current: clipAdvice(rec.Current, 200), Target: clipAdvice(rec.Target, 200),
		Currency: strings.ToUpper(rec.Currency), SavingsShare: rec.SavingsShare,
		Effort: oneOf(rec.Effort, adviceLevels, "medium"), Risk: oneOf(rec.Risk, adviceLevels, "low"),
		Evidence: boundedMap(rec.Evidence), RefreshedAt: refreshed,
	}
	if rec.MonthlySavingsMicros > 0 && currencyPattern.MatchString(row.Currency) {
		text := microsText(rec.MonthlySavingsMicros)
		row.MonthlySavings = &text
	} else if rec.SavingsShare > 0 {
		currency, monthly, found, err := resourceMonthlyCost(tx, projectID, rec.ResourceKey, refreshed)
		if err != nil {
			return row, err
		}
		if found {
			text := fmt.Sprintf("%.6f", monthly*min(rec.SavingsShare, 1))
			row.MonthlySavings, row.Currency = &text, currency
		}
	}
	return row, nil
}

// moveStates gives what people decided about a recommendation to the one that replaces it, except
// where they decided about that one too.
func moveStates(tx *gorm.DB, projectID uuid.UUID, moved map[string]string, rows []recommendationRow) error {
	if len(moved) == 0 {
		return nil
	}
	byKey := map[string]recommendationRow{}
	for _, row := range rows {
		if _, listed := byKey[row.Key]; !listed {
			byKey[row.Key] = row
		}
	}
	keys := make([]string, 0, 2*len(moved))
	for from, to := range moved {
		keys = append(keys, from, to)
	}
	states := map[string]recommendationState{}
	for chunk := range slices.Chunk(keys, keysPerQuery) {
		var found []recommendationState
		if err := tx.Where("project_id = ? AND key IN ?", projectID, chunk).Find(&found).Error; err != nil {
			return err
		}
		for _, state := range found {
			states[state.Key] = state
		}
	}
	for from, to := range moved {
		state, decided := states[from]
		if !decided {
			continue
		}
		if err := tx.Where("project_id = ? AND key = ?", projectID, from).
			Delete(&recommendationState{}).
			Error; err != nil {
			return err
		}
		if state.Status == statusOpen || decidedByPerson(states[to]) {
			continue
		}
		row := byKey[to]
		state.Key, state.Action, state.ResourceKey, state.ResourceName = to, row.Action, row.ResourceKey, row.ResourceName
		if state.Status != statusDone {
			state.Currency, state.ExpectedMonthly = row.Currency, parseAmount(row.MonthlySavings)
		}
		if err := tx.Save(&state).Error; err != nil {
			return err
		}
		states[to] = state
	}
	return nil
}

func decidedByPerson(state recommendationState) bool {
	return state.Status == statusPlanned || state.Status == statusDismissed ||
		state.Status == statusDone && state.DoneBy != doneByDetected
}

// markDone records the recommendations no longer made as done; one that comes back after being
// detected as done wasn't (a done one someone marked stays done).
func markDone(
	tx *gorm.DB, projectID uuid.UUID, done []recommendationRow, fresh map[string]bool, refreshed time.Time,
) error {
	for _, row := range done {
		if err := tx.Exec(
			`INSERT INTO cost_recommendation_states (project_id, key, status, action, resource_key,
				resource_name, currency, expected_monthly, done_at, done_by, last_seen_at, updated_at)
			VALUES (?, ?, 'done', ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (project_id, key) DO UPDATE SET status = 'done', done_at = EXCLUDED.done_at,
				done_by = EXCLUDED.done_by, currency = EXCLUDED.currency, last_seen_at = EXCLUDED.last_seen_at,
				expected_monthly = COALESCE(cost_recommendation_states.expected_monthly, EXCLUDED.expected_monthly),
				measure_after = NULL, updated_at = EXCLUDED.updated_at
			WHERE cost_recommendation_states.status IN ('open', 'planned')`,
			projectID,
			row.Key,
			row.Action,
			row.ResourceKey,
			row.ResourceName,
			row.Currency,
			row.MonthlySavings,
			refreshed,
			doneByDetected,
			row.RefreshedAt,
			refreshed,
		).Error; err != nil {
			return err
		}
	}
	back := make([]string, 0, len(fresh))
	for key := range fresh {
		back = append(back, key)
	}
	for keys := range slices.Chunk(back, keysPerQuery) {
		if err := tx.Exec(`UPDATE cost_recommendation_states SET status = 'open', done_at = NULL, done_by = '',
				realized_monthly = NULL, measured_at = NULL, last_seen_at = NULL, measure_after = NULL, updated_at = ?
			WHERE project_id = ? AND key IN ? AND status = 'done' AND done_by = ?`,
			refreshed, projectID, keys, doneByDetected).Error; err != nil {
			return err
		}
	}
	return nil
}
