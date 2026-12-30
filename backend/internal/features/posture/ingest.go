package posture

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"obzly/internal/features/cloudstaging"
	"obzly/internal/synthetics/spec"
)

const (
	maxBatchChunks = 200
	// maxChunkFindings is what a probe sends at once.
	maxChunkFindings = 5000
	// suppressedByNative marks a suppression that follows Security Hub's; one a user made has their
	// email address, and stays theirs.
	suppressedByNative   = "Security Hub"
	nativeSuppressReason = "Suppressed in Security Hub"
	maxTextChars         = 1000
	maxEvidence          = 20
)

// Received answers a chunk. Skipped: how many of its findings were left out; one that can't be
// stored doesn't cost the refresh.
type Received struct {
	cloudstaging.Result
	Skipped int `json:"skipped"`
}

// Receive stages one chunk of a batch and applies the batch once all chunks have arrived.
func (s *Service) Receive(ctx context.Context, projectID uuid.UUID, batch spec.PostureBatch) (Received, error) {
	if err := validateBatch(batch); err != nil {
		return Received{}, fmt.Errorf("%w: %v", ErrInvalidBatch, err)
	}
	skipped := 0
	var why error
	valid := func(findings []spec.PostureFinding) []spec.PostureFinding {
		return slices.DeleteFunc(slices.Clone(findings), func(finding spec.PostureFinding) bool {
			err := validateFinding(finding)
			if err != nil {
				skipped, why = skipped+1, err
			}
			return err != nil
		})
	}
	batch.Findings = valid(batch.Findings)
	if batch.Recheck != nil {
		batch.Recheck = &spec.PostureRecheck{Runs: batch.Recheck.Runs, Findings: valid(batch.Recheck.Findings)}
	}
	if skipped > 0 {
		s.log.Warn("Posture findings left out", "project_id", projectID, "connection_id", batch.ConnectionID,
			"count", skipped, "reason", why)
	}
	payload, err := json.Marshal(batch)
	if err != nil {
		return Received{}, err
	}
	items := itemsOf(batch)
	result, err := s.batches.Receive(ctx, projectID, cloudstaging.Chunk{
		BatchID: batch.BatchID, Seq: batch.Seq, Total: batch.Total, ConnectionID: uuid.MustParse(batch.ConnectionID),
		Payload: payload, Items: items,
	})
	return Received{Result: result, Skipped: skipped}, err
}

// itemsOf counts controls and standards too: empty ones are 3 bytes of JSON and up to 32 in memory.
func itemsOf(batch spec.PostureBatch) int {
	const refsPerItem = 8
	batch = batch.FromWire()
	items, refs := len(batch.Findings)+len(batch.Runs), 0
	for i := range batch.Findings {
		refs += len(batch.Findings[i].Standards)
	}
	for i := range batch.Runs {
		refs += len(batch.Runs[i].Passed) + len(batch.Runs[i].Failed) + len(batch.Runs[i].Partial)
	}
	return items + refs/refsPerItem
}

func (s *Service) queue() *cloudstaging.Queue {
	return cloudstaging.NewQueue(&cloudstaging.Queue{
		Table: cloudstaging.PostureTable, MaxBytes: cloudstaging.PostureMaxBytes, Apply: s.apply, Log: s.log,
		Locks: func(projectID, connectionID uuid.UUID) []string {
			return []string{"cloud-posture:" + projectID.String() + ":" + connectionID.String()}
		},
	})
}

