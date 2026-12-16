package sandb

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"io"
	"path/filepath"
	"strings"
	"sync"

	"sandb/internal/engine"
	"sandb/internal/types"
)

func init() {
	sql.Register("sandb", &sqlDriver{})
}

type sharedEngine struct {
	eng  *engine.Engine
	refs int
}

var (
	driverMu      sync.Mutex
	sharedEngines = make(map[string]*sharedEngine)
)

type sqlDriver struct{}

func (d *sqlDriver) Open(dsn string) (driver.Conn, error) {
	path, opts := parseDSN(dsn)

	// In-memory DSN gets a shared named engine if name provided (e.g. ":memory:mydb"),
	// or a dedicated engine for plain ":memory:".
	if path == "" || path == ":memory:" {
		eng, err := engine.Open(opts)
		if err != nil {
			return nil, err
		}
		return &sqlConn{eng: eng, sess: engine.NewSession(), dedicated: true}, nil
	}

	absPath := path
	if p, err := filepath.Abs(path); err == nil {
		absPath = p
	}

	driverMu.Lock()
	defer driverMu.Unlock()
	if sh, ok := sharedEngines[absPath]; ok {
		sh.refs++
		return &sqlConn{eng: sh.eng, sess: engine.NewSession(), key: absPath}, nil
	}
	eng, err := engine.Open(opts)
	if err != nil {
		return nil, err
	}
	sharedEngines[absPath] = &sharedEngine{eng: eng, refs: 1}
	return &sqlConn{eng: eng, sess: engine.NewSession(), key: absPath}, nil
}

func parseDSN(dsn string) (string, engine.Options) {
	path := dsn
	var queryStr string
	if idx := strings.IndexByte(dsn, '?'); idx >= 0 {
		path = dsn[:idx]
		queryStr = dsn[idx+1:]
	}
	opts := engine.DefaultOptions(path)
	if queryStr != "" {
		for _, kv := range strings.Split(queryStr, "&") {
			parts := strings.SplitN(kv, "=", 2)
			if len(parts) != 2 {
				continue
			}
			k := strings.ToLower(strings.TrimSpace(parts[0]))
			v := strings.ToLower(strings.TrimSpace(parts[1]))
			if k == "sync" {
				switch v {
				case "full":
					opts.SyncMode = SyncFull
				case "normal":
					opts.SyncMode = SyncNormal
				case "off":
					opts.SyncMode = SyncOff
				}
			}
		}
	}
	return path, opts
}

type sqlConn struct {
	eng       *engine.Engine
	sess      *engine.Session
	key       string
	dedicated bool
	closed    bool
}

func (c *sqlConn) Prepare(query string) (driver.Stmt, error) {
	return c.PrepareContext(context.Background(), query)
}

func (c *sqlConn) PrepareContext(_ context.Context, query string) (driver.Stmt, error) {
	ps, err := c.eng.Prepare(query)
	if err != nil {
		return nil, err
	}
	return &sqlStmt{conn: c, ps: ps}, nil
}

func (c *sqlConn) Close() error {
	if c.closed {
		return nil
	}
	c.closed = true
	c.sess.Close(c.eng)
	if c.dedicated {
		return c.eng.Close()
	}
	driverMu.Lock()
	defer driverMu.Unlock()
	if sh, ok := sharedEngines[c.key]; ok {
		sh.refs--
		if sh.refs <= 0 {
			delete(sharedEngines, c.key)
			return sh.eng.Close()
		}
	}
	return nil
}

func (c *sqlConn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}

func (c *sqlConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	sandbOpts := TxOptions{ReadOnly: opts.ReadOnly}
	switch sql.IsolationLevel(opts.Isolation) {
	case sql.LevelReadUncommitted, sql.LevelReadCommitted:
		sandbOpts.Isolation = LevelReadCommitted
	case sql.LevelSerializable:
		sandbOpts.Isolation = LevelSerializable
	default:
		sandbOpts.Isolation = LevelRepeatableRead
	}
	if _, err := c.eng.Exec(ctx, c.sess, buildBeginSQL(sandbOpts), nil); err != nil {
		return nil, err
	}
	return &sqlTx{conn: c}, nil
}

