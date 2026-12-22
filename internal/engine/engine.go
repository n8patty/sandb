package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"sandb/internal/btree"
	"sandb/internal/catalog"
	"sandb/internal/executor"
	"sandb/internal/planner"
	"sandb/internal/sql"
	"sandb/internal/storage"
	"sandb/internal/txn"
	"sandb/internal/types"
)

// Options configures a sandb Engine instance.
type Options struct {
	// Path is the database file path, or ":memory:" / "" for an in-memory database.
	Path string
	// BufferPoolPages sets the page cache size in 8KB pages (default: 8192 = 64MB).
	BufferPoolPages int
	// SyncMode controls WAL fsync policy (SyncFull, SyncNormal, SyncOff).
	SyncMode storage.SyncMode
	// WALCheckpointBytes triggers an automatic checkpoint when WAL exceeds this size (default: 16MB).
	WALCheckpointBytes int64
	// PlanCacheSize sets max cached SQL parse/plan entries (default: 1024).
	PlanCacheSize int
}

// DefaultOptions returns production-oriented defaults.
func DefaultOptions(path string) Options {
	syncMode := storage.SyncFull
	if path == "" || path == ":memory:" {
		syncMode = storage.SyncOff
	}
	return Options{
		Path:               path,
		BufferPoolPages:    storage.DefaultBufferPoolPages,
		SyncMode:           syncMode,
		WALCheckpointBytes: 16 * 1024 * 1024,
		PlanCacheSize:      1024,
	}
}

type compiledCheck struct {
	name string
	expr planner.BoundExpr
}

type cachedChecks struct {
	schemaVer uint64
	checks    []compiledCheck
}

// Engine is the core relational database engine integrating Storage, BufferPool, WAL,
// B+Trees, MVCC Transactions, System Catalog, Query Optimizer, and Batch Executor.
type Engine struct {
	opts      Options
	store     storage.PageStore
	bp        *storage.BufferPool
	wal       *storage.WAL
	cat       *catalog.Catalog
	txMgr     *txn.Manager
	planCache *planner.PlanCache

	checkCacheMu sync.RWMutex
	checkCache   map[uint32]cachedChecks

	funcCacheMu sync.RWMutex
	funcCache   map[string]compiledFunc

	goFuncsMu sync.RWMutex
	goFuncs   map[string]goFuncEntry

	commitOrderMu sync.RWMutex
	tableCommitMu sync.RWMutex
	tableCommitTS map[uint32]uint64

	defaultLoc atomic.Pointer[time.Location]

	meta   storage.MetaState
	metaMu sync.Mutex
	ddlMu  sync.Mutex
	// ckptMu is held shared from before a commit is logged until it is applied, and exclusively
	// by Checkpoint, so that truncating the WAL never discards a commit whose pages have not
	// been flushed.
	ckptMu sync.RWMutex

	layoutMu  sync.RWMutex
	layoutSeq atomic.Uint64     // odd while stored tuples are being rewritten
	alteredTS map[uint32]uint64 // guarded by commitOrderMu, see invalidatePendingWrites
	closed    bool
}

// Open creates or opens a database according to opts, running crash recovery automatically.
func Open(opts Options) (*Engine, error) {
	if opts.BufferPoolPages <= 0 {
		opts.BufferPoolPages = storage.DefaultBufferPoolPages
	}
	if opts.WALCheckpointBytes <= 0 {
		opts.WALCheckpointBytes = 16 * 1024 * 1024
	}
	if opts.PlanCacheSize <= 0 {
		opts.PlanCacheSize = 1024
	}

	var store storage.PageStore
	var err error
	inMemory := opts.Path == "" || opts.Path == ":memory:"
	if inMemory {
		store = storage.NewMemStore()
		opts.SyncMode = storage.SyncOff
	} else {
		store, err = storage.OpenFileStore(opts.Path)
		if err != nil {
			return nil, fmt.Errorf("open db file: %w", err)
		}
		// Phase 1 Recovery: finish or discard any interrupted doublewrite checkpoint file!
		if err := storage.RecoverCheckpointFile(store); err != nil {
			_ = store.Close()
			return nil, fmt.Errorf("recover checkpoint: %w", err)
		}
	}

	// Load alternating MetaPages (Page 0 & Page 1), picking highest valid Generation.
	meta, isNew, err := loadMetaState(store)
	if err != nil {
		_ = store.Close()
		return nil, err
	}

	bp := storage.NewBufferPool(store, opts.BufferPoolPages, meta.TotalPages)
	if !isNew && meta.FreeListHead != storage.InvalidPageID {
		if err := bp.LoadFreeList(meta.FreeListHead); err != nil {
			_ = store.Close()
			return nil, fmt.Errorf("load freelist: %w", err)
		}
	}

	cat, err := catalog.OpenCatalog(bp, meta.CatalogRoot, meta.NextTableID, meta.NextIndexID)
	if err != nil {
		_ = store.Close()
		return nil, fmt.Errorf("open catalog: %w", err)
	}
	meta.CatalogRoot = cat.RootPageID()

	txMgr := txn.NewManager(max(meta.NextTxID, meta.CheckpointLSN))

	eng := &Engine{
		opts:          opts,
		store:         store,
		bp:            bp,
		cat:           cat,
		txMgr:         txMgr,
		planCache:     planner.NewPlanCache(opts.PlanCacheSize),
		checkCache:    make(map[uint32]cachedChecks),
		funcCache:     make(map[string]compiledFunc),
		goFuncs:       make(map[string]goFuncEntry),
		tableCommitTS: make(map[uint32]uint64),
		alteredTS:     make(map[uint32]uint64),
		meta:          meta,
	}
	eng.defaultLoc.Store(time.UTC)

	// Phase 2 Recovery: replay committed WAL records with LSN > CheckpointLSN!
	// New LSNs must start above every timestamp handed out before: the transaction counter can
	// be ahead of the log, and commits below the visible timestamp would leak into snapshots.
	startLSN := max(meta.NextTxID, meta.CheckpointLSN)
	if !inMemory {
		walPath := opts.Path + ".wal"
		maxLSN, err := eng.recoverFromWAL(walPath, meta.CheckpointLSN)
		if err != nil {
			_ = store.Close()
			return nil, fmt.Errorf("wal recovery: %w", err)
		}
		if maxLSN > startLSN {
			startLSN = maxLSN
		}
		eng.wal, err = storage.OpenWAL(walPath, opts.SyncMode, startLSN)
		if err != nil {
			_ = store.Close()
			return nil, fmt.Errorf("open wal: %w", err)
		}
	} else {
		eng.wal, err = storage.OpenWAL("", storage.SyncOff, startLSN)
		if err != nil {
			return nil, err
		}
	}

	// Persist initial MetaPage for brand new disk databases.
	if isNew && !inMemory {
		if err := eng.Checkpoint(); err != nil {
			_ = eng.Close()
			return nil, fmt.Errorf("initial checkpoint: %w", err)
		}
	}

	return eng, nil
}