// apply merges a complete batch: its runs replace their scopes' runs, its findings open or
// reopen, and open findings it no longer has resolve where an ok run read their scope again. That
// needs every finding at once, so the queue's cap bounds what it holds.
func (s *Service) apply(tx *gorm.DB, batch cloudstaging.Batch) (func(context.Context), error) {
	var merged spec.PostureBatch
	err := batch.Each(tx, func(payload []byte) error {
		var chunk spec.PostureBatch
		if err := json.Unmarshal(payload, &chunk); err != nil {
			return fmt.Errorf("%w: %v", cloudstaging.ErrUnusable, err)
		}
		chunk = chunk.FromWire()
		if merged.BatchID == "" {
			merged = chunk
			return nil
		}
		merged.Runs = append(merged.Runs, chunk.Runs...)
		merged.Findings = append(merged.Findings, chunk.Findings...)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return nil, s.merge(tx, batch.ProjectID, batch.ConnectionID, merged)
}

func (s *Service) merge(tx *gorm.DB, projectID, connectionID uuid.UUID, batch spec.PostureBatch) error {
	now := s.now()
	if batch.Retired {
		return retireConnection(tx, projectID, connectionID, now)
	}
	scanned := batch.ScannedAt.UTC()
	if scanned.IsZero() || scanned.After(now) {
		scanned = now
	}
	runs := make([]scopeRun, 0, len(batch.Runs))
	for _, run := range batch.Runs {
		runs = append(runs, scopeRun{
			ProjectID: projectID, ConnectionID: connectionID, ConnectionName: batch.ConnectionName,
			Provider: batch.Provider, Account: run.Account, Region: run.Region, Standard: run.Standard,
			Source: run.Source, Result: run.Result, Reason: clipText(run.Reason, maxReasonChars),
			Passed: orEmpty(run.Passed), Failed: orEmpty(run.Failed), ScannedAt: scanned,
			Partial: run.Partial, KnownOnly: run.KnownOnly,
		})
	}

	var existing []Finding
	if err := tx.Where("project_id = ? AND connection_id = ?", projectID, connectionID).
		Find(&existing).
		Error; err != nil {
		return err
	}
	known := newFindingIndex(existing)
	knownOnly := map[string]bool{}
	for _, run := range runs {
		if run.KnownOnly {
			knownOnly[scopeKey(run.Account, run.Region)+"|"+run.Source] = true
		}
	}
	isKnownOnly := func(finding spec.PostureFinding) bool {
		return knownOnly[scopeKey(finding.Account, finding.Region)+"|"+finding.Source]
	}
	// Security Hub can have a finding per standard for one control and resource: it's suppressed
	// when all of them are. The baseline finding the same doesn't change that.
	active := map[string]bool{}
	for _, incoming := range batch.Findings {
		if !incoming.Suppressed && !isKnownOnly(incoming) {
			active[findingKey(incoming.Control, incoming.ResourceKey)] = true
		}
	}
	// seen: the findings this batch has, by ID.
	seen := map[uuid.UUID]bool{}
	merged := map[string]bool{}
	var events []Event
	var created, updated []*Finding
	var suppress, unsuppress []uuid.UUID
	for _, incoming := range batch.Findings {
		key := findingKey(incoming.Control, incoming.ResourceKey)
		if merged[key] {
			continue
		}
		suppressed := incoming.Suppressed && !active[key]
		finding := known.find(incoming.Control, incoming.ResourceKey)
		if finding != nil && seen[finding.ID] {
			continue
		}
		// Security Hub's own findings are its to close, e.g. when the control is turned off there.
		if isKnownOnly(incoming) &&
			(finding == nil || finding.Status != StatusOpen || finding.Source != incoming.Source) {
			continue
		}
		merged[key] = true
		if finding == nil {
			finding = &Finding{ID: uuid.New(), ProjectID: projectID, ConnectionID: connectionID, FirstSeen: scanned,
				Status: StatusOpen}
			fill(finding, batch, incoming, scanned)
			seen[finding.ID] = true
			created = append(created, finding)
			events = append(events, event(finding, EventOpened, scanned, "", ""))
			if suppressed {
				finding.Suppressed, finding.SuppressReason, finding.SuppressedBy = true, nativeSuppressReason,
					suppressedByNative
				events = append(
					events,
					event(finding, EventSuppressed, scanned, suppressedByNative, nativeSuppressReason),
				)
			}
			continue
		}
		seen[finding.ID] = true
		reopened := finding.Status == StatusResolved
		resource := finding.ResourceKey
		fill(finding, batch, incoming, scanned)
		finding.ResourceKey = resource
		if reopened {
			finding.Status, finding.ResolvedAt = StatusOpen, nil
			events = append(events, event(finding, EventReopened, scanned, "", ""))
		}
		updated = append(updated, finding)
		switch {
		case suppressed && !finding.Suppressed:
			suppress = append(suppress, finding.ID)
			events = append(events, event(finding, EventSuppressed, scanned, suppressedByNative, nativeSuppressReason))
		case !suppressed && finding.Suppressed && finding.SuppressedBy == suppressedByNative:
			unsuppress = append(unsuppress, finding.ID)
			events = append(events, event(finding, EventUnsuppressed, scanned, suppressedByNative,
				"No longer suppressed in Security Hub"))
		}
	}
	if err := saveRuns(tx, runs, existing, seen); err != nil {
		return err
	}
	// A few statements per batch, not one per finding: a scan of a large account carries
	// thousands of findings.
	if len(created) > 0 {
		if err := tx.CreateInBatches(created, 500).Error; err != nil {
			return err
		}
	}
	if len(updated) > 0 {
		if err := tx.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "id"}},
			DoUpdates: clause.AssignmentColumns(mergedColumns),
		}).CreateInBatches(updated, 500).Error; err != nil {
			return err
		}
	}

	if err := nativeSuppression(tx, suppress, unsuppress); err != nil {
		return err
	}

	resolvers := okRuns(runs)
	outside, err := outsideConnection(tx, projectID, connectionID, runs, existing, seen)
	if err != nil {
		return err
	}
	var resolved []uuid.UUID
	for i := range existing {
		finding := &existing[i]
		if finding.Status != StatusOpen || seen[finding.ID] {
			continue
		}
		note := ""
		if !spec.StillCovered(batch.Accounts, finding.Account, finding.Region) {
			note = goneScopeNote
		} else if outside[finding.ID] {
			note = "This connection doesn't read that account and region: Security Hub returned it as an " +
				"administrator account or aggregation region"
		} else if !resolves(resolvers, finding) {
			continue
		}
		resolved = append(resolved, finding.ID)
		events = append(events, event(finding, EventResolved, scanned, "", note))
	}
	if err := resolveFindings(tx, resolved, events, scanned); err != nil {
		return err
	}
	if err := dropGoneRuns(tx, projectID, connectionID, batch.Accounts, scanned); err != nil {
		return err
	}
	return snapshotScores(tx, projectID, connectionID, scanned)
}

