package logs_queryjobs

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"time"

	"obzly/internal/authz"
	"obzly/internal/config"
	logs_core "obzly/internal/features/logs/core"
	logs_querying "obzly/internal/features/logs/querying"
	users_models "obzly/internal/features/users/models"
	"obzly/internal/query"
	"obzly/internal/storage/segments"
	"obzly/internal/util/querylimit"

	"github.com/google/uuid"
)

// QueryJobService starts, runs and answers query jobs. A job runs on the
// replica that started it, outside any request; its state is in Valkey and
// its rows in resultStore, so any replica can answer for it.
type QueryJobService struct {
	store        *jobStore
	results      *resultStore
	queryService *logs_querying.LogQueryService
	logger       *slog.Logger

	mu      sync.Mutex
	slots   chan struct{}
	running map[string]context.CancelFunc
	// finished signals the end of each job running here, so a wait for it
	// returns at once instead of at its next poll of Valkey.
	finished map[string]chan struct{}
	// uploading holds the results this replica is uploading (uploadLater).
	uploading map[string]chan struct{}
	wg        sync.WaitGroup
	stopping  bool
	replica   string
	limits    jobLimits
	// kinds are the document kinds (kinds.go).
	kinds map[string]documentKind
}

// jobLimits are the per-user and disk budgets (config QUERY_JOB*).
type jobLimits struct {
	// perUser caps a user's queued plus running jobs, over all replicas.
	perUser int
	// resultBytes caps one job's kept rows; userBytes a user's kept results
	// (all replicas); totalBytes every result on this replica's disk.
	resultBytes int64
	userBytes   int64
	totalBytes  int64
	// orphanAfter stops a job nobody read within this long of its start.
	orphanAfter time.Duration
}

var (
	ErrNotFound       = errors.New("query not found or expired")
	ErrForbidden      = errors.New("insufficient permissions to query project logs")
	ErrStopping       = errors.New("this server is restarting; start the query again")
	ErrNotDone        = errors.New("the query hasn't finished; check its status first")
	ErrInvalidRequest = errors.New("invalid query job request")
	ErrTooManyJobs    = errors.New("you already have the most queries queued or running at once; wait for " +
		"one to finish or cancel one")
	ErrUserQuota = errors.New("your kept query results are at their size limit; cancel results you no " +
		"longer need or wait for them to expire")
	ErrDiskQuota = errors.New("this server's kept query results are at their size limit; try again later")
	// ErrNotRows: SQL was asked of a document result.
	ErrNotRows = errors.New("this query's result is a document, not rows: read it with its status")
)

// Start records a job, runs it in the background and waits up to
// request.WaitSeconds for it to finish. The same request while the user's
// job for it is queued or running (or kept, see ReuseSeconds) returns that
// job instead of starting another.
func (s *QueryJobService) Start(
	ctx context.Context,
	projectID uuid.UUID,
	request *StartJobRequestDTO,
	user *users_models.User,
) (*JobDTO, error) {
	if err := s.validate(request); err != nil {
		return nil, err
	}
	if err := s.checkAccess(ctx, projectID, user); err != nil {
		return nil, err
	}

	s.mu.Lock()
	stopping := s.stopping
	s.mu.Unlock()
	if stopping {
		return nil, ErrStopping
	}

	id, err := newJobID()
	if err != nil {
		return nil, err
	}
	dedup := dedupHash(user.ID, projectID, request)
	dedupTTL := s.jobTimeout() + s.results.ttl
	existing, err := s.claim(ctx, dedup, id, user, projectID, request.ReuseSeconds, dedupTTL)
	if err != nil {
		return nil, fmt.Errorf("failed to record the query: %w", err)
	}
	if existing != nil {
		answer, err := s.answer(ctx, existing.ID, user, request.WaitSeconds, 0, request.Limit)
		if err != nil {
			return nil, err
		}
		answer.Reused = true
		s.delivered(ctx, existing)
		return answer, nil
	}
	unclaim := func() {
		_, _ = s.store.swapDedup(context.WithoutCancel(ctx), dedup, id, "", dedupTTL)
	}

	if err := s.checkQuotas(ctx, user); err != nil {
		unclaim()
		return nil, err
	}
	admitted, err := s.store.admit(ctx, user.ID, id, s.limits.perUser)
	if err != nil {
		unclaim()
		return nil, fmt.Errorf("failed to record the query: %w", err)
	}
	if !admitted {
		unclaim()
		return nil, ErrTooManyJobs
	}
	now := time.Now().UTC()
	job := &Job{
		ID: id, Kind: request.Kind, ProjectID: projectID, UserID: user.ID,
		Status: StatusQueued, Phase: PhaseWaiting, Replica: s.replica,
		HeartbeatAt: now, CreatedAt: now, ExpiresAt: now.Add(s.jobTimeout() + s.results.ttl), Dedup: dedup,
	}
	if err := s.store.save(ctx, job); err != nil {
		s.store.markStopped(context.WithoutCancel(ctx), user.ID, id)
		unclaim()
		return nil, fmt.Errorf("failed to record the query: %w", err)
	}

	runCtx, cancel := context.WithTimeout(context.Background(), s.jobTimeout()+queueWait)
	s.mu.Lock()
	s.running[id] = cancel
	if s.finished == nil {
		s.finished = map[string]chan struct{}{}
	}
	s.finished[id] = make(chan struct{})
	s.wg.Add(1)
	s.mu.Unlock()
	go s.run(runCtx, cancel, job, request, user)

	answer, err := s.answer(ctx, job.ID, user, request.WaitSeconds, 0, request.Limit)
	if err == nil {
		s.delivered(ctx, job)
	}
	return answer, err
}

