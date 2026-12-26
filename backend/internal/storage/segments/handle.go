package segments

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"

	"obzly/internal/telemetry"
	"obzly/internal/util/logger"

	duckdb "github.com/marcboeker/go-duckdb/v2"
)

// HandleOptions configure a long-lived in-memory DuckDB database.
type HandleOptions struct {
	// Kind names the handle in metrics and logs, a bounded name such as
	// "compactor".
	Kind string
	// MemoryLimit ("" leaves DuckDB's default) and SpillRoot: ConfigureMemory.
	MemoryLimit string
	SpillRoot   string
	// Threads: SetHandleLimits.
	Threads int
	// MaxSpill fixes the spill cap in bytes. 0: the cap follows the
	// process's spill budget (shareSpill).
	MaxSpill int64
	// Setup runs on every database the handle opens, before anyone uses it.
	Setup func(db *sql.DB) error
}

// Handle is a DuckDB database that replaces itself when it breaks. An
// internal error in one query invalidates the whole database: every later
// statement fails until it is reopened, which used to take a restart of the
// pod (one worker failed every inventory build for three days). DB stays the
// same: its next statement runs on a new database with the same settings.
//
// What the old database held (tables, SETs made after Setup) is gone, so a
// job that was using it fails with a missing table and has to start over.
// Statements still running on it are stopped and run again on the new one.
//
// Not for user SQL: a sandbox must stay locked down, and lives for one query.
type Handle struct {
	DB        *sql.DB
	connector *handleConnector
}

// OpenHandle opens a Handle and adds it to the DuckDB metrics.
func OpenHandle(options HandleOptions) (*Handle, error) {
	connector := &handleConnector{options: options}
	// Now, not on the first query: a wrong setting should stop the startup.
	database, err := openDatabase(options)
	if err != nil {
		return nil, err
	}
	connector.current = database
	db := sql.OpenDB(connector)
	connector.pool = db
	telemetry.RegisterDuckDB(options.Kind, db, MemoryLimitBytes(options.MemoryLimit))
	handle := &Handle{DB: db, connector: connector}
	if options.MaxSpill == 0 {
		shareSpill(handle)
	}
	return handle, nil
}

// Close closes the database and removes its spill directory, once the last
// connection in use is back.
func (h *Handle) Close() error {
	unshareSpill(h)
	telemetry.UnregisterDuckDB(h.DB)
	return h.DB.Close()
}

// SpillDirectory is where the current database spills ("" when it is closed
// or broken).
func (h *Handle) SpillDirectory() string {
	h.connector.mu.Lock()
	defer h.connector.mu.Unlock()
	if h.connector.current == nil {
		return ""
	}
	return h.connector.current.spillDir
}

// handleDatabase is one DuckDB database of a Handle.
type handleDatabase struct {
	connector *duckdb.Connector
	spillDir  string
	// conns: open connections. A replaced database closes with its last one.
	conns int
	// broken is done once DuckDB invalidated the database; its cause is the
	// *duckdb.Error that said so.
	broken  context.Context
	setDown context.CancelCauseFunc
}

// openDatabase opens a database and applies options to it.
func openDatabase(options HandleOptions) (*handleDatabase, error) {
	connector, err := duckdb.NewConnector("", nil)
	if err != nil {
		return nil, fmt.Errorf("failed to open duckdb: %w", err)
	}
	database := &handleDatabase{connector: connector}
	database.broken, database.setDown = context.WithCancelCause(context.Background())
	db := sql.OpenDB(borrowedConnector{connector})
	database.spillDir, err = ConfigureMemory(db, options.MemoryLimit, options.SpillRoot)
	if err == nil && options.MaxSpill > 0 {
		err = setSpillCap(context.Background(), db, options.MaxSpill)
	}
	if err == nil {
		err = SetHandleLimits(db, "", options.Threads)
	}
	if err == nil && options.Setup != nil {
		err = options.Setup(db)
	}
	if closeErr := db.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		database.close()
		return nil, err
	}
	return database, nil
}

