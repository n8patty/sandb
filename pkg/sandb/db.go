package sandb

import (
	"context"
	"fmt"
	"strings"

	"sandb/internal/engine"
	"sandb/internal/storage"
	"sandb/internal/txn"
	"sandb/internal/types"
)

// SyncMode controls WAL fsync behavior.
type SyncMode = storage.SyncMode

const (
	SyncFull   = storage.SyncFull
	SyncNormal = storage.SyncNormal
	SyncOff    = storage.SyncOff
)

// Value aliases the compact 32-byte value type for direct zero-box embedded access.
type Value = types.Value
type Row = types.Row
type DataType = types.DataType
type Stats = engine.EngineStats

// IsolationLevel controls MVCC visibility and conflict detection semantics for a Tx.
type IsolationLevel = txn.IsolationLevel

const (
	LevelRepeatableRead = txn.IsolationRepeatableRead // Default: MVCC Snapshot Isolation
	LevelReadCommitted  = txn.IsolationReadCommitted  // Fresh snapshot per statement
	LevelSerializable   = txn.IsolationSerializable   // Snapshot Isolation + write-skew detection
)

// TxOptions configures isolation level and read-only enforcement for DB.BeginTx.
type TxOptions struct {
	Isolation IsolationLevel
	ReadOnly  bool
}

// ErrDatabaseInUse is returned by Open when the database file is already open,
// in this process or another one.
var ErrDatabaseInUse = storage.ErrDatabaseInUse

// Sentinel transaction errors returned by Exec/Commit/Savepoint operations.
var (
	ErrReadOnlyTx           = txn.ErrReadOnlyTx
	ErrSerializationFailure = txn.ErrSerializationFailure
	ErrSavepointNotFound    = txn.ErrSavepointNotFound
)

// ScalarFunc is a custom SQL scalar function implemented in Go and registered via DB.RegisterFunction.
type ScalarFunc = engine.GoScalarFunc

// Value constructors for building custom Go ScalarFunc return values without importing internal packages.
var (
	NullValue        = types.NullValue
	BoolValue        = types.BoolValue
	IntValue         = types.IntValue
	FloatValue       = types.FloatValue
	TextValue        = types.TextValue
	BlobValue        = types.BlobValue
	TimestampValue   = types.TimestampValue
	TimestamptzValue = types.TimestamptzValue
	ValueFromAny     = types.FromInterface
)

// Result holds query output rows or DML execution metadata.
type Result struct {
	Columns      []string
	Rows         []Row
	RowsAffected int64
	LastInsertID int64
	Message      string
}

// Option customizes database opening behavior.
type Option func(*engine.Options)

func WithBufferPoolPages(pages int) Option {
	return func(o *engine.Options) { o.BufferPoolPages = pages }
}

func WithBufferPoolMB(mb int) Option {
	return func(o *engine.Options) {
		if mb > 0 {
			o.BufferPoolPages = (mb * 1024 * 1024) / storage.PageSize
		}
	}
}

func WithSyncMode(mode SyncMode) Option {
	return func(o *engine.Options) { o.SyncMode = mode }
}

func WithWALCheckpointBytes(n int64) Option {
	return func(o *engine.Options) { o.WALCheckpointBytes = n }
}

func WithPlanCacheSize(n int) Option {
	return func(o *engine.Options) { o.PlanCacheSize = n }
}

// DB is an embedded, concurrent, ACID-compliant relational database handle.
// It is safe for concurrent use by multiple goroutines.
type DB struct {
	eng *engine.Engine
}

// Open opens or creates a sandb database at path (use ":memory:" or "" for in-memory).
func Open(path string, opts ...Option) (*DB, error) {
	cfg := engine.DefaultOptions(path)
	for _, fn := range opts {
		fn(&cfg)
	}
	eng, err := engine.Open(cfg)
	if err != nil {
		return nil, err
	}
	return &DB{eng: eng}, nil
}

// Close cleanly checkpoints and closes the database.
func (db *DB) Close() error {
	return db.eng.Close()
}

// Exec executes any SQL statement (DDL, DML, DQL) in auto-commit mode.
func (db *DB) Exec(query string, args ...any) (*Result, error) {
	return db.ExecContext(context.Background(), query, args...)
}

// ExecContext executes any SQL statement with cancellation context and optional parameters.
func (db *DB) ExecContext(ctx context.Context, query string, args ...any) (*Result, error) {
	params, err := convertArgs(args)
	if err != nil {
		return nil, err
	}
	r, err := db.eng.Exec(ctx, nil, query, params)
	if err != nil {
		return nil, err
	}
	return wrapResult(r), nil
}

// Query is a convenience alias for ExecContext for SELECT statements.
func (db *DB) Query(query string, args ...any) (*Result, error) {
	return db.ExecContext(context.Background(), query, args...)
}