// saveRuns replaces the scopes' runs. A known-only run is kept while it has findings open in its
// scope, with only their controls as failed: the score counts what is shown.
func saveRuns(tx *gorm.DB, runs []scopeRun, existing []Finding, seen map[uuid.UUID]bool) error {
	saved := make([]scopeRun, 0, len(runs))
	for _, run := range runs {
		if run.KnownOnly {
			open := false
			failed := map[string]bool{}
			for i := range existing {
				finding := &existing[i]
				if finding.Status != StatusOpen || finding.Source != run.Source || finding.Account != run.Account ||
					finding.Region != run.Region {
					continue
				}
				open = true
				for _, ref := range finding.Standards {
					if seen[finding.ID] && ref.Standard == run.Standard {
						failed[ref.Control] = true
					}
				}
			}
			if !open {
				continue
			}
			run.Failed = slices.DeleteFunc(
				slices.Clone(run.Failed),
				func(control string) bool { return !failed[control] },
			)
		}
		saved = append(saved, run)
	}
	if len(saved) == 0 {
		return nil
	}
	if err := tx.Clauses(clause.OnConflict{UpdateAll: true}).CreateInBatches(saved, 500).Error; err != nil {
		return err
	}
	// The baseline's runs from before the native service was on: nothing updates them any more, and
	// they would go on counting in the score. Its account-wide ones end with any region's.
	first := saved[0]
	return tx.Exec(`DELETE FROM posture_scope_runs old USING posture_scope_runs native
		WHERE old.project_id = ? AND old.connection_id = ? AND old.source = 'baseline' AND old.scanned_at < ?
			AND (old.region = native.region OR old.provider = 'aws' AND old.region = ?)
			AND native.project_id = old.project_id AND native.connection_id = old.connection_id
			AND native.account = old.account AND native.source = 'native' AND native.result = 'ok'
			AND native.scanned_at = ?`,
		first.ProjectID, first.ConnectionID, first.ScannedAt.Add(-staleAfter), spec.GlobalRegion, first.ScannedAt).Error
}