// Get answers for a job: its state after waiting up to waitSeconds for it to
// finish, and rows [offset, offset+limit) once it is done.
func (s *QueryJobService) Get(
	ctx context.Context,
	projectID uuid.UUID,
	id string,
	user *users_models.User,
	waitSeconds, offset, limit int,
) (*JobDTO, error) {
	if err := s.checkAccess(ctx, projectID, user); err != nil {
		return nil, err
	}
	job, err := s.owned(ctx, projectID, id, user)
	if err != nil {
		return nil, err
	}
	// Someone is reading it, so it is not an orphan.
	s.store.markSeen(ctx, job.ID, time.Until(job.ExpiresAt))
	return s.answer(ctx, job.ID, user, waitSeconds, offset, limit)
}

// QueryResult runs a SELECT over a finished job's rows (table "result").
func (s *QueryJobService) QueryResult(
	ctx context.Context,
	projectID uuid.UUID,
	id string,
	statement string,
	user *users_models.User,
) (*logs_core.SQLQueryResponseDTO, error) {
	if err := s.checkAccess(ctx, projectID, user); err != nil {
		return nil, err
	}
	job, err := s.owned(ctx, projectID, id, user)
	if err != nil {
		return nil, err
	}
	if s.isDocument(job.Kind) {
		return nil, ErrNotRows
	}
	if job.Status != StatusDone {
		return nil, ErrNotDone
	}
	started := time.Now()
	page, truncated, err := s.results.query(ctx, job, statement)
	if err != nil {
		return nil, err
	}
	return &logs_core.SQLQueryResponseDTO{
		Columns: page.Columns, Rows: page.Rows, RowCount: len(page.Rows), Truncated: truncated,
		ExecutedInMs: time.Since(started).String(),
	}, nil
}

// Cancel stops a job (on whichever replica runs it) and deletes its rows.
func (s *QueryJobService) Cancel(ctx context.Context, projectID uuid.UUID, id string, user *users_models.User) error {
	if err := s.checkAccess(ctx, projectID, user); err != nil {
		return err
	}
	job, err := s.owned(ctx, projectID, id, user)
	if err != nil {
		return err
	}
	if !job.Terminal() {
		if err := s.store.requestCancel(ctx, id, time.Until(job.ExpiresAt)); err != nil {
			return fmt.Errorf("failed to cancel the query: %w", err)
		}
		s.mu.Lock()
		if cancel, ok := s.running[id]; ok {
			cancel()
		}
		s.mu.Unlock()
		return nil
	}
	if job.Status == StatusDone {
		// An upload still running here would put the object back.
		s.mu.Lock()
		uploading := s.uploading[id]
		s.mu.Unlock()
		if uploading != nil {
			select {
			case <-uploading:
			case <-ctx.Done():
			}
		}
		s.results.remove(ctx, job.ProjectID, job.ID, s.isDocument(job.Kind))
		s.store.removeResult(ctx, job.UserID, job.ID, job.ResultBytes)
	}
	finished := time.Now().UTC()
	job.Status, job.FinishedAt = StatusCancelled, &finished
	return s.store.save(ctx, job)
}

// StopAccepting refuses new jobs; running ones go on (a restart's grace).
func (s *QueryJobService) StopAccepting() {
	s.mu.Lock()
	s.stopping = true
	s.mu.Unlock()
}