func loadMetaState(store storage.PageStore) (storage.MetaState, bool, error) {
	pages, err := store.SizePages()
	if err != nil {
		return storage.MetaState{}, false, err
	}
	if pages == 0 {
		return storage.MetaState{
			Generation:  0,
			TotalPages:  2,
			NextTableID: 1,
			NextIndexID: 1,
		}, true, nil
	}

	var p0, p1 storage.Page
	var m0, m1 storage.MetaState
	ok0 := store.ReadPage(0, &p0) == nil
	if ok0 {
		if m, err := storage.DecodeMeta(&p0); err == nil {
			m0 = m
		} else {
			ok0 = false
		}
	}
	ok1 := store.ReadPage(1, &p1) == nil
	if ok1 {
		if m, err := storage.DecodeMeta(&p1); err == nil {
			m1 = m
		} else {
			ok1 = false
		}
	}
	if !ok0 && !ok1 {
		return storage.MetaState{}, false, storage.ErrCorruptMeta
	}
	if ok0 && (!ok1 || m0.Generation >= m1.Generation) {
		return m0, false, nil
	}
	return m1, false, nil
}

// Close flushes a clean checkpoint, closes the WAL, and closes the database file.
func (e *Engine) Close() error {
	e.metaMu.Lock()
	if e.closed {
		e.metaMu.Unlock()
		return nil
	}
	e.closed = true
	e.metaMu.Unlock()

	if !e.store.IsMemory() {
		_ = e.Checkpoint()
	}
	if e.wal != nil {
		_ = e.wal.Close()
	}
	return e.store.Close()
}

// --- Transaction Lifecycle ---

func (e *Engine) BeginTx(readOnly bool) *txn.Tx {
	return e.txMgr.Begin(readOnly)
}

func (e *Engine) BeginTxWithOptions(readOnly bool, iso txn.IsolationLevel) *txn.Tx {
	return e.txMgr.BeginWithOptions(readOnly, iso)
}

func (e *Engine) recordTableCommitTS(tblOps []walTableOp, commitTS uint64) {
	if len(tblOps) == 0 {
		return
	}
	e.tableCommitMu.Lock()
	for _, op := range tblOps {
		if commitTS > e.tableCommitTS[op.TableID] {
			e.tableCommitTS[op.TableID] = commitTS
		}
	}
	e.tableCommitMu.Unlock()
}

func (e *Engine) validateSerializableCommit(tx *txn.Tx) error {
	e.tableCommitMu.RLock()
	for tid := range tx.ReadTableScans {
		if e.tableCommitTS[tid] > tx.ReadTS {
			e.tableCommitMu.RUnlock()
			return txn.ErrSerializationFailure
		}
	}
	var pkCheckTables []uint32
	for tid := range tx.ReadPKs {
		if e.tableCommitTS[tid] > tx.ReadTS {
			pkCheckTables = append(pkCheckTables, tid)
		}
	}
	e.tableCommitMu.RUnlock()

	for _, tid := range pkCheckTables {
		tree, ok := e.cat.GetTableTree(tid)
		if !ok {
			continue
		}
		for pkStr := range tx.ReadPKs[tid] {
			_, ts, exists, err := e.latestCommittedVersion(tree, []byte(pkStr))
			if err != nil {
				return err
			}
			if exists && ts > tx.ReadTS {
				return txn.ErrSerializationFailure
			}
		}
	}
	return nil
}

func (e *Engine) CommitTx(tx *txn.Tx) error {
	if tx == nil || tx.State != txn.TxActive {
		return fmt.Errorf("transaction is not active")
	}
	if !tx.HasWrites() {
		e.txMgr.Finish(tx, true)
		return nil
	}

	isSerial := tx.Isolation == txn.IsolationSerializable
	var err error
	if isSerial {
		e.commitOrderMu.Lock()
		err = e.validateSerializableCommit(tx)
	} else {
		e.commitOrderMu.RLock()
	}
	if err == nil {
		err = e.reconcileSchema(tx)
	}
	if err == nil {
		err = tx.CheckKeySizes()
	}
	if err != nil {
		if isSerial {
			e.commitOrderMu.Unlock()
		} else {
			e.commitOrderMu.RUnlock()
		}
		_ = e.RollbackTx(tx)
		return err
	}

	// Build WAL payload + collect ops for ordered Group Commit apply!
	payload, tblOps, idxOps := encodeTxnWAL(tx)

	e.ckptMu.RLock()
	commitLSN, err := e.wal.AppendAndApply(storage.WALRecordTxnCommit, payload, func(lsn uint64) error {
		err := e.applyOpsAtTS(tblOps, idxOps, lsn, true)
		if err == nil {
			e.recordTableCommitTS(tblOps, lsn)
			e.txMgr.SetFloorTS(lsn)
		}
		return err
	})
	e.ckptMu.RUnlock()
	if isSerial {
		e.commitOrderMu.Unlock()
	} else {
		e.commitOrderMu.RUnlock()
	}
	if err != nil {
		e.txMgr.Finish(tx, false)
		return err
	}

	tx.CommitTS = commitLSN
	e.txMgr.Finish(tx, true)

	// Trigger automatic checkpoint if buffer pool dirty ratio or WAL size exceeds threshold.
	if !e.store.IsMemory() && (e.bp.NeedsCheckpoint() || e.wal.SizeBytes() >= e.opts.WALCheckpointBytes) {
		_ = e.Checkpoint()
	}
	return nil
}