// nativeSuppression follows suppressions made and lifted in Security Hub, and never a user's.
func nativeSuppression(tx *gorm.DB, suppress, unsuppress []uuid.UUID) error {
	for chunk := range slices.Chunk(suppress, 1000) {
		if err := tx.Model(&Finding{}).Where("id IN ? AND NOT suppressed", chunk).Updates(map[string]any{
			"suppressed": true, "suppress_reason": nativeSuppressReason, "suppressed_until": nil,
			"suppressed_by": suppressedByNative,
		}).Error; err != nil {
			return err
		}
	}
	for chunk := range slices.Chunk(unsuppress, 1000) {
		if err := tx.Model(&Finding{}).Where("id IN ? AND suppressed_by = ?", chunk, suppressedByNative).
			Updates(map[string]any{"suppressed": false, "suppress_reason": "", "suppressed_until": nil,
				"suppressed_by": ""}).Error; err != nil {
			return err
		}
	}
	return nil
}

// outsideConnection are open native findings of accounts and regions the connection has never read.
// Probes before v1.3.11 sent the member accounts' findings of a Security Hub administrator account,
// and no run would ever resolve them.
func outsideConnection(
	tx *gorm.DB, projectID, connectionID uuid.UUID, runs []scopeRun, existing []Finding, seen map[uuid.UUID]bool,
) (map[uuid.UUID]bool, error) {
	outside := map[uuid.UUID]bool{}
	read := map[string]bool{}
	native := false
	for _, run := range runs {
		read[scopeKey(run.Account, run.Region)] = true
		native = native || run.Source == spec.PostureSourceNative && run.Result == spec.PostureRunOK
	}
	if !native {
		return outside, nil
	}
	for i := range existing {
		finding := &existing[i]
		if finding.Status == StatusOpen && finding.Source == spec.PostureSourceNative && !seen[finding.ID] &&
			!read[scopeKey(finding.Account, finding.Region)] {
			outside[finding.ID] = true
		}
	}
	if len(outside) == 0 {
		return outside, nil
	}
	var scopes []struct{ Account, Region string }
	if err := tx.Raw(`SELECT DISTINCT account, region FROM posture_scope_runs
		WHERE project_id = ? AND connection_id = ?`, projectID, connectionID).Scan(&scopes).Error; err != nil {
		return nil, err
	}
	for _, scope := range scopes {
		read[scopeKey(scope.Account, scope.Region)] = true
	}
	for i := range existing {
		if read[scopeKey(existing[i].Account, existing[i].Region)] {
			delete(outside, existing[i].ID)
		}
	}
	return outside, nil
}

// okRuns indexes the batch's ok runs by scope (account, region).
func okRuns(runs []scopeRun) map[string][]scopeRun {
	byScope := map[string][]scopeRun{}
	for _, run := range runs {
		if run.Result == spec.PostureRunOK {
			key := scopeKey(run.Account, run.Region)
			byScope[key] = append(byScope[key], run)
		}
	}
	return byScope
}

