package engine

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"time"

	"sandb/internal/sql"
	"sandb/internal/types"
)

// WriteRowsJSON serializes (cols, rows) as a JSON array of objects, preserving exact
// SQL column ordering without intermediate map[string]any allocations.
func WriteRowsJSON(w io.Writer, cols []string, rows []types.Row, pretty bool) error {
	bw := bufio.NewWriterSize(w, 32*1024)
	if len(rows) == 0 {
		if _, err := bw.WriteString("[]\n"); err != nil {
			return err
		}
		return bw.Flush()
	}

	encodedKeys := make([][]byte, len(cols))
	for i, c := range cols {
		b, err := json.Marshal(c)
		if err != nil {
			return err
		}
		encodedKeys[i] = b
	}

	if pretty {
		if _, err := bw.WriteString("[\n"); err != nil {
			return err
		}
	} else {
		if err := bw.WriteByte('['); err != nil {
			return err
		}
	}

	var valBuf []byte
	for ri, row := range rows {
		if ri > 0 {
			if pretty {
				if _, err := bw.WriteString(",\n"); err != nil {
					return err
				}
			} else {
				if err := bw.WriteByte(','); err != nil {
					return err
				}
			}
		}
		if pretty {
			if _, err := bw.WriteString("  {\n"); err != nil {
				return err
			}
		} else {
			if err := bw.WriteByte('{'); err != nil {
				return err
			}
		}
		for ci, keyBytes := range encodedKeys {
			if ci > 0 {
				if pretty {
					if _, err := bw.WriteString(",\n"); err != nil {
						return err
					}
				} else {
					if err := bw.WriteByte(','); err != nil {
						return err
					}
				}
			}
			if pretty {
				if _, err := bw.WriteString("    "); err != nil {
					return err
				}
			}
			if _, err := bw.Write(keyBytes); err != nil {
				return err
			}
			if pretty {
				if _, err := bw.WriteString(": "); err != nil {
					return err
				}
			} else {
				if err := bw.WriteByte(':'); err != nil {
					return err
				}
			}
			var v types.Value
			if ci < len(row) {
				v = row[ci]
			}
			valBuf = appendJSONValue(valBuf[:0], v)
			if _, err := bw.Write(valBuf); err != nil {
				return err
			}
		}
		if pretty {
			if _, err := bw.WriteString("\n  }"); err != nil {
				return err
			}
		} else {
			if err := bw.WriteByte('}'); err != nil {
				return err
			}
		}
	}

	if pretty {
		if _, err := bw.WriteString("\n]\n"); err != nil {
			return err
		}
	} else {
		if _, err := bw.WriteString("]\n"); err != nil {
			return err
		}
	}
	return bw.Flush()
}

// WriteRowsJSONLines serializes each row as a compact JSON object followed by a newline (NDJSON).
func WriteRowsJSONLines(w io.Writer, cols []string, rows []types.Row) error {
	bw := bufio.NewWriterSize(w, 32*1024)
	encodedKeys := make([][]byte, len(cols))
	for i, c := range cols {
		b, err := json.Marshal(c)
		if err != nil {
			return err
		}
		encodedKeys[i] = b
	}

	var valBuf []byte
	for _, row := range rows {
		if err := bw.WriteByte('{'); err != nil {
			return err
		}
		for ci, keyBytes := range encodedKeys {
			if ci > 0 {
				if err := bw.WriteByte(','); err != nil {
					return err
				}
			}
			if _, err := bw.Write(keyBytes); err != nil {
				return err
			}
			if err := bw.WriteByte(':'); err != nil {
				return err
			}
			var v types.Value
			if ci < len(row) {
				v = row[ci]
			}
			valBuf = appendJSONValue(valBuf[:0], v)
			if _, err := bw.Write(valBuf); err != nil {
				return err
			}
		}
		if _, err := bw.WriteString("}\n"); err != nil {
			return err
		}
	}
	return bw.Flush()
}

