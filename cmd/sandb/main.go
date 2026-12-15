package main

import (
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"sandb/internal/tui"
	"sandb/pkg/sandb"
)

func main() {
	dbPath := flag.String("db", ":memory:", "Database file path (or :memory:)")
	cacheMB := flag.Int("cache-mb", 64, "Buffer pool cache size in MB")
	syncMode := flag.String("sync", "full", "WAL sync mode: full, normal, off")
	execSQL := flag.String("c", "", "Execute a SQL command and exit")
	scriptFile := flag.String("f", "", "Execute SQL statements from file and exit")
	outFormat := flag.String("format", "table", "Output format: table, json, json-pretty, jsonl, csv")
	exportJSON := flag.String("export-json", "", "Export entire database snapshot to JSON file (use '-' for stdout)")
	exportCSVDir := flag.String("export-csv-dir", "", "Export all tables in database as CSV files into directory")
	listenAddr := flag.String("listen", "", "Listen address for PostgreSQL wire protocol server (e.g. :5432)")
	launchTUI := flag.Bool("tui", false, "Launch interactive full-screen Terminal UI (TUI)")
	runBench := flag.Bool("bench", false, "Run built-in OLTP & analytical benchmark suite")
	flag.Parse()

	formatMode := strings.ToLower(strings.TrimSpace(*outFormat))
	switch formatMode {
	case "table", "json", "json-pretty", "jsonl", "csv":
	default:
		fmt.Fprintf(os.Stderr, "invalid -format %q (use table, json, json-pretty, jsonl, csv)\n", *outFormat)
		os.Exit(1)
	}

	var sm sandb.SyncMode
	switch strings.ToLower(*syncMode) {
	case "full":
		sm = sandb.SyncFull
	case "normal":
		sm = sandb.SyncNormal
	case "off":
		sm = sandb.SyncOff
	default:
		fmt.Fprintf(os.Stderr, "invalid -sync mode %q (use full, normal, off)\n", *syncMode)
		os.Exit(1)
	}

	db, err := sandb.Open(*dbPath,
		sandb.WithBufferPoolMB(*cacheMB),
		sandb.WithSyncMode(sm),
	)
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to open database: %v\n", err)
		os.Exit(1)
	}
	defer db.Close()

	if *runBench {
		runBenchmarkSuite(db)
		return
	}

	if *listenAddr != "" {
		srv, err := db.ListenAndServePG(*listenAddr)
		if err != nil {
			fmt.Fprintf(os.Stderr, "failed to start server: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("sandb PostgreSQL wire server listening on %s (db=%s, cache=%dMB)\n", srv.Addr(), *dbPath, *cacheMB)
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
		<-sig
		fmt.Println("\nShutting down cleanly...")
		_ = srv.Close()
		return
	}

	if *exportJSON != "" {
		if *exportJSON == "-" {
			if err := db.ExportJSON(os.Stdout, true); err != nil {
				fmt.Fprintf(os.Stderr, "export json failed: %v\n", err)
				os.Exit(1)
			}
			return
		}
		f, err := os.Create(*exportJSON)
		if err != nil {
			fmt.Fprintf(os.Stderr, "failed to create %s: %v\n", *exportJSON, err)
			os.Exit(1)
		}
		if err := db.ExportJSON(f, true); err != nil {
			_ = f.Close()
			fmt.Fprintf(os.Stderr, "export json failed: %v\n", err)
			os.Exit(1)
		}
		_ = f.Close()
		fmt.Printf("Exported full database JSON snapshot to %s\n", *exportJSON)
		return
	}

	if *exportCSVDir != "" {
		n, err := db.ExportCSVDir(*exportCSVDir)
		if err != nil {
			fmt.Fprintf(os.Stderr, "export csv dir failed: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("Exported %d tables as CSV to %s\n", n, *exportCSVDir)
		return
	}

	if *execSQL != "" {
		cfg := &replConfig{mode: formatMode, timing: true, nullDisp: "NULL"}
		if !runAndPrintCfg(db, nil, *execSQL, cfg) {
			os.Exit(1)
		}
		return
	}

	if *scriptFile != "" {
		data, err := os.ReadFile(*scriptFile)
		if err != nil {
			fmt.Fprintf(os.Stderr, "failed to read script: %v\n", err)
			os.Exit(1)
		}
		cfg := &replConfig{mode: formatMode, timing: true, nullDisp: "NULL"}
		if !runAndPrintCfg(db, nil, string(data), cfg) {
			os.Exit(1)
		}
		return
	}

	if *launchTUI {
		if err := tui.Run(db, *dbPath); err != nil {
			fmt.Fprintf(os.Stderr, "tui error: %v\n", err)
			os.Exit(1)
		}
		return
	}

	runREPL(db, *dbPath, formatMode)
}

func runBenchmarkSuite(db *sandb.DB) {
	fmt.Println("=== sandb Performance Benchmark Suite ===")
	_, err := db.Exec(`
		CREATE TABLE users (
			id INTEGER PRIMARY KEY,
			email TEXT NOT NULL UNIQUE,
			department TEXT NOT NULL,
			age INTEGER NOT NULL,
			salary DOUBLE PRECISION NOT NULL
		);
		CREATE INDEX idx_users_dept ON users (department, salary DESC);
		CREATE TABLE orders (
			id INTEGER PRIMARY KEY,
			user_id INTEGER NOT NULL,
			amount DOUBLE PRECISION NOT NULL,
			status TEXT NOT NULL
		);
		CREATE INDEX idx_orders_user ON orders (user_id);
	`)
	if err != nil {
		fmt.Fprintf(os.Stderr, "setup failed: %v\n", err)
		os.Exit(1)
	}

	const numUsers = 50000
	const numOrders = 100000
	depts := []string{"engineering", "sales", "finance", "ops", "research", "design", "legal", "support"}

	// 1. Bulk transactional INSERT
	t0 := time.Now()
	insUser, _ := db.Prepare("INSERT INTO users (id, email, department, age, salary) VALUES ($1, $2, $3, $4, $5)")
	tx, _ := db.Begin()
	for i := 1; i <= numUsers; i++ {
		if _, err := tx.ExecPrepared(nil, insUser, i, fmt.Sprintf("user%d@example.com", i), depts[i%len(depts)], 20+(i%45), float64(60000+(i%120)*1000)); err != nil {
			panic(err)
		}
		if i%5000 == 0 {
			_ = tx.Commit()
			tx, _ = db.Begin()
		}
	}
	_ = tx.Commit()
	d1 := time.Since(t0)
	fmt.Printf("1. Bulk INSERT %d users (with PK + UNIQUE + composite index): %v (%.0f rows/sec)\n",
		numUsers, d1.Round(time.Millisecond), float64(numUsers)/d1.Seconds())

	t0 = time.Now()
	insOrder, _ := db.Prepare("INSERT INTO orders (id, user_id, amount, status) VALUES ($1, $2, $3, $4)")
	tx, _ = db.Begin()
	statuses := []string{"paid", "pending", "shipped", "refunded"}
	for i := 1; i <= numOrders; i++ {
		if _, err := tx.ExecPrepared(nil, insOrder, i, 1+((i*13)%numUsers), float64(10+(i%500)), statuses[(i+(i/4))%len(statuses)]); err != nil {
			panic(err)
		}
		if i%10000 == 0 {
			_ = tx.Commit()
			tx, _ = db.Begin()
		}
	}
	_ = tx.Commit()
	d2 := time.Since(t0)
	fmt.Printf("2. Bulk INSERT %d orders (with PK + secondary index): %v (%.0f rows/sec)\n",
		numOrders, d2.Round(time.Millisecond), float64(numOrders)/d2.Seconds())

	_, _ = db.Exec("ANALYZE")

	// 3. Primary Key Point Lookups
	pkStmt, _ := db.Prepare("SELECT id, email, salary FROM users WHERE id = $1")
	const pkLookups = 50000
	t0 = time.Now()
	for i := 1; i <= pkLookups; i++ {
		res, err := pkStmt.Query(1 + (i*7919)%numUsers)
		if err != nil || len(res.Rows) != 1 {
			panic(fmt.Sprintf("pk lookup failed: %v", err))
		}
	}
	d3 := time.Since(t0)
	fmt.Printf("3. PK Point Lookups (%d queries): %v (%.0f queries/sec, %v/op)\n",
		pkLookups, d3.Round(time.Millisecond), float64(pkLookups)/d3.Seconds(), d3/pkLookups)

	// 4. Secondary Index Range + Covering Scan
	t0 = time.Now()
	res, err := db.Query("SELECT department, COUNT(*), AVG(salary), MAX(salary) FROM users GROUP BY department ORDER BY AVG(salary) DESC")
	d4 := time.Since(t0)
	if err != nil {
		panic(err)
	}
	fmt.Printf("4. Full Table GROUP BY + Aggregations (%d rows -> %d groups): %v\n", numUsers, len(res.Rows), d4.Round(time.Microsecond))

	// 5. Hash Join across 50k users x 100k orders + Top-N Heap Sort
	t0 = time.Now()
	res, err = db.Query(`
		SELECT u.department, COUNT(*) AS order_cnt, SUM(o.amount) AS revenue
		FROM orders o
		JOIN users u ON o.user_id = u.id
		WHERE o.status = 'paid'
		GROUP BY u.department
		ORDER BY revenue DESC
		LIMIT 5
	`)
	d5 := time.Since(t0)
	if err != nil {
		panic(err)
	}
	fmt.Printf("5. Hash Join (100k orders x 50k users) + GROUP BY + TopN: %v (%d rows)\n", d5.Round(time.Millisecond), len(res.Rows))

	// 6. Top-N Index-Ordered Query
	t0 = time.Now()
	res, err = db.Query("SELECT id, email, salary FROM users WHERE department = 'engineering' ORDER BY salary DESC LIMIT 10")
	d6 := time.Since(t0)
	if err != nil {
		panic(err)
	}
	fmt.Printf("6. Composite Index Scan + Top-10 LIMIT: %v (%d rows)\n", d6.Round(time.Microsecond), len(res.Rows))
}