func (e *Engine) RollbackTx(tx *txn.Tx) error {
	if tx == nil || tx.State != txn.TxActive {
		return nil
	}
	tx.TableWrites = nil
	tx.IndexWrites = nil
	tx.Savepoints = nil
	tx.ReadPKs = nil
	tx.ReadTableScans = nil
	e.txMgr.Finish(tx, false)
	return nil
}

func (e *Engine) effectiveReadTS(tx *txn.Tx) uint64 {
	if tx != nil {
		return tx.ReadTS
	}
	return e.txMgr.VisibleTS()
}

// --- SQL Compilation & Execution ---

// Session holds connection-scoped transaction, isolation defaults, and timezone state.
type Session struct {
	tx               *txn.Tx
	location         *time.Location
	defaultIsolation txn.IsolationLevel
	defaultReadOnly  bool
}

func NewSession() *Session {
	return &Session{}
}

func (s *Session) InTx() bool {
	return s != nil && s.tx != nil && s.tx.State == txn.TxActive
}

func (s *Session) TxReadOnly() bool {
	if s.InTx() {
		return s.tx.ReadOnly
	}
	return false
}

func (s *Session) TxIsolation() txn.IsolationLevel {
	if s.InTx() {
		return s.tx.Isolation
	}
	if s != nil {
		return s.defaultIsolation
	}
	return txn.IsolationRepeatableRead
}

// effectiveLocation returns the session's timezone, falling back to the engine default (UTC).
func (e *Engine) effectiveLocation(sess *Session) *time.Location {
	if sess != nil && sess.location != nil {
		return sess.location
	}
	if loc := e.defaultLoc.Load(); loc != nil {
		return loc
	}
	return time.UTC
}

func stampRowsTimezone(rows []types.Row, loc *time.Location) {
	if loc == nil || loc == time.UTC {
		return
	}
	tzName := loc.String()
	for _, r := range rows {
		for ci := range r {
			if r[ci].Type == types.TypeTimestamptz && r[ci].Str == "" {
				r[ci].Str = tzName
			}
		}
	}
}

// Close rolls back any uncommitted session transaction.
func (s *Session) Close(e *Engine) {
	if s.InTx() {
		_ = e.RollbackTx(s.tx)
		s.tx = nil
	}
}

// PreparedStmt holds a pre-parsed, pre-planned query ready for repeated parameterized execution.
type PreparedStmt struct {
	query     string
	schemaVer uint64
	stmt      sql.Stmt
	plan      planner.PlanNode
}

// Prepare parses and compiles a SQL query into a reusable PreparedStmt.
func (e *Engine) Prepare(query string) (*PreparedStmt, error) {
	ver := e.cat.SchemaVersion()
	if cached, ok := e.planCache.Get(query, ver); ok {
		return &PreparedStmt{
			query:     query,
			schemaVer: ver,
			stmt:      cached.Stmt,
			plan:      cached.Plan,
		}, nil
	}

	stmt, err := sql.Parse(query)
	if err != nil {
		return nil, err
	}
	var plan planner.PlanNode
	if sel, ok := stmt.(*sql.SelectStmt); ok {
		pl := planner.New(e.cat)
		plan, err = pl.PlanSelect(sel)
		if err != nil {
			return nil, err
		}
		e.planCache.Put(query, &planner.CachedEntry{
			SchemaVer: ver,
			Stmt:      stmt,
			Plan:      plan,
		})
	} else {
		e.planCache.Put(query, &planner.CachedEntry{
			SchemaVer: ver,
			Stmt:      stmt,
		})
	}
	return &PreparedStmt{
		query:     query,
		schemaVer: ver,
		stmt:      stmt,
		plan:      plan,
	}, nil
}

// ExecPrepared executes a PreparedStmt with parameter values.
func (e *Engine) ExecPrepared(ctx context.Context, sess *Session, ps *PreparedStmt, params []types.Value) (*Result, error) {
	planSeq := e.stableLayoutSeq()
	// Re-compile transparently if DDL changed schema since Prepare!
	if ps.schemaVer != e.cat.SchemaVersion() {
		fresh, err := e.Prepare(ps.query)
		if err != nil {
			return nil, err
		}
		ps = fresh
	}
	return e.execStmtPlanned(ctx, sess, ps.stmt, ps.plan, planSeq, params)
}

// Exec executes a SQL string (using the parse/plan cache automatically for zero-overhead OLTP!).
func (e *Engine) Exec(ctx context.Context, sess *Session, query string, params []types.Value) (*Result, error) {
	planSeq := e.stableLayoutSeq()
	ver := e.cat.SchemaVersion()
	if cached, ok := e.planCache.Get(query, ver); ok {
		return e.execStmtPlanned(ctx, sess, cached.Stmt, cached.Plan, planSeq, params)
	}

	stmts, err := sql.ParseMulti(query)
	if err != nil {
		return nil, err
	}
	if len(stmts) == 0 {
		return &Result{Message: "OK"}, nil
	}
	if len(stmts) == 1 {
		stmt := stmts[0]
		var plan planner.PlanNode
		if sel, ok := stmt.(*sql.SelectStmt); ok {
			pl := planner.New(e.cat)
			plan, err = pl.PlanSelect(sel)
			if err != nil {
				return nil, err
			}
		}
		e.planCache.Put(query, &planner.CachedEntry{
			SchemaVer: ver,
			Stmt:      stmt,
			Plan:      plan,
		})
		return e.execStmtPlanned(ctx, sess, stmt, plan, planSeq, params)
	}

	// Multiple semicolon-separated statements (provide a scoped Session so BEGIN/COMMIT & SET TIME ZONE work in scripts)
	if sess == nil {
		sess = NewSession()
		sess.location = e.effectiveLocation(nil)
		defer sess.Close(e)
	}
	var lastRes *Result
	for _, st := range stmts {
		r, err := e.execStmt(ctx, sess, st, params)
		if err != nil {
			return nil, err
		}
		lastRes = r
	}
	return lastRes, nil
}