// QueryContext executes a SELECT query with cancellation context.
func (db *DB) QueryContext(ctx context.Context, query string, args ...any) (*Result, error) {
	return db.ExecContext(ctx, query, args...)
}

// Prepare compiles a SQL statement once for high-throughput repeated parameterized execution.
func (db *DB) Prepare(query string) (*Stmt, error) {
	ps, err := db.eng.Prepare(query)
	if err != nil {
		return nil, err
	}
	return &Stmt{eng: db.eng, ps: ps}, nil
}

// RegisterFunction registers a custom Go scalar function callable from SQL queries.
// Pass numArgs < 0 to accept a variable number of arguments.
func (db *DB) RegisterFunction(name string, numArgs int, fn ScalarFunc) error {
	return db.eng.RegisterScalarFunc(name, numArgs, fn)
}

// UnregisterFunction removes a previously registered Go scalar function.
func (db *DB) UnregisterFunction(name string) {
	db.eng.UnregisterScalarFunc(name)
}

// Begin starts a new MVCC Snapshot Isolation (REPEATABLE READ) read-write transaction.
func (db *DB) Begin() (*Tx, error) {
	return db.BeginTx(context.Background(), TxOptions{Isolation: LevelRepeatableRead})
}

// BeginReadOnly starts a new read-only MVCC Snapshot Isolation transaction.
func (db *DB) BeginReadOnly() (*Tx, error) {
	return db.BeginTx(context.Background(), TxOptions{Isolation: LevelRepeatableRead, ReadOnly: true})
}

// BeginTx starts a new transaction with explicit IsolationLevel and ReadOnly options.
func (db *DB) BeginTx(ctx context.Context, opts TxOptions) (*Tx, error) {
	sess := engine.NewSession()
	sqlBegin := buildBeginSQL(opts)
	if _, err := db.eng.Exec(ctx, sess, sqlBegin, nil); err != nil {
		return nil, err
	}
	return &Tx{eng: db.eng, sess: sess}, nil
}

func buildBeginSQL(opts TxOptions) string {
	var modes []string
	switch opts.Isolation {
	case LevelReadCommitted:
		modes = append(modes, "ISOLATION LEVEL READ COMMITTED")
	case LevelSerializable:
		modes = append(modes, "ISOLATION LEVEL SERIALIZABLE")
	default:
		modes = append(modes, "ISOLATION LEVEL REPEATABLE READ")
	}
	if opts.ReadOnly {
		modes = append(modes, "READ ONLY")
	} else {
		modes = append(modes, "READ WRITE")
	}
	return "BEGIN " + strings.Join(modes, ", ")
}

// Session represents a stateful SQL session supporting session-scoped SET TIME ZONE
// and explicit BEGIN / COMMIT / ROLLBACK transactions.
type Session struct {
	eng  *engine.Engine
	sess *engine.Session
}

// NewSession opens a new stateful SQL session on db.
func (db *DB) NewSession() *Session {
	return &Session{eng: db.eng, sess: engine.NewSession()}
}

// Exec executes query inside this session.
func (s *Session) Exec(query string, args ...any) (*Result, error) {
	return s.ExecContext(context.Background(), query, args...)
}

// ExecContext executes query inside this session with cancellation support.
func (s *Session) ExecContext(ctx context.Context, query string, args ...any) (*Result, error) {
	params, err := convertArgs(args)
	if err != nil {
		return nil, err
	}
	r, err := s.eng.Exec(ctx, s.sess, query, params)
	if err != nil {
		return nil, err
	}
	return wrapResult(r), nil
}

// Query executes a SELECT query inside this session.
func (s *Session) Query(query string, args ...any) (*Result, error) {
	return s.ExecContext(context.Background(), query, args...)
}

// QueryContext executes a SELECT query inside this session with cancellation support.
func (s *Session) QueryContext(ctx context.Context, query string, args ...any) (*Result, error) {
	return s.ExecContext(ctx, query, args...)
}

// InTx reports whether the session currently has an active uncommitted transaction.
func (s *Session) InTx() bool {
	return s.sess != nil && s.sess.InTx()
}

// TxReadOnly reports whether the session's active transaction is READ ONLY.
func (s *Session) TxReadOnly() bool {
	return s.sess != nil && s.sess.TxReadOnly()
}

// TxIsolation returns the active transaction's isolation level (or session default).
func (s *Session) TxIsolation() IsolationLevel {
	if s.sess == nil {
		return LevelRepeatableRead
	}
	return s.sess.TxIsolation()
}

// Close rolls back any active transaction held by the session.
func (s *Session) Close() {
	if s.sess != nil {
		s.sess.Close(s.eng)
	}
}

// Checkpoint flushes all dirty buffer pool pages durably to disk and truncates the WAL.
func (db *DB) Checkpoint() error {
	return db.eng.Checkpoint()
}