func (d *handleDatabase) close() {
	d.setDown(nil)
	_ = d.connector.Close()
	// After Close: DuckDB deletes its spill files only on a clean Close.
	if d.spillDir != "" {
		_ = os.RemoveAll(d.spillDir)
	}
}

// borrowedConnector hides Close, so closing the sql.DB that configures a
// database leaves the database open.
type borrowedConnector struct{ driver.Connector }

// handleConnector gives a Handle's sql.DB connections to its current
// database, opening a new one after the last broke.
type handleConnector struct {
	options HandleOptions
	// pool is the Handle's sql.DB.
	pool *sql.DB

	mu sync.Mutex
	// current is nil from when a database broke to the next connection.
	current *handleDatabase
	closed  bool
}

func (c *handleConnector) Connect(ctx context.Context) (driver.Conn, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil, errors.New("duckdb handle is closed")
	}
	if c.current == nil {
		database, err := openDatabase(c.options)
		if err != nil {
			return nil, fmt.Errorf("failed to reopen duckdb: %w", err)
		}
		c.current = database
	}
	conn, err := c.current.connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	duckConn, ok := conn.(*duckdb.Conn)
	if !ok {
		_ = conn.Close()
		return nil, fmt.Errorf("unexpected duckdb connection type %T", conn)
	}
	c.current.conns++
	return &handleConn{Conn: duckConn, connector: c, database: c.current}, nil
}

func (c *handleConnector) Driver() driver.Driver { return duckdb.Driver{} }

// Close runs when the Handle's sql.DB closes.
func (c *handleConnector) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	c.replaceLocked()
	return nil
}

// replaceLocked lets go of the current database: now, or with its last
// connection.
func (c *handleConnector) replaceLocked() {
	database := c.current
	c.current = nil
	if database != nil && database.conns == 0 {
		database.close()
	}
}

// maxIdleConns is database/sql's default.
const maxIdleConns = 2

// broke replaces database, which DuckDB invalidated, unless another
// connection reported it first. The old one must go at once: beside the new
// one it would use another MemoryLimit, more than the pod has.
func (c *handleConnector) broke(database *handleDatabase, cause *duckdb.Error) {
	c.mu.Lock()
	if c.current != database {
		c.mu.Unlock()
		return
	}
	database.setDown(cause)
	c.replaceLocked()
	c.mu.Unlock()

	// Closes the idle connections, which would keep the old database open
	// until the pool happened to pick them. Not under mu: closing takes it.
	c.pool.SetMaxIdleConns(0)
	c.pool.SetMaxIdleConns(maxIdleConns)

	telemetry.DuckDBReopened.WithLabelValues(c.options.Kind).Inc()
	reason, _, _ := strings.Cut(cause.Msg, "Stack Trace")
	logger.GetLogger().Error("DuckDB invalidated a database after an internal error; opening a new one",
		"handle", c.options.Kind, "error", strings.Join(strings.Fields(reason), " "))
}

func (c *handleConnector) isCurrent(database *handleDatabase) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.current == database
}

func (c *handleConnector) disconnected(database *handleDatabase) {
	c.mu.Lock()
	defer c.mu.Unlock()
	database.conns--
	if database.conns == 0 && c.current != database {
		database.close()
	}
}

// invalidatedText is in the error of every statement on a database that an
// earlier one broke.
const invalidatedText = "database has been invalidated"

// invalidatedError tells database/sql that the statement never ran, or was
// stopped, so it runs it again on a new connection; it keeps DuckDB's message for a caller
// that holds one connection.
type invalidatedError struct{ error }

func (e invalidatedError) Unwrap() []error { return []error{e.error, driver.ErrBadConn} }

// handleConn is a connection that notices its database broke.
type handleConn struct {
	*duckdb.Conn
	connector *handleConnector
	database  *handleDatabase
	closed    bool
}