// Shutdown waits for running jobs until ctx ends, then stops the rest, which
// report that a restart interrupted them.
func (s *QueryJobService) Shutdown(ctx context.Context) {
	s.StopAccepting()
	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return
	case <-ctx.Done():
	}
	s.mu.Lock()
	for _, cancel := range s.running {
		cancel()
	}
	s.mu.Unlock()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
	}
}

// ExpireResults deletes stored results past their TTL: this replica's local
// copies, and the shared objects when shared (one replica at a time).
func (s *QueryJobService) ExpireResults(ctx context.Context, shared bool) error {
	return s.results.expire(ctx, shared)
}

func (s *QueryJobService) answer(
	ctx context.Context,
	id string,
	user *users_models.User,
	waitSeconds, offset, limit int,
) (*JobDTO, error) {
	wait := time.Duration(waitSeconds) * time.Second
	if wait > MaxWait {
		wait = MaxWait
	}
	deadline := time.Now().Add(wait)
	s.mu.Lock()
	finished := s.finished[id]
	s.mu.Unlock()
	for {
		job, err := s.store.load(ctx, id)
		if errors.Is(err, errJobNotFound) {
			return nil, ErrNotFound
		}
		if err != nil {
			return nil, err
		}
		if job.UserID != user.ID {
			return nil, ErrNotFound
		}
		s.reportIfStale(ctx, job)
		if job.Terminal() || !time.Now().Before(deadline) {
			return s.toAnswer(ctx, job, offset, limit)
		}
		// A job running here signals its end; another replica's is polled.
		pause := time.Until(deadline)
		if finished == nil {
			pause = min(pause, 500*time.Millisecond)
		}
		select {
		case <-ctx.Done():
			return s.toAnswer(ctx, job, offset, limit)
		case <-finished:
			finished = nil
		case <-time.After(pause):
		}
	}
}

func (s *QueryJobService) toAnswer(ctx context.Context, job *Job, offset, limit int) (*JobDTO, error) {
	answer := toDTO(job)
	if !job.Terminal() {
		answer.RetryAfterSeconds = retryAfter(time.Since(job.CreatedAt))
		return answer, nil
	}
	if job.Status == StatusDone && s.isDocument(job.Kind) {
		document, err := s.results.document(ctx, job)
		if err != nil {
			return nil, err
		}
		answer.Result = document
		return answer, nil
	}
	if job.Status != StatusDone || limit <= 0 {
		return answer, nil
	}
	if limit > MaxPageRows {
		limit = MaxPageRows
	}
	if offset < 0 {
		offset = 0
	}
	page, err := s.results.page(ctx, job, offset, limit)
	if err != nil {
		return nil, err
	}
	answer.Page = page
	return answer, nil
}

// reportIfStale fails a job whose replica stopped sending heartbeats.
func (s *QueryJobService) reportIfStale(ctx context.Context, job *Job) {
	if job.Terminal() || time.Since(job.HeartbeatAt) < staleAfter {
		return
	}
	finished := time.Now().UTC()
	job.Status, job.FinishedAt, job.ErrorStatus = StatusFailed, &finished, 503
	job.Error = "the server running this query stopped; run it again"
	_ = s.store.save(ctx, job)
}

