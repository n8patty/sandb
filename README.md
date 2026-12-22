# sandb

A high-performance, ACID-compliant relational database written in pure Go (**Go 1.22**, zero external module dependencies).

## Key Features & Architecture

- **Storage Engine (`internal/storage`)**
  - **8 KB Slotted Pages** with hardware-accelerated **CRC32C (Castagnoli)** checksums, in-page compaction, and overflow chains for arbitrarily large `TEXT`/`BLOB` values.
  - **Alternating Superblock MetaPages** (Page 0 / Page 1) with monotonic generation numbers for atomic durable root updates.
  - **Sharded Buffer Pool** (64 shards) with lock-reduced cache hits, per-frame RWMutex latches, Clock-Sweep clean-page eviction, and crash-safe **Doublewrite Checkpointing** (`.ckpt`).
  - **Write-Ahead Log (WAL) with Group Commit** coalescing concurrent committing goroutines into single `write` + `fsync` syscalls, plus torn-tail crash recovery.
  - Supports both persistent disk-backed databases and pure in-memory (`:memory:`) databases.

- **B+Tree Engine (`internal/btree`)**
  - Order-preserving, self-delimiting composite key encoding (`ASC`/`DESC` per column, `NULL`, `BOOLEAN`, `INTEGER`, `FLOAT`, `TEXT`, `BLOB`, `TIMESTAMP`, `TIMESTAMPTZ`).
  - Doubly-linked leaf pages for fast forward and reverse range scans.
  - Optimistic write-generation cursors so long scans never starve concurrent writers.
  - Automatic empty-leaf unlinking and internal root collapse on deletion.

- **MVCC Transactions & Concurrency (`internal/txn`, `internal/engine`)**
  - **Snapshot Isolation**: Readers never block writers; writers never block readers.
  - **First-Committer-Wins** write-write conflict detection with sharded row-level write locks.
  - Per-transaction ordered write buffers for instant read-your-own-writes and O(1) rollback with zero B+Tree pollution.
  - Inline eager MVCC garbage collection plus explicit `VACUUM` reclamation.

- **SQL Frontend & Cost-Based Optimizer (`internal/sql`, `internal/planner`, `internal/executor`)**
  - Hand-written SQL lexer and recursive-descent + Pratt expression parser.
  - Full DDL (`CREATE/DROP TABLE [CASCADE|RESTRICT]`, `CREATE/DROP [UNIQUE] INDEX`, `ALTER TABLE ADD COLUMN / DROP [COLUMN] [IF EXISTS] ... [CASCADE|RESTRICT] / ADD CONSTRAINT / DROP CONSTRAINT / RENAME TO`), full relational constraints (**auto-incrementing primary keys** via `AUTO_INCREMENT`, `SERIAL`/`BIGSERIAL`/`SMALLSERIAL`, and `GENERATED ALWAYS|BY DEFAULT AS IDENTITY`; single & composite named **`UNIQUE`** constraints; inline & multi-column PostgreSQL-style **`CHECK`** constraints with 3-valued `NULL` semantics; inline, composite & self-referencing **`FOREIGN KEY`** constraints with `ON DELETE`/`ON UPDATE` `NO ACTION`/`RESTRICT`/`CASCADE`/`SET NULL`/`SET DEFAULT` and `DROP TABLE` dependency protection), **Timezone support** (`TIMESTAMPTZ` / `TIMESTAMP WITH TIME ZONE`, `TIMESTAMP WITHOUT TIME ZONE`, IANA tzdata & fixed offsets, `SET TIME ZONE`, `SHOW TIME ZONE`, `AT TIME ZONE`, `TIMEZONE()`, `EXTRACT`, `DATE_TRUNC`, `TO_TIMESTAMP`, `CURRENT_TIMESTAMP`), DML (`INSERT ... VALUES/SELECT/RETURNING`, `VALUES (DEFAULT, ...)`, `UPDATE ... RETURNING`, `DELETE ... RETURNING`), and DQL (`WITH` CTEs, `INNER`/`LEFT`/`RIGHT`/`FULL`/`CROSS` joins, `GROUP BY`, `HAVING`, `ORDER BY`, `LIMIT`/`OFFSET`, `DISTINCT`, `UNION [ALL]`/`INTERSECT`/`EXCEPT`, correlated `EXISTS`/`IN`/scalar subqueries, `CASE`, `CAST`, `EXPLAIN [ANALYZE]`, `ANALYZE`, `VACUUM`, `CHECKPOINT`, `SHOW TABLES/INDEXES/CONSTRAINTS/TIME ZONE`).
  - **Cost-Based Optimizer**: Constant folding, predicate pushdown, column projection pushdown (late materialization), Primary Key point lookups & range scans, Secondary & **Covering Index** scans, index-ordered `ORDER BY` sort elimination, **Hash Join** (automatic build-side selection), **Index Nested Loop Join**, **Top-N Heap Sort** (`O(N log K)`), and thread-safe immutable query plan caching.
  - **Batched Pull Executor** (256-row batches) with compact 32-byte unboxed `Value` representation and zero-map integer-indexed column evaluation.