func (c *sqlConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	params, err := namedArgsToValues(args)
	if err != nil {
		return nil, err
	}
	r, err := c.eng.Exec(ctx, c.sess, query, params)
	if err != nil {
		return nil, err
	}
	return sqlExecResult{lastID: r.LastInsertID, rowsAffected: r.RowsAffected}, nil
}

func (c *sqlConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	params, err := namedArgsToValues(args)
	if err != nil {
		return nil, err
	}
	r, err := c.eng.Exec(ctx, c.sess, query, params)
	if err != nil {
		return nil, err
	}
	return &sqlRows{cols: r.Columns, rows: r.Rows}, nil
}

type sqlTx struct {
	conn *sqlConn
}

func (t *sqlTx) Commit() error {
	_, err := t.conn.eng.Exec(context.Background(), t.conn.sess, "COMMIT", nil)
	return err
}

func (t *sqlTx) Rollback() error {
	_, err := t.conn.eng.Exec(context.Background(), t.conn.sess, "ROLLBACK", nil)
	return err
}

type sqlStmt struct {
	conn *sqlConn
	ps   *engine.PreparedStmt
}

func (s *sqlStmt) Close() error  { return nil }
func (s *sqlStmt) NumInput() int { return -1 }

func (s *sqlStmt) Exec(args []driver.Value) (driver.Result, error) {
	named := make([]driver.NamedValue, len(args))
	for i, v := range args {
		named[i] = driver.NamedValue{Ordinal: i + 1, Value: v}
	}
	return s.ExecContext(context.Background(), named)
}

func (s *sqlStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	params, err := namedArgsToValues(args)
	if err != nil {
		return nil, err
	}
	r, err := s.conn.eng.ExecPrepared(ctx, s.conn.sess, s.ps, params)
	if err != nil {
		return nil, err
	}
	return sqlExecResult{lastID: r.LastInsertID, rowsAffected: r.RowsAffected}, nil
}

func (s *sqlStmt) Query(args []driver.Value) (driver.Rows, error) {
	named := make([]driver.NamedValue, len(args))
	for i, v := range args {
		named[i] = driver.NamedValue{Ordinal: i + 1, Value: v}
	}
	return s.QueryContext(context.Background(), named)
}

func (s *sqlStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	params, err := namedArgsToValues(args)
	if err != nil {
		return nil, err
	}
	r, err := s.conn.eng.ExecPrepared(ctx, s.conn.sess, s.ps, params)
	if err != nil {
		return nil, err
	}
	return &sqlRows{cols: r.Columns, rows: r.Rows}, nil
}

type sqlExecResult struct {
	lastID       int64
	rowsAffected int64
}

func (r sqlExecResult) LastInsertId() (int64, error) { return r.lastID, nil }
func (r sqlExecResult) RowsAffected() (int64, error) { return r.rowsAffected, nil }

type sqlRows struct {
	cols []string
	rows []types.Row
	pos  int
}

func (r *sqlRows) Columns() []string { return r.cols }
func (r *sqlRows) Close() error      { return nil }

func (r *sqlRows) Next(dest []driver.Value) error {
	if r.pos >= len(r.rows) {
		return io.EOF
	}
	row := r.rows[r.pos]
	r.pos++
	for i := range dest {
		if i < len(row) {
			dest[i] = row[i].ToInterface()
		} else {
			dest[i] = nil
		}
	}
	return nil
}

func namedArgsToValues(args []driver.NamedValue) ([]types.Value, error) {
	if len(args) == 0 {
		return nil, nil
	}
	out := make([]types.Value, len(args))
	for i, a := range args {
		v, err := types.FromInterface(a.Value)
		if err != nil {
			return nil, err
		}
		out[i] = v
	}
	return out, nil
}