// resolves: a finding missing from a batch resolves only when an ok run read its scope again,
// from its own source (it's gone there) or from one that evaluated its control. A source that
// doesn't evaluate the control, or didn't on every resource, or a scope that wasn't read, leaves it
// open: unknown isn't a pass.
func resolves(byScope map[string][]scopeRun, finding *Finding) bool {
	for _, run := range byScope[scopeKey(finding.Account, finding.Region)] {
		if slices.Contains(run.Partial, finding.Control) {
			continue
		}
		if run.Source == finding.Source {
			return true
		}
		for _, ref := range finding.Standards {
			if ref.Standard == run.Standard &&
				(slices.Contains(run.Passed, ref.Control) || slices.Contains(run.Failed, ref.Control)) {
				return true
			}
		}
	}
	return false
}

// snapshotScores records each standard's score for the connection today, for Trends.
func snapshotScores(tx *gorm.DB, projectID, connectionID uuid.UUID, at time.Time) error {
	scores, err := standardScores(tx, []uuid.UUID{projectID}, &connectionID, at)
	if err != nil {
		return err
	}
	day := at.UTC().Format("2006-01-02")
	for _, score := range scores {
		err := tx.Exec(`INSERT INTO posture_scores_daily (project_id, connection_id, standard, day, passed, failed,
				passed_controls, failed_controls)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT (project_id, connection_id, standard, day)
			DO UPDATE SET passed = EXCLUDED.passed, failed = EXCLUDED.failed,
				passed_controls = EXCLUDED.passed_controls, failed_controls = EXCLUDED.failed_controls`,
			projectID, connectionID, score.Standard, day, score.Passed, score.Failed, orEmpty(score.passedControls),
			orEmpty(score.failedControls)).Error
		if err != nil {
			return err
		}
	}
	return nil
}

func fill(finding *Finding, batch spec.PostureBatch, incoming spec.PostureFinding, seen time.Time) {
	finding.ConnectionName, finding.Provider = batch.ConnectionName, batch.Provider
	finding.Account, finding.Region, finding.Source = incoming.Account, incoming.Region, incoming.Source
	finding.Control, finding.CheckID = incoming.Control, incoming.Check
	finding.Title = clipText(incoming.Title, maxTextChars)
	finding.Severity = incoming.Severity
	if _, ok := severityRank[finding.Severity]; !ok {
		finding.Severity = spec.SeverityMedium
	}
	finding.ResourceKey, finding.ResourceType = incoming.ResourceKey, clipText(incoming.ResourceType, 200)
	finding.Standards = incoming.Standards
	if finding.Standards == nil {
		finding.Standards = standardRefs{}
	}
	finding.Evidence = boundedEvidence(incoming.Evidence)
	finding.RemediationURL = clipText(incoming.RemediationURL, maxTextChars)
	finding.LastSeen = seen
}

func event(finding *Finding, kind string, at time.Time, by, note string) Event {
	return Event{FindingID: finding.ID, ProjectID: finding.ProjectID, Kind: kind, Severity: finding.Severity, At: at,
		ByUser: by, Note: note}
}

func validateBatch(batch spec.PostureBatch) error {
	if batch.BatchID == "" || len(batch.BatchID) > 64 {
		return errors.New("no batch ID")
	}
	if batch.Total < 1 || batch.Total > maxBatchChunks || batch.Seq < 1 || batch.Seq > batch.Total {
		return errors.New("bad chunk numbering")
	}
	if _, err := uuid.Parse(batch.ConnectionID); err != nil {
		return errors.New("the connection ID isn't a UUID")
	}
	if batch.Provider != spec.ProviderAWS && batch.Provider != spec.ProviderAzure {
		return errors.New("provider must be aws or azure")
	}
	findings := len(batch.Findings)
	if batch.Recheck != nil {
		findings += len(batch.Recheck.Findings)
	}
	if findings > maxChunkFindings {
		return fmt.Errorf("a chunk has at most %d findings", maxChunkFindings)
	}
	sources := []string{spec.PostureSourceNative, spec.PostureSourceBaseline}
	results := []string{spec.PostureRunOK, spec.PostureRunNotEnabled, spec.PostureRunNeedsPermission,
		spec.PostureRunError}
	for _, run := range batch.FromWire().Runs {
		if run.Account == "" || run.Region == "" || run.Standard == "" || !slices.Contains(sources, run.Source) ||
			!slices.Contains(results, run.Result) {
			return fmt.Errorf("a run needs an account, region, standard, source and result (%+v)", run)
		}
	}
	return nil
}

