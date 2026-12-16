package main

import (
	"bytes"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"sandb/pkg/sandb"
)

func TestLineEditorArrowsAndEditing(t *testing.T) {
	// Type "SELEC 1;", move Left twice, insert 'T' -> "SELECT 1;"? Wait:
	// "SELEC 1;" has cursor at index 8; Left 3x moves to index 5 (right after 'C'), type 'T' -> "SELECT 1;"
	input := "SELEC 1;\x1b[D\x1b[D\x1b[DT\r"
	var out bytes.Buffer
	ed := newTestLineEditor(strings.NewReader(input), &out, nil)

	got, err := ed.ReadLine("sandb> ", "")
	if err != nil {
		t.Fatalf("ReadLine failed: %v", err)
	}
	if got != "SELECT 1;" {
		t.Fatalf("want %q got %q", "SELECT 1;", got)
	}

	// Test Home, End, Delete, Backspace, Ctrl-W, Ctrl-K, Ctrl-U
	// Type "foo bar baz", Ctrl-W deletes "baz", Home, Delete deletes 'f', type 'B', End, type "ok" -> "Boo bar ok"
	input2 := "foo bar baz\x17\x1b[H\x1b[3~B\x1b[Fok\r"
	ed2 := newTestLineEditor(strings.NewReader(input2), &out, nil)
	got2, err := ed2.ReadLine("sandb> ", "")
	if err != nil {
		t.Fatal(err)
	}
	if got2 != "Boo bar ok" {
		t.Fatalf("editing test want %q got %q", "Boo bar ok", got2)
	}

	// Test Ctrl-C interrupt and Ctrl-D EOF
	ed3 := newTestLineEditor(strings.NewReader("partial\x03"), &out, nil)
	if _, err := ed3.ReadLine("sandb> ", ""); !errors.Is(err, ErrInterrupted) {
		t.Fatalf("expected ErrInterrupted, got %v", err)
	}
	ed4 := newTestLineEditor(strings.NewReader("\x04"), &out, nil)
	if _, err := ed4.ReadLine("sandb> ", ""); !errors.Is(err, io.EOF) {
		t.Fatalf("expected io.EOF on empty Ctrl-D, got %v", err)
	}
}

func TestLineEditorHistoryUpDownAndReverseSearch(t *testing.T) {
	var out bytes.Buffer
	// Type draft "dr", press Up twice -> "SELECT 1;", press Down -> "SELECT 2;", press Down -> draft "dr",
	// press Up twice -> "SELECT 1;", press Enter!
	seq := "dr\x1b[A\x1b[A\x1b[B\x1b[B\x1b[A\x1b[A\r"
	ed := newTestLineEditor(strings.NewReader(seq), &out, nil)
	ed.AddHistory("SELECT 1;")
	ed.AddHistory("SELECT 2;")

	got, err := ed.ReadLine("sandb> ", "")
	if err != nil {
		t.Fatal(err)
	}
	if got != "SELECT 1;" {
		t.Fatalf("history up/down want %q got %q", "SELECT 1;", got)
	}

	// Reverse incremental search (Ctrl-R): search "vsp", cycle older with Ctrl-R, submit with Enter!
	rseq := "\x12vsp\x12\r"
	edR := newTestLineEditor(strings.NewReader(rseq), &out, nil)
	edR.AddHistory("SELECT * FROM vsp_arrays;")
	edR.AddHistory("SELECT * FROM hnas_quotas;")
	edR.AddHistory("SELECT * FROM vsp_pools;")

	gotR, err := edR.ReadLine("sandb> ", "")
	if err != nil {
		t.Fatal(err)
	}
	if gotR != "SELECT * FROM vsp_arrays;" {
		t.Fatalf("Ctrl-R search want %q got %q", "SELECT * FROM vsp_arrays;", gotR)
	}

	// Test persistent history save & load
	histPath := filepath.Join(t.TempDir(), ".sandb_history")
	edR.histFile = histPath
	edR.SaveHistory()

	edLoad := newTestLineEditor(strings.NewReader("\x1b[A\r"), &out, nil)
	edLoad.LoadHistory(histPath)
	gotL, err := edLoad.ReadLine("sandb> ", "")
	if err != nil || gotL != "SELECT * FROM vsp_pools;" {
		t.Fatalf("reloaded history mismatch: got %q err=%v", gotL, err)
	}
}

func TestSchemaAwareTabCompletion(t *testing.T) {
	db, err := sandb.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	_, err = db.Exec(`CREATE TABLE vsp_arrays (array_id SERIAL PRIMARY KEY, serial_number INTEGER NOT NULL)`)
	if err != nil {
		t.Fatal(err)
	}

	comp := buildSQLCompleter(db)
	var out bytes.Buffer

	// 1. Complete table name via Tab
	ed1 := newTestLineEditor(strings.NewReader("SELECT * FROM vsp_a\t\r"), &out, comp)
	got1, err := ed1.ReadLine("sandb> ", "")
	if err != nil {
		t.Fatal(err)
	}
	if got1 != "SELECT * FROM vsp_arrays " {
		t.Fatalf("table completion want %q got %q", "SELECT * FROM vsp_arrays ", got1)
	}

	// 2. Complete qualified column name (table.col) via Tab
	ed2 := newTestLineEditor(strings.NewReader("SELECT vsp_arrays.ser\t\r"), &out, comp)
	got2, err := ed2.ReadLine("sandb> ", "")
	if err != nil {
		t.Fatal(err)
	}
	if got2 != "SELECT vsp_arrays.serial_number " {
		t.Fatalf("qualified col completion want %q got %q", "SELECT vsp_arrays.serial_number ", got2)
	}

	// 3. Complete dot-command via Tab
	ed3 := newTestLineEditor(strings.NewReader(".cons\t\r"), &out, comp)
	got3, err := ed3.ReadLine("sandb> ", "")
	if err != nil {
		t.Fatal(err)
	}
	if got3 != ".constraints " {
		t.Fatalf("dot command completion want %q got %q", ".constraints ", got3)
	}
}

func TestIsStatementComplete(t *testing.T) {
	cases := []struct {
		src  string
		want bool
	}{
		{"SELECT 1", false},
		{"SELECT 1;", true},
		{"SELECT 'a;b'", false},
		{"SELECT 'a;b';", true},
		{"SELECT 'it''s;ok'", false},
		{"SELECT 'it''s;ok'; -- trailing comment", true},
		{"SELECT 1 /* unclosed ;", false},
		{"SELECT 1 /* closed */ ;", true},
		{"CREATE FUNCTION f(x INT) RETURNS INT AS $$ SELECT x + 1;", false},
		{"CREATE FUNCTION f(x INT) RETURNS INT AS $$ SELECT x + 1; $$ LANGUAGE SQL;", true},
		{"CREATE FUNCTION f(x INT) RETURNS INT AS $fn$ SELECT x; $fn$ LANGUAGE SQL", false},
		{"CREATE FUNCTION f(x INT) RETURNS INT AS $fn$ SELECT x; $fn$ LANGUAGE SQL;", true},
	}
	for _, tc := range cases {
		if got := isStatementComplete(tc.src); got != tc.want {
			t.Fatalf("isStatementComplete(%q) = %v, want %v", tc.src, got, tc.want)
		}
	}
}