func (e *Engine) execStmt(ctx context.Context, sess *Session, stmt sql.Stmt, params []types.Value) (*Result, error) {
	return e.execStmtPlanned(ctx, sess, stmt, nil, e.stableLayoutSeq(), params)
}

// execStmtPlanned executes stmt. cachedPlan, if not nil, was built no earlier than planSeq.
func (e *Engine) execStmtPlanned(ctx context.Context, sess *Session, stmt sql.Stmt, cachedPlan planner.PlanNode, planSeq uint64, params []types.Value) (*Result, error) {
	res, err := e.dispatchStmt(ctx, sess, stmt, cachedPlan, planSeq, params)
	if res != nil {
		res.CommandTag = commandTag(stmt, res)
	}
	return res, err
}

// commandTag returns PostgreSQL's completion tag for stmt. Client drivers parse it, for example
// to report the number of affected rows.
func commandTag(stmt sql.Stmt, res *Result) string {
	switch stmt.(type) {
	case *sql.InsertStmt:
		return fmt.Sprintf("INSERT 0 %d", res.RowsAffected)
	case *sql.UpdateStmt:
		return fmt.Sprintf("UPDATE %d", res.RowsAffected)
	case *sql.DeleteStmt:
		return fmt.Sprintf("DELETE %d", res.RowsAffected)
	case *sql.CopyStmt:
		return fmt.Sprintf("COPY %d", res.RowsAffected)
	case *sql.BeginStmt:
		return "BEGIN"
	case *sql.CommitStmt:
		return "COMMIT"
	case *sql.RollbackStmt:
		return "ROLLBACK"
	case *sql.SavepointStmt:
		return "SAVEPOINT"
	case *sql.ReleaseSavepointStmt:
		return "RELEASE"
	case *sql.SetTransactionStmt, *sql.SetTimeZoneStmt:
		return "SET"
	case *sql.CreateSchemaStmt:
		return "CREATE SCHEMA"
	case *sql.DropSchemaStmt:
		return "DROP SCHEMA"
	case *sql.CreateTableStmt:
		return "CREATE TABLE"
	case *sql.DropTableStmt:
		return "DROP TABLE"
	case *sql.CreateIndexStmt:
		return "CREATE INDEX"
	case *sql.DropIndexStmt:
		return "DROP INDEX"
	case *sql.CreateFunctionStmt:
		return "CREATE FUNCTION"
	case *sql.DropFunctionStmt:
		return "DROP FUNCTION"
	case *sql.AlterTableStmt:
		return "ALTER TABLE"
	case *sql.AnalyzeStmt:
		return "ANALYZE"
	case *sql.VacuumStmt:
		return "VACUUM"
	case *sql.CheckpointStmt:
		return "CHECKPOINT"
	case *sql.ExplainStmt:
		return "EXPLAIN"
	default:
		return fmt.Sprintf("SELECT %d", len(res.Rows))
	}
}