func validateFinding(finding spec.PostureFinding) error {
	if finding.Control == "" || finding.ResourceKey == "" || finding.Account == "" || finding.Region == "" ||
		finding.Source != spec.PostureSourceNative && finding.Source != spec.PostureSourceBaseline {
		return errors.New("a finding needs a control, resource, account, region and source")
	}
	if len(finding.Control) > 200 || len(finding.ResourceKey) > 2048 {
		return errors.New("a finding's control or resource is too long")
	}
	return nil
}

// mergedColumns are what a batch sets on a finding it carries again; suppression is the
// user's and stays.
var mergedColumns = []string{
	"connection_name", "provider", "account", "region", "source", "control", "check_id", "title", "severity",
	"resource_key", "resource_type", "standards", "evidence", "remediation_url", "status", "last_seen",
	"resolved_at",
}

func findingKey(control, resource string) string { return control + "\x00" + resource }

func scopeKey(account, region string) string { return account + "|" + region }

// findingIndex finds a connection's finding by control and resource. Security Hub and the baseline
// name the account itself differently, so an account-wide finding keeps its row, with its history
// and suppression, when its source changes.
type findingIndex struct {
	exact   map[string]*Finding
	account map[string]*Finding
}

func newFindingIndex(existing []Finding) findingIndex {
	index := findingIndex{exact: make(map[string]*Finding, len(existing)), account: map[string]*Finding{}}
	for i := range existing {
		finding := &existing[i]
		index.exact[findingKey(finding.Control, finding.ResourceKey)] = finding
		if account := accountOfResource(finding.Control, finding.ResourceKey); account != "" &&
			finding.Status == StatusOpen {
			index.account[findingKey(finding.Control, account)] = finding
		}
	}
	return index
}

func (x findingIndex) find(control, resource string) *Finding {
	finding := x.exact[findingKey(control, resource)]
	if finding != nil && finding.Status == StatusOpen {
		return finding
	}
	if account := accountOfResource(control, resource); account != "" {
		if open := x.account[findingKey(control, account)]; open != nil {
			return open
		}
	}
	return finding
}

// accountOfResource is the AWS account an account-wide control's resource stands for, or "".
func accountOfResource(control, resource string) string {
	if !strings.HasPrefix(control, "IAM.") && control != "CloudTrail.1" {
		return ""
	}
	if account, ok := strings.CutPrefix(resource, "AWS::::Account:"); ok {
		return account
	}
	for prefix, suffix := range map[string]string{"arn:aws:iam::": ":root", "arn:aws:cloudtrail::": ":trails"} {
		if account, ok := strings.CutPrefix(resource, prefix); ok && strings.HasSuffix(account, suffix) {
			return strings.TrimSuffix(account, suffix)
		}
	}
	return ""
}

func boundedEvidence(evidence map[string]string) stringMap {
	out := stringMap{}
	for key, value := range evidence {
		if len(out) >= maxEvidence {
			break
		}
		out[clipText(key, 100)] = clipText(value, maxReasonChars)
	}
	return out
}

func clipText(text string, limit int) string {
	return cloudstaging.Cut(strings.TrimSpace(text), limit)
}

func orEmpty(values []string) stringSlice {
	if values == nil {
		return stringSlice{}
	}
	return values
}