// WriteRowsCSV serializes (cols, rows) as RFC 4180 CSV with configurable header and delimiter.
func WriteRowsCSV(w io.Writer, cols []string, rows []types.Row, header bool, delimiter rune) error {
	cw := csv.NewWriter(w)
	if delimiter != 0 {
		cw.Comma = delimiter
	}
	if header && len(cols) > 0 {
		if err := cw.Write(cols); err != nil {
			return err
		}
	}
	record := make([]string, len(cols))
	for _, row := range rows {
		for ci := range cols {
			if ci >= len(row) || row[ci].IsNull() {
				record[ci] = ""
			} else {
				record[ci] = formatCSVValue(row[ci])
			}
		}
		if err := cw.Write(record); err != nil {
			return err
		}
	}
	cw.Flush()
	return cw.Error()
}

func formatCSVValue(v types.Value) string {
	switch v.Type {
	case types.TypeNull:
		return ""
	case types.TypeBlob:
		return base64.StdEncoding.EncodeToString([]byte(v.Str))
	default:
		return v.String()
	}
}

func appendJSONValue(dst []byte, v types.Value) []byte {
	switch v.Type {
	case types.TypeNull:
		return append(dst, "null"...)
	case types.TypeBool:
		if v.Int != 0 {
			return append(dst, "true"...)
		}
		return append(dst, "false"...)
	case types.TypeInt:
		return strconv.AppendInt(dst, v.Int, 10)
	case types.TypeFloat:
		f := v.AsFloat()
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return append(dst, "null"...)
		}
		return strconv.AppendFloat(dst, f, 'g', -1, 64)
	case types.TypeText:
		return appendJSONString(dst, v.Str)
	case types.TypeBlob:
		encoded := base64.StdEncoding.EncodeToString([]byte(v.Str))
		dst = append(dst, '"')
		dst = append(dst, encoded...)
		return append(dst, '"')
	case types.TypeTimestamp:
		ts := time.Unix(0, v.Int).UTC().Format("2006-01-02T15:04:05.999999999")
		dst = append(dst, '"')
		dst = append(dst, ts...)
		return append(dst, '"')
	case types.TypeTimestamptz:
		ts := v.AsTimeInLoc(time.UTC).Format(time.RFC3339Nano)
		dst = append(dst, '"')
		dst = append(dst, ts...)
		return append(dst, '"')
	default:
		return append(dst, "null"...)
	}
}

func appendJSONString(dst []byte, s string) []byte {
	dst = append(dst, '"')
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch c {
		case '"':
			dst = append(dst, '\\', '"')
		case '\\':
			dst = append(dst, '\\', '\\')
		case '\b':
			dst = append(dst, '\\', 'b')
		case '\f':
			dst = append(dst, '\\', 'f')
		case '\n':
			dst = append(dst, '\\', 'n')
		case '\r':
			dst = append(dst, '\\', 'r')
		case '\t':
			dst = append(dst, '\\', 't')
		default:
			if c < 0x20 {
				dst = append(dst, '\\', 'u', '0', '0', hexDigit(c>>4), hexDigit(c&0x0f))
			} else {
				dst = append(dst, c)
			}
		}
	}
	return append(dst, '"')
}

func hexDigit(b byte) byte {
	if b < 10 {
		return '0' + b
	}
	return 'a' + (b - 10)
}

// execCopy executes PostgreSQL-style COPY <table|(SELECT ...)> TO '<file>'|STDOUT WITH (FORMAT csv|json|jsonl, ...).
func (e *Engine) execCopy(ctx context.Context, sess *Session, stmt *sql.CopyStmt, params []types.Value) (*Result, error) {
	var selStmt *sql.SelectStmt
	if stmt.Query != nil {
		selStmt = stmt.Query
	} else {
		var items []sql.SelectItem
		if len(stmt.Columns) == 0 {
			items = []sql.SelectItem{{Star: true}}
		} else {
			items = make([]sql.SelectItem, len(stmt.Columns))
			for i, col := range stmt.Columns {
				items[i] = sql.SelectItem{Expr: &sql.IdentExpr{Name: col}}
			}
		}
		selStmt = &sql.SelectStmt{
			Columns: items,
			From:    &sql.TableNameRef{Name: stmt.TableName},
		}
	}

	res, err := e.execStmt(ctx, sess, selStmt, nil, params)
	if err != nil {
		return nil, err
	}

	writeTo := func(w io.Writer) error {
		switch stmt.Format {
		case "json":
			return WriteRowsJSON(w, res.Columns, res.Rows, stmt.Pretty)
		case "jsonl":
			return WriteRowsJSONLines(w, res.Columns, res.Rows)
		default:
			return WriteRowsCSV(w, res.Columns, res.Rows, stmt.Header, stmt.Delimiter)
		}
	}

	if stmt.ToStdout {
		var buf bytes.Buffer
		if err := writeTo(&buf); err != nil {
			return nil, err
		}
		return &Result{
			Columns:      []string{stmt.Format},
			Rows:         []types.Row{{types.TextValue(buf.String())}},
			RowsAffected: int64(len(res.Rows)),
		}, nil
	}

	dir := filepath.Dir(stmt.Target)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return nil, fmt.Errorf("create export directory: %w", err)
		}
	}
	f, err := os.OpenFile(stmt.Target, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0644)
	if err != nil {
		return nil, fmt.Errorf("open export file %q: %w", stmt.Target, err)
	}
	if err := writeTo(f); err != nil {
		_ = f.Close()
		return nil, err
	}
	if err := f.Close(); err != nil {
		return nil, err
	}
	return &Result{
		RowsAffected: int64(len(res.Rows)),
		Message:      fmt.Sprintf("COPY %d", len(res.Rows)),
	}, nil
}