func (e *Engine) dispatchStmt(ctx context.Context, sess *Session, stmt sql.Stmt, cachedPlan planner.PlanNode, planSeq uint64, params []types.Value) (*Result, error) {
	switch s := stmt.(type) {
	case *sql.BeginStmt:
		if sess == nil {
			return nil, fmt.Errorf("BEGIN requires an active session")
		}
		if sess.InTx() {
			return nil, fmt.Errorf("transaction already active")
		}
		iso := sess.defaultIsolation
		if s.Isolation != sql.TxIsolationDefault {
			iso = sqlIsolationToTxn(s.Isolation)
		}
		readOnly := sess.defaultReadOnly
		if s.HasReadOnly {
			readOnly = s.ReadOnly
		}
		sess.tx = e.BeginTxWithOptions(readOnly, iso)
		return &Result{Message: "BEGIN"}, nil

	case *sql.CommitStmt:
		if sess == nil || !sess.InTx() {
			return nil, fmt.Errorf("no active transaction")
		}
		tx := sess.tx
		sess.tx = nil
		if err := e.CommitTx(tx); err != nil {
			return nil, err
		}
		return &Result{Message: "COMMIT"}, nil

	case *sql.RollbackStmt:
		if sess == nil || !sess.InTx() {
			return nil, fmt.Errorf("no active transaction")
		}
		if s.Savepoint != "" {
			if err := sess.tx.RollbackToSavepoint(s.Savepoint); err != nil {
				return nil, err
			}
			return &Result{Message: fmt.Sprintf("ROLLBACK TO SAVEPOINT %s", s.Savepoint)}, nil
		}
		tx := sess.tx
		sess.tx = nil
		_ = e.RollbackTx(tx)
		return &Result{Message: "ROLLBACK"}, nil

	case *sql.SavepointStmt:
		if sess == nil || !sess.InTx() {
			return nil, fmt.Errorf("SAVEPOINT can only be used in transaction blocks")
		}
		sess.tx.Savepoint(s.Name)
		return &Result{Message: fmt.Sprintf("SAVEPOINT %s", s.Name)}, nil

	case *sql.ReleaseSavepointStmt:
		if sess == nil || !sess.InTx() {
			return nil, fmt.Errorf("RELEASE SAVEPOINT can only be used in transaction blocks")
		}
		if err := sess.tx.ReleaseSavepoint(s.Name); err != nil {
			return nil, err
		}
		return &Result{Message: fmt.Sprintf("RELEASE SAVEPOINT %s", s.Name)}, nil

	case *sql.SetTransactionStmt:
		if s.Session {
			if sess == nil {
				return nil, fmt.Errorf("SET SESSION CHARACTERISTICS requires an active session")
			}
			if s.Isolation != sql.TxIsolationDefault {
				sess.defaultIsolation = sqlIsolationToTxn(s.Isolation)
			}
			if s.HasReadOnly {
				sess.defaultReadOnly = s.ReadOnly
			}
			return &Result{Message: "SET SESSION"}, nil
		}
		if sess == nil || !sess.InTx() {
			return nil, fmt.Errorf("SET TRANSACTION can only be used in transaction blocks")
		}
		if sess.tx.HasExecutedStmt {
			return nil, fmt.Errorf("SET TRANSACTION must be called before any query")
		}
		if s.Isolation != sql.TxIsolationDefault {
			sess.tx.Isolation = sqlIsolationToTxn(s.Isolation)
		}
		if s.HasReadOnly {
			sess.tx.ReadOnly = s.ReadOnly
		}
		return &Result{Message: "SET TRANSACTION"}, nil

	case *sql.ShowTransactionIsolationStmt:
		iso := txn.IsolationRepeatableRead
		if sess != nil {
			iso = sess.TxIsolation()
		}
		return &Result{
			Columns: []string{"transaction_isolation"},
			Rows:    []types.Row{{types.TextValue(iso.String())}},
		}, nil

	case *sql.CreateSchemaStmt:
		if sess != nil && sess.InTx() && sess.tx.ReadOnly {
			return nil, txn.ErrReadOnlyTx
		}
		return e.execCreateSchema(s)
	case *sql.DropSchemaStmt:
		if sess != nil && sess.InTx() && sess.tx.ReadOnly {
			return nil, txn.ErrReadOnlyTx
		}
		return e.execDropSchema(s)
	case *sql.CreateTableStmt:
		if sess != nil && sess.InTx() && sess.tx.ReadOnly {
			return nil, txn.ErrReadOnlyTx
		}
		return e.execCreateTable(s, e.effectiveLocation(sess))
	case *sql.DropTableStmt:
		if sess != nil && sess.InTx() && sess.tx.ReadOnly {
			return nil, txn.ErrReadOnlyTx
		}
		return e.execDropTable(s)
	case *sql.CreateIndexStmt:
		if sess != nil && sess.InTx() && sess.tx.ReadOnly {
			return nil, txn.ErrReadOnlyTx
		}
		return e.execCreateIndex(s)
	case *sql.DropIndexStmt:
		if sess != nil && sess.InTx() && sess.tx.ReadOnly {
			return nil, txn.ErrReadOnlyTx
		}
		return e.execDropIndex(s)
	case *sql.CreateFunctionStmt:
		if sess != nil && sess.InTx() && sess.tx.ReadOnly {
			return nil, txn.ErrReadOnlyTx
		}
		return e.execCreateFunction(s, e.effectiveLocation(sess))
	case *sql.DropFunctionStmt:
		if sess != nil && sess.InTx() && sess.tx.ReadOnly {
			return nil, txn.ErrReadOnlyTx
		}
		return e.execDropFunction(s)
	case *sql.AlterTableStmt:
		if sess != nil && sess.InTx() && sess.tx.ReadOnly {
			return nil, txn.ErrReadOnlyTx
		}
		return e.execAlterTable(sess, s, e.effectiveLocation(sess))

	case *sql.SetTimeZoneStmt:
		loc, err := types.LoadTimezone(s.Zone)
		if err != nil {
			return nil, err
		}
		if sess != nil {
			sess.location = loc
		} else {
			e.defaultLoc.Store(loc)
		}
		return &Result{Message: fmt.Sprintf("SET TIME ZONE %s", loc.String())}, nil

	case *sql.ShowTimeZoneStmt:
		loc := e.effectiveLocation(sess)
		return &Result{
			Columns: []string{"TimeZone"},
			Rows:    []types.Row{{types.TextValue(loc.String())}},
		}, nil

	case *sql.SelectStmt:
		return e.stableSchema(planSeq, func(attempt int) (*Result, error) {
			plan := cachedPlan
			if plan == nil || attempt > 0 {
				var err error
				plan, err = planner.New(e.cat).PlanSelect(s)
				if err != nil {
					return nil, err
				}
			}
			return e.execSelectPlan(ctx, sess, plan, params)
		})

	case *sql.InsertStmt:
		loc := e.effectiveLocation(sess)
		if s.OnConflict != nil && (sess == nil || !sess.InTx()) {
			return e.runUpsertAutoCommit(func(tx *txn.Tx) (*Result, error) {
				return e.execInsert(ctx, tx, s, params, loc)
			})
		}
		return e.runWriteTx(sess, func(tx *txn.Tx) (*Result, error) {
			return e.execInsert(ctx, tx, s, params, loc)
		})

	case *sql.UpdateStmt:
		loc := e.effectiveLocation(sess)
		return e.runWriteTx(sess, func(tx *txn.Tx) (*Result, error) {
			return e.execUpdate(ctx, tx, s, params, loc)
		})

	case *sql.DeleteStmt:
		loc := e.effectiveLocation(sess)
		return e.runWriteTx(sess, func(tx *txn.Tx) (*Result, error) {
			return e.execDelete(ctx, tx, s, params, loc)
		})

	case *sql.ExplainStmt:
		return e.execExplain(ctx, sess, s, params)

	case *sql.AnalyzeStmt:
		return e.execAnalyze(s.TableName)

	case *sql.VacuumStmt:
		pruned, err := e.Vacuum()
		if err != nil {
			return nil, err
		}
		return &Result{Message: fmt.Sprintf("VACUUM (reclaimed %d obsolete versions)", pruned)}, nil

	case *sql.CheckpointStmt:
		if err := e.Checkpoint(); err != nil {
			return nil, err
		}
		return &Result{Message: "CHECKPOINT"}, nil

	case *sql.ShowSchemasStmt:
		schemas := e.cat.ListSchemas()
		sort.Strings(schemas)
		rows := make([]types.Row, len(schemas))
		for i, sc := range schemas {
			rows[i] = types.Row{types.TextValue(sc)}
		}
		return &Result{Columns: []string{"schema_name"}, Rows: rows}, nil

	case *sql.ShowTablesStmt:
		tables := e.cat.ListTables()
		sort.Slice(tables, func(i, j int) bool { return tables[i].Name < tables[j].Name })
		rows := make([]types.Row, len(tables))
		for i, td := range tables {
			rows[i] = types.Row{
				types.TextValue(td.Name),
				types.IntValue(int64(len(td.Columns))),
				types.IntValue(int64(len(td.Indexes))),
				types.IntValue(td.EstimatedRows()),
			}
		}
		return &Result{Columns: []string{"table_name", "columns", "indexes", "est_rows"}, Rows: rows}, nil

	case *sql.DescribeStmt:
		td, ok := e.cat.GetTable(s.TableName)
		if !ok {
			return nil, fmt.Errorf("%w: %s", catalog.ErrTableNotFound, s.TableName)
		}
		rows := make([]types.Row, len(td.Columns))
		for i, c := range td.Columns {
			defStr := ""
			if c.DefaultExprSQL != "" {
				defStr = c.DefaultExprSQL
			} else if c.HasDefault {
				defStr = c.DefaultVal.String()
			}
			rows[i] = types.Row{
				types.TextValue(c.Name),
				types.TextValue(c.Type.String()),
				types.BoolValue(!c.NotNull),
				types.BoolValue(c.PrimaryKey),
				types.BoolValue(c.AutoIncrement),
				types.BoolValue(c.Unique),
				types.TextValue(defStr),
			}
		}
		return &Result{
			Columns: []string{"column", "type", "nullable", "primary_key", "auto_increment", "unique", "default"},
			Rows:    rows,
		}, nil

	case *sql.ShowIndexesStmt:
		var rows []types.Row
		tables := e.cat.ListTables()
		sort.Slice(tables, func(i, j int) bool { return tables[i].Name < tables[j].Name })
		for _, td := range tables {
			if s.TableName != "" && catalog.TableKey(td.Name) != catalog.TableKey(s.TableName) {
				continue
			}
			for _, idx := range td.Indexes {
				rows = append(rows, types.Row{
					types.TextValue(idx.Name),
					types.TextValue(td.Name),
					types.TextValue(strings.Join(idx.Columns, ", ")),
					types.BoolValue(idx.Unique),
				})
			}
		}
		return &Result{Columns: []string{"index_name", "table_name", "columns", "unique"}, Rows: rows}, nil

	case *sql.ShowConstraintsStmt:
		var rows []types.Row
		tables := e.cat.ListTables()
		sort.Slice(tables, func(i, j int) bool { return tables[i].Name < tables[j].Name })
		for _, td := range tables {
			if s.TableName != "" && catalog.TableKey(td.Name) != catalog.TableKey(s.TableName) {
				continue
			}
			if !td.HasImplicitRowID && len(td.PKCols) > 0 {
				pkNames := make([]string, len(td.PKCols))
				for i, ci := range td.PKCols {
					pkNames[i] = td.Columns[ci].Name
				}
				rows = append(rows, types.Row{
					types.TextValue(td.Name + "_pkey"),
					types.TextValue(td.Name),
					types.TextValue("PRIMARY KEY"),
					types.TextValue("(" + strings.Join(pkNames, ", ") + ")"),
				})
			}
			for _, idx := range td.Indexes {
				if idx.Unique {
					rows = append(rows, types.Row{
						types.TextValue(idx.Name),
						types.TextValue(td.Name),
						types.TextValue("UNIQUE"),
						types.TextValue("(" + strings.Join(idx.Columns, ", ") + ")"),
					})
				}
			}
			for _, chk := range td.Checks {
				rows = append(rows, types.Row{
					types.TextValue(chk.Name),
					types.TextValue(td.Name),
					types.TextValue("CHECK"),
					types.TextValue("(" + chk.ExprSQL + ")"),
				})
			}
			for _, fk := range td.ForeignKeys {
				def := fmt.Sprintf("(%s) REFERENCES %s(%s) ON DELETE %s ON UPDATE %s",
					strings.Join(fk.Columns, ", "),
					fk.RefTable,
					strings.Join(fk.RefColumns, ", "),
					fk.OnDelete.String(),
					fk.OnUpdate.String(),
				)
				rows = append(rows, types.Row{
					types.TextValue(fk.Name),
					types.TextValue(td.Name),
					types.TextValue("FOREIGN KEY"),
					types.TextValue(def),
				})
			}
		}
		return &Result{Columns: []string{"constraint_name", "table_name", "type", "definition"}, Rows: rows}, nil

	case *sql.ShowFunctionsStmt:
		return e.execShowFunctions(), nil

	case *sql.CopyStmt:
		return e.execCopy(ctx, sess, s, params)

	default:
		return nil, fmt.Errorf("unsupported statement %T", stmt)
	}
}