// check returns the error of a statement that ran on c. The statement that
// broke the database gets its own error; the ones after it, or stopped with
// it, get invalidatedError.
func (c *handleConn) check(err error) error {
	var duckErr *duckdb.Error
	if !errors.As(err, &duckErr) {
		return err
	}
	switch {
	case duckErr.Type == duckdb.ErrorTypeFatal && strings.Contains(duckErr.Msg, invalidatedText):
		c.connector.broke(c.database, duckErr)
		return invalidatedError{duckErr}
	case duckErr.Type == duckdb.ErrorTypeFatal || duckErr.Type == duckdb.ErrorTypeInternal:
		// Even when another statement noticed first: run again, this one
		// could break the next database too, and stop what runs there. Not
		// err, which says "context canceled" once broke stopped it.
		return duckErr
	}
	return err
}

// untilBroken runs a statement until ctx is done or the database breaks. One
// stopped by the latter never finished, so it is safe to run again.
func untilBroken[T any](ctx context.Context, c *handleConn, statement func(context.Context) (T, error)) (T, error) {
	running, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(c.database.broken, cancel)()
	result, err := statement(running)
	var cause *duckdb.Error
	stopped := errors.Is(err, context.Canceled) && errors.As(context.Cause(c.database.broken), &cause)
	err = c.check(err)
	if !stopped || !errors.Is(err, context.Canceled) {
		return result, err
	}
	if ctx.Err() != nil {
		// The caller gave up while the statement was stopping. Its reason,
		// not ours: a deadline is answered as a timeout.
		return result, ctx.Err()
	}
	return result, invalidatedError{cause}
}

func (c *handleConn) ExecContext(
	ctx context.Context, query string, args []driver.NamedValue,
) (driver.Result, error) {
	return untilBroken(ctx, c, func(ctx context.Context) (driver.Result, error) {
		return c.Conn.ExecContext(ctx, query, args)
	})
}

// QueryContext: the driver has the whole result when it returns, so the rows
// outlive ctx.
func (c *handleConn) QueryContext(
	ctx context.Context, query string, args []driver.NamedValue,
) (driver.Rows, error) {
	return untilBroken(ctx, c, func(ctx context.Context) (driver.Rows, error) {
		return c.Conn.QueryContext(ctx, query, args)
	})
}

func (c *handleConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	stmt, err := c.Conn.PrepareContext(ctx, query)
	if err != nil {
		return nil, c.check(err)
	}
	prepared, ok := stmt.(*duckdb.Stmt)
	if !ok {
		_ = stmt.Close()
		return nil, fmt.Errorf("unexpected DuckDB statement type %T", stmt)
	}
	return &handleStmt{prepared, c}, nil
}

// handleStmt is a prepared statement that notices its database broke.
type handleStmt struct {
	*duckdb.Stmt
	conn *handleConn
}

func (s *handleStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	return untilBroken(ctx, s.conn, func(ctx context.Context) (driver.Result, error) {
		return s.Stmt.ExecContext(ctx, args)
	})
}

func (s *handleStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	return untilBroken(ctx, s.conn, func(ctx context.Context) (driver.Rows, error) {
		return s.Stmt.QueryContext(ctx, args)
	})
}

func (c *handleConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	tx, err := c.Conn.BeginTx(ctx, opts)
	return tx, c.check(err)
}

// ResetSession keeps the pool from handing out a replaced database's
// connection.
func (c *handleConn) ResetSession(context.Context) error {
	if !c.connector.isCurrent(c.database) {
		return driver.ErrBadConn
	}
	return nil
}

func (c *handleConn) IsValid() bool { return c.connector.isCurrent(c.database) }

func (c *handleConn) Close() error {
	if c.closed {
		return nil
	}
	c.closed = true
	err := c.Conn.Close()
	c.connector.disconnected(c.database)
	return err
}

// duckConn is the DuckDB connection behind a Handle's or a plain sql.DB's
// (sql.Conn.Raw), for the driver's own functions.
func duckConn(driverConn any) (*duckdb.Conn, error) {
	switch conn := driverConn.(type) {
	case *handleConn:
		return conn.Conn, nil
	case *duckdb.Conn:
		return conn, nil
	}
	return nil, fmt.Errorf("unexpected driver connection type %T", driverConn)
}