func (s *QueryJobService) owned(
	ctx context.Context,
	projectID uuid.UUID,
	id string,
	user *users_models.User,
) (*Job, error) {
	job, err := s.store.load(ctx, id)
	if errors.Is(err, errJobNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	// Someone else's job, or another project's: as if it didn't exist.
	if job.UserID != user.ID || job.ProjectID != projectID {
		return nil, ErrNotFound
	}
	return job, nil
}

func (s *QueryJobService) checkAccess(ctx context.Context, projectID uuid.UUID, user *users_models.User) error {
	decision, err := authz.Authorize(ctx, user, authz.ProjectRead, authz.Project(projectID))
	if err != nil {
		return fmt.Errorf("failed to verify project access: %w", err)
	}
	if !decision.Allowed {
		return ErrForbidden
	}
	return nil
}

func (s *QueryJobService) validate(request *StartJobRequestDTO) error {
	switch request.Kind {
	case KindSearch:
		if request.Search == nil {
			return fmt.Errorf("%w: search is required for a search", ErrInvalidRequest)
		}
	case KindSQL:
		if request.SQL == nil {
			return fmt.Errorf("%w: sql is required for a SQL query", ErrInvalidRequest)
		}
	default:
		kind, ok := s.kinds[request.Kind]
		if !ok {
			return fmt.Errorf("%w: unknown query job kind %q", ErrInvalidRequest, request.Kind)
		}
		if err := kind.check(request.Request); err != nil {
			return err
		}
	}
	if request.MaxRows < 0 || request.MaxRows > MaxRows {
		return fmt.Errorf("%w: maxRows must be from 1 to %d", ErrInvalidRequest, MaxRows)
	}
	if len(request.DedupKey) > maxDedupKey || request.ReuseSeconds < 0 {
		return fmt.Errorf("%w: dedupKey is at most %d characters, reuseSeconds not negative", ErrInvalidRequest,
			maxDedupKey)
	}
	return nil
}

// claim makes id the job of the dedup key, or returns the user's job that
// already answers the same request.
func (s *QueryJobService) claim(
	ctx context.Context,
	dedup, id string,
	user *users_models.User,
	projectID uuid.UUID,
	reuseSeconds int,
	ttl time.Duration,
) (*Job, error) {
	for range 3 {
		held, err := s.store.claimDedup(ctx, dedup, id, ttl)
		if err != nil || held == "" {
			return nil, err
		}
		if job := s.loadClaimed(ctx, held); job != nil && s.reusable(ctx, job, user, projectID, reuseSeconds) {
			return job, nil
		}
		swapped, err := s.store.swapDedup(ctx, dedup, held, id, ttl)
		if err != nil || swapped {
			return nil, err
		}
	}
	// Other starts keep changing the key: run this one without it.
	return nil, nil
}

// loadClaimed loads a dedup key's job, waiting briefly for a start that
// claimed the key to save it.
func (s *QueryJobService) loadClaimed(ctx context.Context, id string) *Job {
	deadline := time.Now().Add(2 * time.Second)
	for {
		job, err := s.store.load(ctx, id)
		if err == nil {
			return job
		}
		if !errors.Is(err, errJobNotFound) || !time.Now().Before(deadline) {
			return nil
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// reusable: the job answers the same request for the same user now - it is
// queued or running, or done within reuseSeconds with its result still kept.
func (s *QueryJobService) reusable(
	ctx context.Context, job *Job, user *users_models.User, projectID uuid.UUID, reuseSeconds int,
) bool {
	if job.UserID != user.ID || job.ProjectID != projectID || s.store.cancelRequested(ctx, job.ID) {
		return false
	}
	s.reportIfStale(ctx, job)
	switch job.Status {
	case StatusQueued, StatusRunning:
		return true
	case StatusDone:
		if job.FinishedAt == nil || reuseSeconds <= 0 {
			return false
		}
		age := time.Since(*job.FinishedAt)
		// A minute's margin, so the result isn't expired by the next read.
		return age <= time.Duration(reuseSeconds)*time.Second && age < s.results.ttl-time.Minute
	default:
		return false
	}
}

// delivered records that a start's answer is about to reach its caller: a
// caller gone during the wait never got the job's id.
func (s *QueryJobService) delivered(ctx context.Context, job *Job) {
	if ctx.Err() == nil {
		s.store.markSeen(ctx, job.ID, time.Until(job.ExpiresAt))
	}
}

func (s *QueryJobService) isDocument(kind string) bool {
	_, ok := s.kinds[kind]
	return ok
}

// checkQuotas refuses a start while the user's kept results, or this
// replica's, are at their size limit.
func (s *QueryJobService) checkQuotas(ctx context.Context, user *users_models.User) error {
	if s.limits.totalBytes > 0 && s.results.diskUsage() >= s.limits.totalBytes {
		return ErrDiskQuota
	}
	if s.limits.userBytes <= 0 {
		return nil
	}
	stored, err := s.store.storedBytes(ctx, user.ID)
	if err != nil {
		return fmt.Errorf("failed to read your kept query results: %w", err)
	}
	if stored >= s.limits.userBytes {
		return ErrUserQuota
	}
	return nil
}

func (s *QueryJobService) jobTimeout() time.Duration {
	return time.Duration(config.GetEnv().QueryJobTimeoutSeconds) * time.Second
}

// run takes a slot, runs the job and records how it ended.
func (s *QueryJobService) run(
	ctx context.Context,
	cancel context.CancelFunc,
	job *Job,
	request *StartJobRequestDTO,
	user *users_models.User,
) {
	defer s.wg.Done()
	defer func() {
		s.mu.Lock()
		delete(s.running, job.ID)
		if finished, ok := s.finished[job.ID]; ok {
			close(finished)
			delete(s.finished, job.ID)
		}
		s.mu.Unlock()
		cancel()
		s.store.markStopped(context.Background(), job.UserID, job.ID)
	}()
	// A job must never stay "running" because of a bug in it.
	defer func() {
		if recovered := recover(); recovered != nil {
			s.logger.Error("query job panicked", "job", job.ID, "panic", recovered)
			s.finishFailed(job, fmt.Errorf("internal error"), 500)
		}
	}()

	state := &runState{}
	release, err := s.acquire(ctx, job, state)
	if err != nil {
		s.finish(job, state, err, false)
		return
	}
	defer release()

	runCtx, stopRun := context.WithTimeout(query.WithFragmentsUntilDeadline(ctx), s.jobTimeout())
	defer stopRun()
	// Beats until the run is over, saving included: the save outlives runCtx.
	stopHeartbeat := s.heartbeat(stopRun, job, state)
	defer stopHeartbeat()

	switch job.Kind {
	case KindSearch:
		err = s.runSearch(runCtx, job, request, user)
	case KindSQL:
		err = s.runSQL(runCtx, job, request, user)
	default:
		err = s.runDocument(runCtx, job, request, user)
	}
	stopHeartbeat()
	if err != nil {
		s.logger.Warn("Query job failed", "job", job.ID, "kind", job.Kind, "project", job.ProjectID, "error", err)
	}
	s.finish(job, state, err, errors.Is(runCtx.Err(), context.DeadlineExceeded))
}

// acquire waits (as queued) for a slot on this replica; the user's limit
// was applied when the job was admitted.
func (s *QueryJobService) acquire(ctx context.Context, job *Job, state *runState) (func(), error) {
	deadline := time.Now().Add(queueWait)
	lastBeat := time.Now()
	for {
		select {
		case s.slots <- struct{}{}:
			return func() { <-s.slots }, nil
		default:
		}
		if !time.Now().Before(deadline) {
			return nil, errBusy
		}
		// A waiting job beats like a running one, not on every retry.
		if time.Since(lastBeat) >= heartbeatEvery {
			lastBeat = time.Now()
			if s.store.cancelRequested(ctx, job.ID) || s.abandoned(job, state) {
				return nil, context.Canceled
			}
			_ = s.store.touchActive(ctx, job.UserID, job.ID)
			s.progress(job, func(*Job) {})
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

var errBusy = errors.New("too many queries are running; try again in a minute")

// errDocumentTooLarge: a document kind's answer passed maxDocumentBytes.
var errDocumentTooLarge = errors.New("the result is too large to keep; narrow the time range or add filters")

// abandoned reports (once) a job nobody has read within orphanAfter of its
// start: its starter gave up during the first wait, so nobody has its id.
func (s *QueryJobService) abandoned(job *Job, state *runState) bool {
	s.mu.Lock()
	settled := state.seen || state.orphaned
	s.mu.Unlock()
	if settled || s.limits.orphanAfter <= 0 || time.Since(job.CreatedAt) < max(s.limits.orphanAfter, minOrphanAfter) {
		return false
	}
	seen := s.store.wasSeen(context.Background(), job.ID)
	s.mu.Lock()
	defer s.mu.Unlock()
	state.seen, state.orphaned = seen, !seen
	if !seen {
		s.logger.Info("Query job stopped: nobody read it after its start", "job", job.ID, "kind", job.Kind)
	}
	return !seen
}

// heartbeat keeps the job's state fresh, and stops the run (stop) when its
// owner cancels or nobody reads it, until the returned func is called.
func (s *QueryJobService) heartbeat(stop context.CancelFunc, job *Job, state *runState) func() {
	done := make(chan struct{})
	var once sync.Once
	go func() {
		ticker := time.NewTicker(heartbeatEvery)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				if s.store.cancelRequested(context.Background(), job.ID) || s.abandoned(job, state) {
					stop()
				}
				_ = s.store.touchActive(context.Background(), job.UserID, job.ID)
				s.progress(job, func(*Job) {})
			}
		}
	}()
	return func() { once.Do(func() { close(done) }) }
}

// progress updates the job and saves it with a fresh heartbeat.
func (s *QueryJobService) progress(job *Job, update func(*Job)) {
	s.mu.Lock()
	update(job)
	job.HeartbeatAt = time.Now().UTC()
	snapshot := *job
	s.mu.Unlock()
	_ = s.store.save(context.Background(), &snapshot)
}

func (s *QueryJobService) runSearch(
	ctx context.Context,
	job *Job,
	request *StartJobRequestDTO,
	user *users_models.User,
) error {
	maxRows := request.MaxRows
	if maxRows == 0 {
		maxRows = defaultSearchRows
	}
	writer, err := s.results.newWriter(job.ProjectID, job.ID, searchColumns, searchTypes, s.limits.resultBytes)
	if err != nil {
		return err
	}
	s.progress(job, func(j *Job) {
		j.Status, j.Phase, j.Columns, j.ColumnTypes = StatusRunning, PhaseSearching, searchColumns, searchTypes
	})

	search := *request.Search
	noCount := false
	search.TrackTotal = &noCount
	search.Offset = 0
	cursor := search.Cursor
	for writer.rows < maxRows {
		step := search
		step.Cursor = cursor
		step.Limit = min(searchPageRows, maxRows-writer.rows)
		if deadline, ok := ctx.Deadline(); ok {
			// Ends before the job does, so what it found is kept (Partial).
			step.SearchDeadline = max(time.Until(deadline)-searchMargin, time.Second)
		}
		response, err := s.queryService.ExecuteQueryForJob(ctx, job.ProjectID, &step, user)
		if err != nil {
			writer.discard()
			return err
		}
		full := false
		var lastKept *time.Time
		for _, row := range response.Logs {
			fields := any(nil)
			if len(row.Fields) > 0 {
				fields = row.Fields
			}
			err := writer.add([]any{row.Timestamp.UTC().Format(time.RFC3339Nano), row.Level, row.Message,
				fields, row.TraceID, row.SpanID, row.ClientIP, row.ID})
			if errors.Is(err, errResultFull) {
				full = true
				break
			}
			if err != nil {
				writer.discard()
				return err
			}
			kept := row.Timestamp
			lastKept = &kept
		}
		if full {
			// Stopped mid-page, so no cursor continues it: report how far it got.
			rows := writer.rows
			s.progress(job, func(j *Job) {
				j.Rows, j.Truncated = rows, true
				if lastKept != nil {
					j.SearchedThrough = lastKept
				}
			})
			break
		}
		rows := writer.rows
		var searched *time.Time
		if response.Partial && response.SearchedThrough != nil {
			searched = response.SearchedThrough
		} else if n := len(response.Logs); n > 0 {
			last := response.Logs[n-1].Timestamp
			searched = &last
		}
		s.progress(job, func(j *Job) {
			j.Rows = rows
			if searched != nil {
				j.SearchedThrough = searched
			}
		})
		if response.Partial && response.SearchedThrough == nil {
			// Only the newest logs are missing: the older pages still count.
			s.progress(job, func(j *Job) { j.Partial = true })
		} else if response.Partial {
			// The job's own time ran out mid-search: keep what was found.
			s.progress(job, func(j *Job) { j.Truncated = true })
			break
		}
		if response.NextCursor == "" {
			break
		}
		cursor = response.NextCursor
		if writer.rows >= maxRows {
			s.progress(job, func(j *Job) { j.Truncated, j.ContinueCursor = true, cursor })
		}
	}
	return s.save(ctx, job, writer)
}

func (s *QueryJobService) runSQL(
	ctx context.Context,
	job *Job,
	request *StartJobRequestDTO,
	user *users_models.User,
) error {
	maxRows := request.MaxRows
	if maxRows == 0 {
		maxRows = MaxRows
	}
	s.progress(job, func(j *Job) { j.Status, j.Phase = StatusRunning, PhaseLoading })
	statement := *request.SQL
	statement.StatementTimeout = jobSQLStatementTimeout
	statement.MaxRows = maxRows
	statement.MaxBytes = s.limits.resultBytes
	if deadline, ok := ctx.Deadline(); ok {
		statement.TotalTimeout = time.Until(deadline)
	}
	response, err := s.queryService.ExecuteSQLQueryForJob(ctx, job.ProjectID, &statement, user)
	if err != nil {
		return err
	}
	writer, err := s.results.newWriter(job.ProjectID, job.ID, response.Columns, response.ColumnTypes,
		s.limits.resultBytes)
	if err != nil {
		return err
	}
	truncated := response.Truncated
	for _, row := range response.Rows {
		err := writer.add(row)
		if errors.Is(err, errResultFull) {
			truncated = true
			break
		}
		if err != nil {
			writer.discard()
			return err
		}
	}
	s.progress(job, func(j *Job) {
		j.Columns, j.ColumnTypes, j.Rows, j.Truncated = writer.columns, writer.types, writer.rows, truncated
	})
	return s.save(ctx, job, writer)
}

// runDocument runs a document kind's service call and keeps its answer.
func (s *QueryJobService) runDocument(
	ctx context.Context,
	job *Job,
	request *StartJobRequestDTO,
	user *users_models.User,
) error {
	s.progress(job, func(j *Job) { j.Status, j.Phase = StatusRunning, PhaseRunning })
	answer, err := s.kinds[job.Kind].run(logs_querying.ForJob(ctx), job.ProjectID, request.Request, user)
	if err != nil {
		return err
	}
	encoded, err := json.Marshal(answer)
	if err != nil {
		return fmt.Errorf("failed to encode the result: %w", err)
	}
	limit := int64(maxDocumentBytes)
	if s.limits.resultBytes > 0 {
		limit = min(limit, s.limits.resultBytes)
	}
	if int64(len(encoded)) > limit {
		return errDocumentTooLarge
	}
	s.progress(job, func(j *Job) { j.Phase = PhaseSaving })
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
	defer cancel()
	if err := s.results.saveDocument(saveCtx, job.ProjectID, job.ID, encoded); err != nil {
		return err
	}
	size := int64(len(encoded))
	if err := s.store.addResult(saveCtx, job.UserID, job.ID, size, time.Now().UTC().Add(s.results.ttl)); err != nil {
		s.logger.Warn("Failed to count a query result against its user's quota", "job", job.ID, "error", err)
	}
	async := s.results.store != nil
	s.progress(job, func(j *Job) {
		j.ResultKey, j.ResultBytes, j.AsyncUpload = documentKey(j.ProjectID, j.ID), size, async
	})
	s.uploadLater(job, s.results.documentPath(job.ProjectID, job.ID), documentKey(job.ProjectID, job.ID))
	return nil
}

func (s *QueryJobService) save(ctx context.Context, job *Job, writer *resultWriter) error {
	s.progress(job, func(j *Job) { j.Phase = PhaseSaving })
	// Saving gets its own time: a job that used all of its own still keeps
	// the rows it found.
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
	defer cancel()
	if err := s.results.finish(saveCtx, writer, job.ProjectID, job.ID); err != nil {
		return err
	}
	size := s.results.size(job.ProjectID, job.ID)
	if err := s.store.addResult(saveCtx, job.UserID, job.ID, size, time.Now().UTC().Add(s.results.ttl)); err != nil {
		s.logger.Warn("Failed to count a query result against its user's quota", "job", job.ID, "error", err)
	}
	s.results.keepHot(job.ID, writer)
	async := s.results.store != nil
	s.progress(job, func(j *Job) {
		j.ResultKey, j.ResultBytes, j.AsyncUpload = objectKey(j.ProjectID, j.ID), size, async
	})
	s.uploadLater(job, s.results.localPath(job.ProjectID, job.ID), objectKey(job.ProjectID, job.ID))
	return nil
}

// uploadLater copies a kept result to object storage in the background: the
// job is answered from this replica's copy meanwhile, and other replicas
// wait for the upload's state (resultStore.awaitUpload).
func (s *QueryJobService) uploadLater(job *Job, path, key string) {
	if s.results.store == nil {
		return
	}
	id, ttl := job.ID, time.Until(job.ExpiresAt)
	done := make(chan struct{})
	s.mu.Lock()
	if s.uploading == nil {
		s.uploading = map[string]chan struct{}{}
	}
	s.uploading[id] = done
	s.wg.Add(1)
	s.mu.Unlock()
	go func() {
		defer s.wg.Done()
		defer func() {
			s.mu.Lock()
			delete(s.uploading, id)
			s.mu.Unlock()
			close(done)
		}()
		ctx, cancel := context.WithTimeout(context.Background(), uploadTimeout)
		defer cancel()
		state := uploadDone
		if err := s.results.upload(ctx, path, key); err != nil {
			state = uploadFailed
			s.logger.Warn("Failed to upload a query result; only the replica that ran it can serve it",
				"job", id, "error", err)
		}
		if err := s.store.setUploadState(ctx, id, state, ttl); err != nil {
			s.logger.Warn("Failed to record a query result's upload", "job", id, "error", err)
		}
		// A cancel on another replica during the upload had no object to delete yet.
		if current, err := s.store.load(ctx, id); state == uploadDone && err == nil &&
			current.Status == StatusCancelled {
			_ = s.results.store.Delete(ctx, key)
		}
	}()
}

// finish records how the job ended; expired: the job's own time ran out.
func (s *QueryJobService) finish(job *Job, state *runState, err error, expired bool) {
	s.mu.Lock()
	orphaned := state.orphaned
	s.mu.Unlock()
	switch {
	case err == nil:
		finished := time.Now().UTC()
		s.progress(job, func(j *Job) { j.Status, j.Phase, j.FinishedAt = StatusDone, "", &finished })
	case orphaned:
		s.finishFailed(job, fmt.Errorf("nobody read this query within %d s of its start, so it was stopped; run it "+
			"again", int(max(s.limits.orphanAfter, minOrphanAfter).Seconds())), 410)
	case s.store.cancelRequested(context.Background(), job.ID):
		s.results.remove(context.Background(), job.ProjectID, job.ID, s.isDocument(job.Kind))
		finished := time.Now().UTC()
		s.progress(job, func(j *Job) { j.Status, j.Phase, j.FinishedAt = StatusCancelled, "", &finished })
	default:
		message, status := describe(err, s.isStopping(), expired)
		s.finishFailed(job, errors.New(message), status)
	}
}

func (s *QueryJobService) finishFailed(job *Job, err error, status int) {
	finished := time.Now().UTC()
	s.progress(job, func(j *Job) {
		j.Status, j.Phase, j.FinishedAt, j.Error, j.ErrorStatus = StatusFailed, "", &finished, err.Error(), status
	})
}

func (s *QueryJobService) isStopping() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stopping
}

// describe turns a job's error into what its owner reads and the HTTP status
// the same error has on the synchronous routes.
func describe(err error, stopping, expired bool) (string, int) {
	var validation *logs_querying.ValidationError
	var budget *query.ScanBudgetError
	var insight *kindError
	switch {
	case stopping && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)):
		return "interrupted by a server restart; run the query again", 503
	case errors.Is(err, errBusy), errors.Is(err, segments.ErrMemoryBusy):
		return err.Error(), 429
	case errors.Is(err, querylimit.ErrTooManyQueries):
		return "too many of your queries are running; try again in a minute", 429
	case errors.Is(err, errDocumentTooLarge):
		return err.Error(), 422
	case errors.As(err, &budget):
		return budget.Error() + "; narrow the time range or add filters", 422
	case errors.Is(err, segments.ErrScratchFull):
		message, _ := query.BudgetRefusal(err)
		return message, 422
	case errors.Is(err, logs_core.ErrSQLOutOfMemory):
		return "the query needs more memory than this server has free; narrow the time range or select fewer rows", 422
	case expired:
		return fmt.Sprintf("the query ran past its %d s limit; narrow the time range or add filters - "+
			"running it again unchanged will time out again", config.GetEnv().QueryJobTimeoutSeconds), 408
	case errors.As(err, &insight):
		return insight.message, insight.status
	case query.IsTimeout(err):
		return "a step of the query timed out; narrow the time range or add filters", 408
	case errors.As(err, &validation):
		return validation.Message, 400
	case errors.Is(err, ErrInvalidRequest), isInvalidQuery(err):
		return err.Error(), 400
	default:
		// The detail (paths, hosts) is in the api log, not for the job's owner.
		return "the query failed on the server; run it again, or narrow it if it fails again", 500
	}
}

func isInvalidQuery(err error) bool {
	message := err.Error()
	for _, prefix := range []string{"invalid query", "insufficient permissions", "time range", "invalid cursor"} {
		if len(message) >= len(prefix) && message[:len(prefix)] == prefix {
			return true
		}
	}
	return false
}

// retryAfter suggests when to poll again: often at first, every 15 s later.
func retryAfter(elapsed time.Duration) int {
	switch {
	case elapsed < 30*time.Second:
		return 2
	case elapsed < time.Minute:
		return 5
	case elapsed < 3*time.Minute:
		return 10
	default:
		return 15
	}
}

// dedupHash names a request for de-duplication: its user, project, kind and
// key (the caller's, else the request without its paging and wait).
func dedupHash(userID, projectID uuid.UUID, request *StartJobRequestDTO) string {
	key := request.DedupKey
	if key == "" {
		encoded, _ := json.Marshal(struct {
			Search  *logs_core.LogQueryRequestDTO        `json:"search,omitempty"`
			SQL     *logs_core.ExecuteSQLQueryRequestDTO `json:"sql,omitempty"`
			Request json.RawMessage                      `json:"request,omitempty"`
			MaxRows int                                  `json:"maxRows,omitempty"`
		}{request.Search, request.SQL, request.Request, request.MaxRows})
		key = string(encoded)
	}
	sum := sha256.Sum256([]byte(userID.String() + "\x00" + projectID.String() + "\x00" + request.Kind + "\x00" + key))
	return hex.EncodeToString(sum[:])
}

func newJobID() (string, error) {
	random := make([]byte, 16)
	if _, err := rand.Read(random); err != nil {
		return "", fmt.Errorf("failed to make a query id: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(random), nil
}

func hostname() string {
	name, err := os.Hostname()
	if err != nil {
		return "unknown"
	}
	return name
}