func sqlIsolationToTxn(iso sql.TxIsolationLevel) txn.IsolationLevel {
	switch iso {
	case sql.TxIsolationReadCommitted:
		return txn.IsolationReadCommitted
	case sql.TxIsolationSerializable:
		return txn.IsolationSerializable
	default:
		return txn.IsolationRepeatableRead
	}
}

func (e *Engine) execSelectPlan(ctx context.Context, sess *Session, plan planner.PlanNode, params []types.Value) (*Result, error) {
	var tx *txn.Tx
	owned := false
	if sess != nil && sess.InTx() {
		tx = sess.tx
		if tx.Isolation == txn.IsolationReadCommitted {
			e.txMgr.RefreshReadTS(tx)
		}
		tx.HasExecutedStmt = true
	} else {
		tx = e.BeginTx(true)
		owned = true
	}
	if owned {
		defer e.txMgr.Finish(tx, true)
	}

	loc := e.effectiveLocation(sess)
	execCtx := executor.NewExecCtx(ctx, tx, e, params)
	execCtx.Location = loc
	cols, rows, err := executor.ExecutePlan(execCtx, plan)
	if err != nil {
		return nil, err
	}
	stampRowsTimezone(rows, loc)
	return &Result{Columns: cols, Rows: rows}, nil
}