// Vacuum reclaims obsolete MVCC row versions and tombstones.
func (db *DB) Vacuum() (int64, error) {
	return db.eng.Vacuum()
}

// Stats returns live buffer pool, WAL, and MVCC metrics.
func (db *DB) Stats() Stats {
	return db.eng.Stats()
}

// Stmt is a pre-parsed, pre-planned prepared statement. Safe for concurrent execution.
type Stmt struct {
	eng *engine.Engine
	ps  *engine.PreparedStmt
}

func (s *Stmt) Exec(args ...any) (*Result, error) {
	return s.ExecContext(context.Background(), args...)
}

func (s *Stmt) ExecContext(ctx context.Context, args ...any) (*Result, error) {
	params, err := convertArgs(args)
	if err != nil {
		return nil, err
	}
	r, err := s.eng.ExecPrepared(ctx, nil, s.ps, params)
	if err != nil {
		return nil, err
	}
	return wrapResult(r), nil
}

func (s *Stmt) ExecValues(ctx context.Context, params []Value) (*Result, error) {
	r, err := s.eng.ExecPrepared(ctx, nil, s.ps, params)
	if err != nil {
		return nil, err
	}
	return wrapResult(r), nil
}

func (s *Stmt) Query(args ...any) (*Result, error) {
	return s.ExecContext(context.Background(), args...)
}

// Tx represents an explicit MVCC Snapshot Isolation transaction.
type Tx struct {
	eng  *engine.Engine
	sess *engine.Session
}

func (t *Tx) Exec(query string, args ...any) (*Result, error) {
	return t.ExecContext(context.Background(), query, args...)
}

func (t *Tx) ExecContext(ctx context.Context, query string, args ...any) (*Result, error) {
	params, err := convertArgs(args)
	if err != nil {
		return nil, err
	}
	r, err := t.eng.Exec(ctx, t.sess, query, params)
	if err != nil {
		return nil, err
	}
	return wrapResult(r), nil
}

func (t *Tx) Query(query string, args ...any) (*Result, error) {
	return t.ExecContext(context.Background(), query, args...)
}

func (t *Tx) ExecPrepared(ctx context.Context, s *Stmt, args ...any) (*Result, error) {
	params, err := convertArgs(args)
	if err != nil {
		return nil, err
	}
	r, err := t.eng.ExecPrepared(ctx, t.sess, s.ps, params)
	if err != nil {
		return nil, err
	}
	return wrapResult(r), nil
}

func (t *Tx) Commit() error {
	_, err := t.eng.Exec(context.Background(), t.sess, "COMMIT", nil)
	return err
}

func (t *Tx) Rollback() error {
	if !t.sess.InTx() {
		return nil
	}
	_, err := t.eng.Exec(context.Background(), t.sess, "ROLLBACK", nil)
	return err
}

// Savepoint creates a named savepoint inside this transaction.
func (t *Tx) Savepoint(name string) error {
	_, err := t.eng.Exec(context.Background(), t.sess, "SAVEPOINT "+quoteSQLIdent(name), nil)
	return err
}

// RollbackTo rolls back all mutations since savepoint name while keeping the transaction and savepoint active.
func (t *Tx) RollbackTo(name string) error {
	_, err := t.eng.Exec(context.Background(), t.sess, "ROLLBACK TO SAVEPOINT "+quoteSQLIdent(name), nil)
	return err
}

// ReleaseSavepoint destroys savepoint name (and any nested savepoints) while keeping all mutations.
func (t *Tx) ReleaseSavepoint(name string) error {
	_, err := t.eng.Exec(context.Background(), t.sess, "RELEASE SAVEPOINT "+quoteSQLIdent(name), nil)
	return err
}

// Isolation returns the transaction's active IsolationLevel.
func (t *Tx) Isolation() IsolationLevel {
	return t.sess.TxIsolation()
}

// ReadOnly reports whether the transaction is READ ONLY.
func (t *Tx) ReadOnly() bool {
	return t.sess.TxReadOnly()
}

func quoteSQLIdent(ident string) string {
	return `"` + strings.ReplaceAll(ident, `"`, `""`) + `"`
}

func convertArgs(args []any) ([]types.Value, error) {
	if len(args) == 0 {
		return nil, nil
	}
	out := make([]types.Value, len(args))
	for i, a := range args {
		v, err := types.FromInterface(a)
		if err != nil {
			return nil, fmt.Errorf("arg %d: %w", i+1, err)
		}
		out[i] = v
	}
	return out, nil
}

func wrapResult(r *engine.Result) *Result {
	if r == nil {
		return &Result{}
	}
	return &Result{
		Columns:      r.Columns,
		Rows:         r.Rows,
		RowsAffected: r.RowsAffected,
		LastInsertID: r.LastInsertID,
		Message:      r.Message,
	}
}