- **Access Interfaces & Serialization (`pkg/sandb`, `cmd/sandb`, `cmd/sandb-tui`, `internal/tui`)**
  - Direct embedded Go API (`sandb.Open`, `Exec`, `Query`, `Prepare`, `Begin`, `NewSession`) plus JSON, JSON Lines (NDJSON), and RFC 4180 CSV serialization (`Result.ToJSON`, `Result.WriteJSON`, `Result.ToJSONLines`, `Result.ToCSV`, `DB.ExportTableJSON`, `DB.ExportTableCSV`, `DB.ExportJSON`, `DB.ExportCSVDir`).
  - PostgreSQL-style SQL `COPY <table|(SELECT ...)> TO '<file>'|STDOUT WITH (FORMAT csv|json|jsonl, HEADER true|false, DELIMITER ',', PRETTY true|false)`.
  - Standard Go `database/sql/driver` (`import _ "sandb/pkg/sandb"`).
  - **PostgreSQL v3 Wire Protocol** TCP server (`-listen :5432`, compatible with `psql` and standard PG clients).
  - **Full-Screen Terminal UI (`-tui` or standalone `sandb-tui`)**: Pure-Go zero-dependency TUI featuring a flicker-free double-buffered ANSI diff renderer (synchronized output), SGR mouse & keyboard navigation, resizable Query Editor / Results / Schema panes (drag borders or `Ctrl/Alt+↑↓`, `Alt+←→`, `+`/`-`, `[`/`]`), Vim-style pane switching (`Ctrl-W` then `h`/`j`/`k`/`l`/`w`/`p`; `Ctrl-W c` closes a query tab), horizontal results scrolling (tilt wheel, trackpad or `Shift`+wheel), collapsible/filterable Schema Explorer with `PK`/`FK`/`UQ` badges, multi-tab **Vim-modal** SQL Editor (Normal/Insert/Visual/V-Line modes, motions, operators, text objects like `ci'`/`di(`/ `ciw`, undo/redo, dot-repeat `.`, in-buffer search `/`, Vim regex replace `:%s/old/new/gc` with ranges & confirmation, `F8` to execute, live syntax highlighting, bracketed paste & alias-aware schema autocomplete), virtualized 100k+ row Results Grid with sticky headers, in-place column sorting, live filtering, `EXPLAIN`/JSON tabs, Row Inspector modal, persistent History search (`F3`/`Ctrl-H`), Timezone switcher (`F4`), Export modal (`Ctrl-S`), and non-blocking async query execution with `Esc`/`Ctrl-C` cancellation.
  - Full-featured interactive SQL REPL (pure Go raw terminal line editor with **Up/Down** persistent history in `~/.sandb_history`, **Left/Right/Home/End/word** editing, **Ctrl-R** reverse incremental search, **Tab** schema-aware autocompletion for SQL keywords/tables/columns/commands, Unicode box-drawing tables with color & right-aligned numbers, `psql`-style `\dt`/`\d`/`\di`/`\dc`/`\q` shortcuts, `.mode`, `.export`, and `.tui`), batch `-format` / `-export-json` / `-export-csv-dir` flags, and built-in benchmark runner.