// ExportDatabaseJSON writes a consistent MVCC snapshot of all tables (schemas + rows) as JSON.
func (e *Engine) ExportDatabaseJSON(ctx context.Context, w io.Writer, pretty bool) error {
	sess := NewSession()
	sess.location = e.effectiveLocation(nil)
	sess.tx = e.BeginTx(true)
	defer sess.Close(e)

	tables := e.cat.ListTables()
	sort.Slice(tables, func(i, j int) bool { return tables[i].Name < tables[j].Name })

	bw := bufio.NewWriterSize(w, 64*1024)
	indent := ""
	nl := ""
	if pretty {
		indent = "  "
		nl = "\n"
	}
	if _, err := bw.WriteString("{" + nl + indent + `"tables": {` + nl); err != nil {
		return err
	}

	for ti, td := range tables {
		if ti > 0 {
			if _, err := bw.WriteString("," + nl); err != nil {
				return err
			}
		}
		nameBytes, _ := json.Marshal(td.Name)
		if _, err := bw.WriteString(indent + indent); err != nil {
			return err
		}
		if _, err := bw.Write(nameBytes); err != nil {
			return err
		}
		if _, err := bw.WriteString(": "); err != nil {
			return err
		}

		sel := &sql.SelectStmt{
			Columns: []sql.SelectItem{{Star: true}},
			From:    &sql.TableNameRef{Name: td.Name},
		}
		res, err := e.execStmt(ctx, sess, sel, nil, nil)
		if err != nil {
			return err
		}
		var tblBuf bytes.Buffer
		if err := WriteRowsJSON(&tblBuf, res.Columns, res.Rows, pretty); err != nil {
			return err
		}
		raw := bytes.TrimRight(tblBuf.Bytes(), "\n")
		if _, err := bw.Write(raw); err != nil {
			return err
		}
	}

	if _, err := bw.WriteString(nl + indent + "}" + nl + "}\n"); err != nil {
		return err
	}
	return bw.Flush()
}

// ExportDatabaseCSVDir writes a consistent MVCC snapshot of every table to <dir>/<table_name>.csv.
func (e *Engine) ExportDatabaseCSVDir(ctx context.Context, dir string) (int, error) {
	if err := os.MkdirAll(dir, 0755); err != nil {
		return 0, err
	}
	sess := NewSession()
	sess.location = e.effectiveLocation(nil)
	sess.tx = e.BeginTx(true)
	defer sess.Close(e)

	tables := e.cat.ListTables()
	sort.Slice(tables, func(i, j int) bool { return tables[i].Name < tables[j].Name })

	for _, td := range tables {
		sel := &sql.SelectStmt{
			Columns: []sql.SelectItem{{Star: true}},
			From:    &sql.TableNameRef{Name: td.Name},
		}
		res, err := e.execStmt(ctx, sess, sel, nil, nil)
		if err != nil {
			return 0, err
		}
		outPath := filepath.Join(dir, td.Name+".csv")
		f, err := os.OpenFile(outPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0644)
		if err != nil {
			return 0, err
		}
		if err := WriteRowsCSV(f, res.Columns, res.Rows, true, ','); err != nil {
			_ = f.Close()
			return 0, err
		}
		if err := f.Close(); err != nil {
			return 0, err
		}
	}
	return len(tables), nil
}
