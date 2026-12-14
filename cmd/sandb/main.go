package main

import (
	"bufio"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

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
		if !runAndPrint(db, nil, *execSQL, formatMode) {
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
		if !runAndPrint(db, nil, string(data), formatMode) {
			os.Exit(1)
		}
		return
	}

	runREPL(db, *dbPath, formatMode)
}

func runREPL(db *sandb.DB, dbPath, mode string) {
	fmt.Printf("sandb interactive SQL shell (db=%s, mode=%s)\n", dbPath, mode)
	fmt.Println("Type SQL statements terminated by ';', or .help for commands.")

	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)

	var activeTx *sandb.Tx
	var buf strings.Builder

	for {
		if buf.Len() == 0 {
			if activeTx != nil {
				fmt.Print("sandb(tx)> ")
			} else {
				fmt.Print("sandb> ")
			}
		} else {
			fmt.Print("   ...> ")
		}

		if !scanner.Scan() {
			fmt.Println()
			break
		}
		line := strings.TrimSpace(scanner.Text())
		if buf.Len() == 0 && line == "" {
			continue
		}

		// Handle REPL dot-commands
		if buf.Len() == 0 && strings.HasPrefix(line, ".") {
			fields := strings.Fields(line)
			switch strings.ToLower(fields[0]) {
			case ".quit", ".exit", ".q":
				if activeTx != nil {
					_ = activeTx.Rollback()
				}
				return
			case ".help":
				fmt.Println("Commands: .tables | .schema <table> | .indexes [table] | .constraints [table] | .mode table|json|json-pretty|jsonl|csv | .export json|csv <table|*> <path> | .stats | .checkpoint | .vacuum | .quit")
			case ".mode":
				if len(fields) < 2 {
					fmt.Printf("Current mode: %s (options: table, json, json-pretty, jsonl, csv)\n", mode)
				} else {
					m := strings.ToLower(fields[1])
					switch m {
					case "table", "json", "json-pretty", "jsonl", "csv":
						mode = m
						fmt.Printf("Output mode set to %s\n", mode)
					default:
						fmt.Printf("Unknown mode %q (use table, json, json-pretty, jsonl, csv)\n", fields[1])
					}
				}
			case ".export":
				if len(fields) < 4 {
					fmt.Println("Usage: .export json <table|*> <file>  |  .export csv <table|*> <file_or_dir>")
				} else {
					fmtKind := strings.ToLower(fields[1])
					target := fields[2]
					dest := fields[3]
					if fmtKind == "json" && target == "*" {
						f, err := os.Create(dest)
						if err != nil {
							fmt.Printf("Error: %v\n", err)
						} else {
							err = db.ExportJSON(f, true)
							_ = f.Close()
							if err != nil {
								fmt.Printf("Error: %v\n", err)
							} else {
								fmt.Printf("Exported full database JSON to %s\n", dest)
							}
						}
					} else if fmtKind == "csv" && target == "*" {
						n, err := db.ExportCSVDir(dest)
						if err != nil {
							fmt.Printf("Error: %v\n", err)
						} else {
							fmt.Printf("Exported %d tables as CSV to %s\n", n, dest)
						}
					} else if fmtKind == "json" || fmtKind == "jsonl" || fmtKind == "csv" {
						runAndPrint(db, activeTx, fmt.Sprintf("COPY %s TO '%s' WITH (FORMAT %s)", target, dest, fmtKind), "table")
					} else {
						fmt.Printf("Unsupported export format %q (use json, jsonl, csv)\n", fmtKind)
					}
				}
			case ".tables":
				runAndPrint(db, activeTx, "SHOW TABLES", mode)
			case ".schema":
				if len(fields) < 2 {
					fmt.Println("Usage: .schema <table>")
				} else {
					runAndPrint(db, activeTx, "DESCRIBE "+fields[1], mode)
				}
			case ".indexes":
				if len(fields) >= 2 {
					runAndPrint(db, activeTx, "SHOW INDEXES FROM "+fields[1], mode)
				} else {
					runAndPrint(db, activeTx, "SHOW INDEXES", mode)
				}
			case ".constraints":
				if len(fields) >= 2 {
					runAndPrint(db, activeTx, "SHOW CONSTRAINTS FROM "+fields[1], mode)
				} else {
					runAndPrint(db, activeTx, "SHOW CONSTRAINTS", mode)
				}
			case ".stats":
				st := db.Stats()
				fmt.Printf("CacheHits=%d CacheMisses=%d CachedPages=%d DirtyPages=%d TotalPages=%d WAL=%dB VisibleTS=%d Tables=%d\n",
					st.CacheHits, st.CacheMisses, st.CachedPages, st.DirtyPages, st.TotalPages, st.WALSizeBytes, st.VisibleTS, st.Tables)
			case ".checkpoint":
				if err := db.Checkpoint(); err != nil {
					fmt.Printf("Error: %v\n", err)
				} else {
					fmt.Println("CHECKPOINT OK")
				}
			case ".vacuum":
				n, err := db.Vacuum()
				if err != nil {
					fmt.Printf("Error: %v\n", err)
				} else {
					fmt.Printf("VACUUM OK (reclaimed %d versions)\n", n)
				}
			default:
				fmt.Printf("Unknown command %q (try .help)\n", fields[0])
			}
			continue
		}

		if buf.Len() > 0 {
			buf.WriteByte(' ')
		}
		buf.WriteString(line)

		if !strings.HasSuffix(line, ";") {
			continue
		}

		query := strings.TrimSpace(buf.String())
		buf.Reset()

		upper := strings.ToUpper(strings.TrimSuffix(query, ";"))
		upper = strings.TrimSpace(upper)
		if upper == "BEGIN" || upper == "BEGIN TRANSACTION" {
			if activeTx != nil {
				fmt.Println("Error: transaction already active")
				continue
			}
			tx, err := db.Begin()
			if err != nil {
				fmt.Printf("Error: %v\n", err)
			} else {
				activeTx = tx
				fmt.Println("BEGIN")
			}
			continue
		}
		if upper == "COMMIT" || upper == "COMMIT TRANSACTION" {
			if activeTx == nil {
				fmt.Println("Error: no active transaction")
				continue
			}
			err := activeTx.Commit()
			activeTx = nil
			if err != nil {
				fmt.Printf("Error: %v\n", err)
			} else {
				fmt.Println("COMMIT")
			}
			continue
		}
		if upper == "ROLLBACK" || upper == "ROLLBACK TRANSACTION" {
			if activeTx == nil {
				fmt.Println("Error: no active transaction")
				continue
			}
			_ = activeTx.Rollback()
			activeTx = nil
			fmt.Println("ROLLBACK")
			continue
		}

		runAndPrint(db, activeTx, query, mode)
	}
}

