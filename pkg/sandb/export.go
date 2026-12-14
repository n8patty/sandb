package sandb

import (
	"bytes"
	"context"
	"fmt"
	"io"

	"sandb/internal/engine"
)

// WriteJSON serializes query result rows as a compact JSON array of objects,
// preserving exact SQL column order.
func (r *Result) WriteJSON(w io.Writer) error {
	return engine.WriteRowsJSON(w, r.Columns, r.Rows, false)
}

// WriteJSONIndent serializes query result rows as a pretty-printed JSON array of objects.
func (r *Result) WriteJSONIndent(w io.Writer) error {
	return engine.WriteRowsJSON(w, r.Columns, r.Rows, true)
}

// ToJSON returns the query result serialized as a compact JSON byte slice.
func (r *Result) ToJSON() ([]byte, error) {
	var buf bytes.Buffer
	if err := r.WriteJSON(&buf); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// ToJSONIndent returns the query result serialized as pretty-printed JSON bytes.
func (r *Result) ToJSONIndent() ([]byte, error) {
	var buf bytes.Buffer
	if err := r.WriteJSONIndent(&buf); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// WriteJSONLines serializes each query result row as a compact JSON object on its own line (NDJSON).
func (r *Result) WriteJSONLines(w io.Writer) error {
	return engine.WriteRowsJSONLines(w, r.Columns, r.Rows)
}

// ToJSONLines returns the query result serialized as newline-delimited JSON bytes.
func (r *Result) ToJSONLines() ([]byte, error) {
	var buf bytes.Buffer
	if err := r.WriteJSONLines(&buf); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// WriteCSV serializes query result rows as RFC 4180 CSV with a header row.
func (r *Result) WriteCSV(w io.Writer) error {
	return engine.WriteRowsCSV(w, r.Columns, r.Rows, true, ',')
}

// WriteCSVWithOptions serializes query result rows as CSV with custom header and delimiter settings.
func (r *Result) WriteCSVWithOptions(w io.Writer, header bool, delimiter rune) error {
	return engine.WriteRowsCSV(w, r.Columns, r.Rows, header, delimiter)
}

// ToCSV returns the query result serialized as RFC 4180 CSV bytes with a header row.
func (r *Result) ToCSV() ([]byte, error) {
	var buf bytes.Buffer
	if err := r.WriteCSV(&buf); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// ExportTableJSON writes all visible rows of tableName as JSON (compact or pretty-printed).
func (db *DB) ExportTableJSON(tableName string, w io.Writer, pretty bool) error {
	res, err := db.Query(fmt.Sprintf(`SELECT * FROM "%s"`, tableName))
	if err != nil {
		return err
	}
	if pretty {
		return res.WriteJSONIndent(w)
	}
	return res.WriteJSON(w)
}

// ExportTableJSONLines writes all visible rows of tableName as newline-delimited JSON (NDJSON).
func (db *DB) ExportTableJSONLines(tableName string, w io.Writer) error {
	res, err := db.Query(fmt.Sprintf(`SELECT * FROM "%s"`, tableName))
	if err != nil {
		return err
	}
	return res.WriteJSONLines(w)
}

// ExportTableCSV writes all visible rows of tableName as RFC 4180 CSV with a header row.
func (db *DB) ExportTableCSV(tableName string, w io.Writer) error {
	res, err := db.Query(fmt.Sprintf(`SELECT * FROM "%s"`, tableName))
	if err != nil {
		return err
	}
	return res.WriteCSV(w)
}

// ExportJSON writes a consistent MVCC snapshot of all tables in the database as JSON.
func (db *DB) ExportJSON(w io.Writer, pretty bool) error {
	return db.eng.ExportDatabaseJSON(context.Background(), w, pretty)
}

// ExportCSVDir writes a consistent MVCC snapshot of every table in the database to <dir>/<table>.csv.
func (db *DB) ExportCSVDir(dir string) (int, error) {
	return db.eng.ExportDatabaseCSVDir(context.Background(), dir)
}