func (e *Engine) runWriteTx(sess *Session, fn func(tx *txn.Tx) (*Result, error)) (*Result, error) {
	if sess != nil && sess.InTx() {
		if sess.tx.ReadOnly {
			return nil, txn.ErrReadOnlyTx
		}
		if sess.tx.Isolation == txn.IsolationReadCommitted {
			e.txMgr.RefreshReadTS(sess.tx)
		}
		sess.tx.HasExecutedStmt = true
		snap := sess.tx.SnapshotWrites()
		res, err := e.writeSafely(sess.tx, func() { sess.tx.RestoreWrites(snap) }, fn)
		if err != nil {
			sess.tx.RestoreWrites(snap)
			return nil, err
		}
		return res, nil
	}
	for attempt := 0; ; attempt++ {
		tx := e.BeginTx(false)
		res, err := e.writeSafely(tx, func() { tx.RestoreWrites(txn.WriteSnapshot{}) }, fn)
		if err != nil {
			_ = e.RollbackTx(tx)
		} else {
			err = e.CommitTx(tx)
		}
		if err == nil {
			return res, nil
		}
		if !isSchemaRace(err) || attempt >= maxSchemaRetries {
			return nil, err
		}
	}
}

// runUpsertAutoCommit executes an auto-commit INSERT ... ON CONFLICT statement in READ COMMITTED
// isolation with automatic retry on transient Wait-Die / write-conflict races so concurrent
// callers serialize cleanly without lost updates or spurious conflict errors.
func (e *Engine) runUpsertAutoCommit(fn func(tx *txn.Tx) (*Result, error)) (*Result, error) {
	const maxAttempts = 128
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		tx := e.BeginTxWithOptions(false, txn.IsolationReadCommitted)
		res, err := e.writeSafely(tx, func() { tx.RestoreWrites(txn.WriteSnapshot{}) }, fn)
		if err == nil {
			if cerr := e.CommitTx(tx); cerr == nil {
				return res, nil
			} else {
				err = cerr
			}
		} else {
			_ = e.RollbackTx(tx)
		}
		if errors.Is(err, txn.ErrWriteConflict) || isSchemaRace(err) {
			lastErr = err
			runtime.Gosched()
			if attempt >= 4 {
				d := time.Duration(attempt) * 100 * time.Microsecond
				if d > 2*time.Millisecond {
					d = 2 * time.Millisecond
				}
				time.Sleep(d)
			}
			continue
		}
		return nil, err
	}
	return nil, lastErr
}

func (e *Engine) execExplain(ctx context.Context, sess *Session, stmt *sql.ExplainStmt, params []types.Value) (*Result, error) {
	var plan planner.PlanNode
	var err error
	pl := planner.New(e.cat)
	switch inner := stmt.Stmt.(type) {
	case *sql.SelectStmt:
		plan, err = pl.PlanSelect(inner)
	case *sql.UpdateStmt:
		plan, _, err = pl.PlanTableTarget(inner.TableName, inner.Alias, inner.Where)
	case *sql.DeleteStmt:
		plan, _, err = pl.PlanTableTarget(inner.TableName, inner.Alias, inner.Where)
	default:
		return &Result{
			Columns: []string{"QUERY PLAN"},
			Rows:    []types.Row{{types.TextValue(fmt.Sprintf("%T", inner))}},
		}, nil
	}
	if err != nil {
		return nil, err
	}

	text := planner.Explain(plan)
	if stmt.Analyze {
		start := time.Now()
		res, err := e.execSelectPlan(ctx, sess, plan, params)
		if err != nil {
			return nil, err
		}
		elapsed := time.Since(start)
		text += fmt.Sprintf("\nExecution Time: %v (actual_rows=%d)", elapsed, len(res.Rows))
	}
	lines := strings.Split(text, "\n")
	rows := make([]types.Row, len(lines))
	for i, l := range lines {
		rows[i] = types.Row{types.TextValue(l)}
	}
	return &Result{Columns: []string{"QUERY PLAN"}, Rows: rows}, nil
}

// beginMaintenance excludes DDL and checkpoints, but not commits, until the returned function runs.
func (e *Engine) beginMaintenance() func() {
	e.ddlMu.Lock()
	e.ckptMu.RLock()
	return func() {
		e.ckptMu.RUnlock()
		e.ddlMu.Unlock()
	}
}

// --- Maintenance: ANALYZE, VACUUM, CHECKPOINT, Stats ---