func runAndPrint(db *sandb.DB, tx *sandb.Tx, query, mode string) bool {
	start := time.Now()
	var res *sandb.Result
	var err error
	if tx != nil {
		res, err = tx.Exec(query)
	} else {
		res, err = db.Exec(query)
	}
	elapsed := time.Since(start)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		return false
	}
	if len(res.Columns) > 0 {
		switch mode {
		case "json":
			if err := res.WriteJSON(os.Stdout); err != nil {
				fmt.Fprintf(os.Stderr, "Error: %v\n", err)
				return false
			}
		case "json-pretty":
			if err := res.WriteJSONIndent(os.Stdout); err != nil {
				fmt.Fprintf(os.Stderr, "Error: %v\n", err)
				return false
			}
		case "jsonl":
			if err := res.WriteJSONLines(os.Stdout); err != nil {
				fmt.Fprintf(os.Stderr, "Error: %v\n", err)
				return false
			}
		case "csv":
			if err := res.WriteCSV(os.Stdout); err != nil {
				fmt.Fprintf(os.Stderr, "Error: %v\n", err)
				return false
			}
		default:
			printTable(res.Columns, res.Rows)
			fmt.Printf("(%d rows, %v)\n", len(res.Rows), elapsed.Round(time.Microsecond))
		}
	} else if res.Message != "" {
		fmt.Printf("%s (%v)\n", res.Message, elapsed.Round(time.Microsecond))
	} else {
		fmt.Printf("OK (%d rows affected, %v)\n", res.RowsAffected, elapsed.Round(time.Microsecond))
	}
	return true
}

func printTable(cols []string, rows []sandb.Row) {
	widths := make([]int, len(cols))
	for i, c := range cols {
		widths[i] = len(c)
	}
	strRows := make([][]string, len(rows))
	for ri, r := range rows {
		sr := make([]string, len(cols))
		for ci := range cols {
			var s string
			if ci < len(r) {
				s = r[ci].String()
			}
			sr[ci] = s
			if len(s) > widths[ci] {
				widths[ci] = len(s)
			}
		}
		strRows[ri] = sr
	}

	sep := "+"
	for _, w := range widths {
		sep += strings.Repeat("-", w+2) + "+"
	}
	fmt.Println(sep)
	fmt.Print("|")
	for i, c := range cols {
		fmt.Printf(" %-*s |", widths[i], c)
	}
	fmt.Println()
	fmt.Println(sep)
	for _, sr := range strRows {
		fmt.Print("|")
		for i, s := range sr {
			fmt.Printf(" %-*s |", widths[i], s)
		}
		fmt.Println()
	}
	fmt.Println(sep)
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