## Quick Start

### Build (Go 1.22+, zero external dependencies)
```bash
go build -o sandb ./cmd/sandb
go build -o sandb-tui ./cmd/sandb-tui
```

### Interactive Terminal UI (TUI)
```bash
# Launch via standalone binary or -tui flag (or run .tui inside the REPL)
./sandb-tui hitachi_storage.sdb
./sandb -db hitachi_storage.sdb -tui
```

A database file can be open in only one process at a time. While the TUI, shell or server has it open, other `sandb` commands on that file stop with an error and change nothing.

### Interactive SQL Shell
```bash
./sandb -db myapp.sdb
```
```sql
CREATE TABLE users (
    id BIGSERIAL PRIMARY KEY,
    email TEXT NOT NULL CONSTRAINT uq_users_email UNIQUE CHECK (email LIKE '%@%.%'),
    department TEXT NOT NULL CHECK (department IN ('eng', 'ops', 'finance')),
    salary DOUBLE PRECISION NOT NULL CHECK (salary > 0),
    bonus DOUBLE PRECISION NOT NULL DEFAULT 0,
    CONSTRAINT chk_bonus_cap CHECK (bonus >= 0 AND bonus <= salary)
);
CREATE INDEX idx_dept_salary ON users (department, salary DESC);

INSERT INTO users (email, department, salary)
VALUES ('alice@corp.io', 'eng', 185000), ('bob@corp.io', 'eng', 165000)
RETURNING id, email;

SHOW CONSTRAINTS FROM users;
EXPLAIN SELECT id, salary FROM users WHERE department = 'eng' ORDER BY salary DESC LIMIT 10;
```

### JSON & CSV Serialization / Export
```bash
# Query directly to JSON, JSONL (NDJSON), or CSV
./sandb -db myapp.sdb -format json-pretty -c "SELECT * FROM users"
./sandb -db myapp.sdb -format csv -c "SELECT id, email, salary FROM users" > users.csv
./sandb -db myapp.sdb -format jsonl -c "SELECT * FROM users"

# Full database snapshot exports
./sandb -db myapp.sdb -export-json snapshot.json
./sandb -db myapp.sdb -export-csv-dir ./csv_export
```
```sql
-- PostgreSQL-style COPY TO directly inside SQL
COPY users TO 'users.csv' WITH (FORMAT csv, HEADER true);
COPY (SELECT id, email FROM users WHERE salary > 150000) TO 'top_users.json' WITH (FORMAT json, PRETTY true);
COPY users TO STDOUT WITH (FORMAT jsonl);
```

### PostgreSQL Wire Server Mode
```bash
./sandb -db myapp.sdb -listen :5432
```

### Built-in Performance Benchmark
```bash
./sandb -bench
```

### Embedded Go Usage
```go
db, err := sandb.Open("myapp.sdb")
if err != nil {
    log.Fatal(err)
}
defer db.Close()

_, err = db.Exec(`CREATE TABLE kv (k INTEGER PRIMARY KEY, v TEXT)`)
stmt, _ := db.Prepare(`INSERT INTO kv VALUES ($1, $2)`)
_, _ = stmt.Exec(1, "hello")

res, _ := db.Query(`SELECT v FROM kv WHERE k = $1`, 1)
fmt.Println(res.Rows[0][0].AsText())
```

### Standard `database/sql` Driver Usage
```go
import (
    "database/sql"
    _ "sandb/pkg/sandb"
)

db, err := sql.Open("sandb", "myapp.sdb?sync=full")
```

## Running Tests & Benchmarks
```bash
go test -race ./...
go test -bench=. -benchmem ./pkg/sandb
```