func (e *Engine) execAnalyze(tableName string) (*Result, error) {
	defer e.beginMaintenance()()
	var tables []*catalog.TableDef
	if tableName != "" {
		td, ok := e.cat.GetTable(tableName)
		if !ok {
			return nil, fmt.Errorf("%w: %s", catalog.ErrTableNotFound, tableName)
		}
		tables = []*catalog.TableDef{td}
	} else {
		tables = e.cat.ListTables()
	}

	tx := e.BeginTx(true)
	defer e.txMgr.Finish(tx, true)

	for _, td := range tables {
		allCols := make([]int, len(td.Columns))
		for i := range allCols {
			allCols[i] = i
		}
		it, err := e.ScanTable(tx, td, nil, nil, false, false, allCols, false)
		if err != nil {
			return nil, err
		}
		colStats := make([]catalog.ColumnStats, len(td.Columns))
		distinctSets := make([]map[uint64]struct{}, len(td.Columns))
		for i := range distinctSets {
			distinctSets[i] = make(map[uint64]struct{})
		}

		var rowCount int64
		var entries []executor.ScanEntry
		for {
			entries, err = it.NextBatch(entries, 256)
			if err != nil {
				_ = it.Close()
				return nil, err
			}
			if len(entries) == 0 {
				break
			}
			for _, ent := range entries {
				rowCount++
				for ci, v := range ent.Row {
					if v.IsNull() {
						colStats[ci].NullCount++
						continue
					}
					h := types.HashValue(types.FNVOffset64, v)
					if len(distinctSets[ci]) < 100000 {
						distinctSets[ci][h] = struct{}{}
					}
					if colStats[ci].MinVal.IsNull() || types.Compare(v, colStats[ci].MinVal) < 0 {
						colStats[ci].MinVal = v
					}
					if colStats[ci].MaxVal.IsNull() || types.Compare(v, colStats[ci].MaxVal) > 0 {
						colStats[ci].MaxVal = v
					}
				}
			}
		}
		_ = it.Close()

		for ci := range colStats {
			colStats[ci].NDV = int64(len(distinctSets[ci]))
		}
		if err := e.cat.UpdateStats(td.Name, catalog.TableStats{
			RowCount: rowCount,
			ColStats: colStats,
		}); err != nil {
			return nil, err
		}
	}
	e.planCache.Clear()
	return &Result{Message: fmt.Sprintf("ANALYZE (%d tables)", len(tables))}, nil
}

// Vacuum garbage-collects all dead MVCC versions and obsolete tombstones below MinActiveReadTS.
func (e *Engine) Vacuum() (int64, error) {
	gcWatermark := e.txMgr.MinActiveReadTS()
	var pruned int64

	cleanTree := func(tree *btree.BTree) error {
		cur := tree.NewCursor(false)
		if err := cur.SeekFirst(); err != nil {
			return err
		}
		var batch []btree.KV
		var curLogical []byte
		var seenVisibleAtOrBelowWatermark bool
		var oldVersions [][]byte
		var deadTombstones [][]byte

		for cur.Valid() {
			var err error
			batch, err = cur.NextBatch(batch, 256, nil, false)
			if err != nil {
				return err
			}
			for _, kv := range batch {
				if len(kv.Key) < 8 {
					continue
				}
				logical, ts := types.SplitVersionedKey(kv.Key)
				if curLogical == nil || !bytes.Equal(logical, curLogical) {
					curLogical = append(curLogical[:0], logical...)
					seenVisibleAtOrBelowWatermark = false
					if ts <= gcWatermark {
						seenVisibleAtOrBelowWatermark = true
						// If the very newest version of this key is a tombstone <= gcWatermark,
						// nobody can ever see this key again -> reclaim the tombstone AFTER all
						// strictly older versions beneath it have been deleted!
						if len(kv.Val) == 0 || kv.Val[0] == mvccTombstone {
							deadTombstones = append(deadTombstones, append([]byte(nil), kv.Key...))
						}
					}
					continue
				}
				if seenVisibleAtOrBelowWatermark {
					oldVersions = append(oldVersions, append([]byte(nil), kv.Key...))
				} else if ts <= gcWatermark {
					seenVisibleAtOrBelowWatermark = true
				}
			}
		}
		// Delete strictly older versions FIRST so removing a shadowing tombstone
		// can never transiently resurrect a dead row for concurrent snapshot readers!
		for _, k := range oldVersions {
			if ok, err := tree.Delete(k); err == nil && ok {
				pruned++
			}
		}
		for _, k := range deadTombstones {
			if ok, err := tree.Delete(k); err == nil && ok {
				pruned++
			}
		}
		return nil
	}

	defer e.beginMaintenance()()
	for _, td := range e.cat.ListTables() {
		if tt, ok := e.cat.GetTableTree(td.ID); ok {
			if err := cleanTree(tt); err != nil {
				return pruned, err
			}
		}
		for _, idx := range td.Indexes {
			if it, ok := e.cat.GetIndexTree(idx.ID); ok {
				if err := cleanTree(it); err != nil {
					return pruned, err
				}
			}
		}
	}
	return pruned, nil
}

// Checkpoint atomically flushes all dirty pages, updates catalog roots & alternating MetaPage,
// and truncates the WAL using the crash-safe doublewrite checkpoint file protocol.
func (e *Engine) Checkpoint() error {
	e.ckptMu.Lock()
	defer e.ckptMu.Unlock()

	if err := e.cat.FlushMetadata(); err != nil {
		return err
	}

	e.metaMu.Lock()
	meta := e.meta
	e.metaMu.Unlock()

	nextTID, nextIID := e.cat.NextIDs()
	meta.CatalogRoot = e.cat.RootPageID()
	meta.NextTableID = nextTID
	meta.NextIndexID = nextIID
	meta.NextTxID = e.txMgr.NextTxID()
	meta.CheckpointLSN = e.wal.CurrentLSN()

	newMeta, err := e.bp.Checkpoint(meta, func() error {
		return e.wal.Truncate()
	})
	if err != nil {
		return err
	}

	e.metaMu.Lock()
	e.meta = newMeta
	e.metaMu.Unlock()
	return nil
}

// EngineStats summarizes live runtime metrics for observability.
type EngineStats struct {
	CacheHits    uint64
	CacheMisses  uint64
	CachedPages  int
	DirtyPages   int64
	TotalPages   uint32
	WALSizeBytes int64
	VisibleTS    uint64
	Tables       int
}

func (e *Engine) Stats() EngineStats {
	hits, misses, frames, dirty := e.bp.Stats()
	return EngineStats{
		CacheHits:    hits,
		CacheMisses:  misses,
		CachedPages:  frames,
		DirtyPages:   dirty,
		TotalPages:   e.bp.TotalPages(),
		WALSizeBytes: e.wal.SizeBytes(),
		VisibleTS:    e.txMgr.VisibleTS(),
		Tables:       len(e.cat.ListTables()),
	}
}
