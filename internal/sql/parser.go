package sql

import (
	"fmt"
	"strconv"
	"strings"

	"sandb/internal/types"
)

// Parse parses a single SQL statement from src.
func Parse(src string) (Stmt, error) {
	p := newParser(src)
	stmt, err := p.parseStmt()
	if err != nil {
		return nil, err
	}
	if p.cur.Kind == TokSemicolon {
		p.advance()
	}
	if p.cur.Kind != TokEOF {
		return nil, p.errorf("unexpected token %q", p.cur.Text)
	}
	return stmt, nil
}

// ParseExpr parses a standalone SQL expression (used for persisted CHECK constraints).
func ParseExpr(src string) (Expr, error) {
	p := newParser(src)
	expr, err := p.parseExpr(precLowest)
	if err != nil {
		return nil, err
	}
	if p.cur.Kind != TokEOF {
		return nil, p.errorf("unexpected trailing token %q in expression", p.cur.Text)
	}
	return expr, nil
}

// ParseMulti parses one or more semicolon-separated SQL statements.
func ParseMulti(src string) ([]Stmt, error) {
	p := newParser(src)
	var stmts []Stmt
	for p.cur.Kind != TokEOF {
		for p.cur.Kind == TokSemicolon {
			p.advance()
		}
		if p.cur.Kind == TokEOF {
			break
		}
		s, err := p.parseStmt()
		if err != nil {
			return nil, err
		}
		stmts = append(stmts, s)
		if p.cur.Kind == TokSemicolon {
			p.advance()
		} else if p.cur.Kind != TokEOF {
			return nil, p.errorf("expected ';' or EOF, got %q", p.cur.Text)
		}
	}
	return stmts, nil
}

type parser struct {
	lex  *Lexer
	cur  Token
	peek Token
}

func newParser(src string) *parser {
	lex := NewLexer(src)
	p := &parser{lex: lex}
	p.cur = lex.NextToken()
	p.peek = lex.NextToken()
	return p
}

func (p *parser) advance() Token {
	prev := p.cur
	p.cur = p.peek
	p.peek = p.lex.NextToken()
	return prev
}

func (p *parser) expect(kind TokenKind) (Token, error) {
	if p.cur.Kind != kind {
		return Token{}, p.errorf("unexpected token %q", p.cur.Text)
	}
	return p.advance(), nil
}

func (p *parser) expectIdent() (string, error) {
	if p.cur.Kind == TokIdent {
		return p.advance().Text, nil
	}
	// Allow non-reserved contextual keywords as identifiers when unambiguous
	switch p.cur.Kind {
	case KwKEY, KwFIRST, KwLAST, KwTABLES, KwINDEXES, KwCONSTRAINTS, KwCOLUMN, KwTRANSACTION, KwOFFSET, KwANALYZE, KwVACUUM, KwCHECKPOINT, KwCOPY:
		return p.advance().Text, nil
	}
	return "", p.errorf("expected identifier, got %q", p.cur.Text)
}

func (p *parser) errorf(format string, args ...any) error {
	msg := fmt.Sprintf(format, args...)
	return fmt.Errorf("sql syntax error at line %d, col %d: %s", p.cur.Line, p.cur.Col, msg)
}

func (p *parser) parseStmt() (Stmt, error) {
	switch p.cur.Kind {
	case KwSELECT, KwWITH:
		return p.parseSelectStmt()
	case KwINSERT:
		return p.parseInsertStmt()
	case KwUPDATE:
		return p.parseUpdateStmt()
	case KwDELETE:
		return p.parseDeleteStmt()
	case KwCREATE:
		return p.parseCreateStmt()
	case KwDROP:
		return p.parseDropStmt()
	case KwALTER:
		return p.parseAlterTableStmt()
	case KwBEGIN:
		p.advance()
		if p.cur.Kind == KwTRANSACTION {
			p.advance()
		}
		return &BeginStmt{}, nil
	case KwCOMMIT:
		p.advance()
		if p.cur.Kind == KwTRANSACTION {
			p.advance()
		}
		return &CommitStmt{}, nil
	case KwROLLBACK:
		p.advance()
		if p.cur.Kind == KwTRANSACTION {
			p.advance()
		}
		return &RollbackStmt{}, nil
	case KwEXPLAIN:
		p.advance()
		analyze := false
		if p.cur.Kind == KwANALYZE {
			analyze = true
			p.advance()
		}
		inner, err := p.parseStmt()
		if err != nil {
			return nil, err
		}
		return &ExplainStmt{Analyze: analyze, Stmt: inner}, nil
	case KwANALYZE:
		p.advance()
		var tbl string
		if p.cur.Kind == TokIdent {
			tbl = p.advance().Text
		}
		return &AnalyzeStmt{TableName: tbl}, nil
	case KwVACUUM:
		p.advance()
		return &VacuumStmt{}, nil
	case KwCHECKPOINT:
		p.advance()
		return &CheckpointStmt{}, nil
	case KwSHOW:
		p.advance()
		if p.cur.Kind == KwTABLES {
			p.advance()
			return &ShowTablesStmt{}, nil
		}
		if p.cur.Kind == KwINDEXES {
			p.advance()
			var tbl string
			if p.cur.Kind == KwFROM || p.cur.Kind == KwON {
				p.advance()
				var err error
				tbl, err = p.expectIdent()
				if err != nil {
					return nil, err
				}
			}
			return &ShowIndexesStmt{TableName: tbl}, nil
		}
		if p.cur.Kind == KwCONSTRAINTS {
			p.advance()
			var tbl string
			if p.cur.Kind == KwFROM || p.cur.Kind == KwON {
				p.advance()
				var err error
				tbl, err = p.expectIdent()
				if err != nil {
					return nil, err
				}
			}
			return &ShowConstraintsStmt{TableName: tbl}, nil
		}
		if p.cur.Kind == TokIdent && strings.EqualFold(p.cur.Text, "TIME") {
			p.advance()
			if p.cur.Kind != TokIdent || !strings.EqualFold(p.cur.Text, "ZONE") {
				return nil, p.errorf("expected ZONE after SHOW TIME, got %q", p.cur.Text)
			}
			p.advance()
			return &ShowTimeZoneStmt{}, nil
		}
		if p.cur.Kind == TokIdent && strings.EqualFold(p.cur.Text, "TIMEZONE") {
			p.advance()
			return &ShowTimeZoneStmt{}, nil
		}
		return nil, p.errorf("expected TABLES, INDEXES, CONSTRAINTS, or TIME ZONE after SHOW, got %q", p.cur.Text)
	case KwSET:
		return p.parseSetStmt()
	case KwDESCRIBE:
		p.advance()
		tbl, err := p.expectIdent()
		if err != nil {
			return nil, err
		}
		return &DescribeStmt{TableName: tbl}, nil
	case KwCOPY:
		return p.parseCopyStmt()
	default:
		return nil, p.errorf("unexpected token %q at start of statement", p.cur.Text)
	}
}

func (p *parser) parseSetStmt() (Stmt, error) {
	p.advance() // SET
	// Optional SESSION keyword (PostgreSQL: SET SESSION TIME ZONE '...')
	if p.cur.Kind == TokIdent && strings.EqualFold(p.cur.Text, "SESSION") {
		p.advance()
	}
	if p.cur.Kind == TokIdent && strings.EqualFold(p.cur.Text, "TIME") {
		p.advance()
		if p.cur.Kind != TokIdent || !strings.EqualFold(p.cur.Text, "ZONE") {
			return nil, p.errorf("expected ZONE after SET TIME, got %q", p.cur.Text)
		}
		p.advance()
	} else if p.cur.Kind == TokIdent && strings.EqualFold(p.cur.Text, "TIMEZONE") {
		p.advance()
	} else {
		return nil, p.errorf("expected TIME ZONE after SET, got %q", p.cur.Text)
	}

	// Optional '=' or 'TO'
	if p.cur.Kind == TokEq || p.cur.Kind == KwTO {
		p.advance()
	}

	var zone string
	switch p.cur.Kind {
	case TokString:
		zone = p.advance().Text
	case KwDEFAULT:
		p.advance()
		zone = "DEFAULT"
	case TokIdent:
		zone = p.advance().Text
	case TokInt:
		hrs := p.advance().Text
		zone = "+" + hrs
	case TokPlus, TokMinus:
		sign := p.advance().Text
		if p.cur.Kind != TokInt {
			return nil, p.errorf("expected integer hour offset after %s in SET TIME ZONE, got %q", sign, p.cur.Text)
		}
		zone = sign + p.advance().Text
	default:
		return nil, p.errorf("expected timezone name, offset, LOCAL, or DEFAULT, got %q", p.cur.Text)
	}
	return &SetTimeZoneStmt{Zone: zone}, nil
}

// --- COPY TO Serialization Parsing ---

func (p *parser) parseCopyStmt() (*CopyStmt, error) {
	p.advance() // COPY
	stmt := &CopyStmt{
		Format:    "csv",
		Header:    true,
		Delimiter: ',',
	}

	if p.cur.Kind == TokLParen {
		p.advance()
		q, err := p.parseSelectStmt()
		if err != nil {
			return nil, err
		}
		if _, err := p.expect(TokRParen); err != nil {
			return nil, err
		}
		stmt.Query = q
	} else {
		tbl, err := p.expectIdent()
		if err != nil {
			return nil, err
		}
		stmt.TableName = tbl
		if p.cur.Kind == TokLParen {
			cols, err := p.parseIdentList()
			if err != nil {
				return nil, err
			}
			stmt.Columns = cols
		}
	}

	if _, err := p.expect(KwTO); err != nil {
		return nil, err
	}

	if p.cur.Kind == TokString {
		stmt.Target = p.advance().Text
		// Infer default format from file extension when user omits FORMAT option
		lowerPath := strings.ToLower(stmt.Target)
		if strings.HasSuffix(lowerPath, ".json") {
			stmt.Format = "json"
		} else if strings.HasSuffix(lowerPath, ".jsonl") || strings.HasSuffix(lowerPath, ".ndjson") {
			stmt.Format = "jsonl"
		}
	} else if p.cur.Kind == TokIdent && strings.EqualFold(p.cur.Text, "STDOUT") {
		p.advance()
		stmt.ToStdout = true
	} else {
		return nil, p.errorf("expected file path string or STDOUT after COPY ... TO, got %q", p.cur.Text)
	}

	if p.cur.Kind == KwWITH {
		p.advance()
	}

	// PostgreSQL parenthesized option list: (FORMAT csv|json|jsonl, HEADER true|false, DELIMITER ',', PRETTY true|false)
	if p.cur.Kind == TokLParen {
		p.advance()
		for p.cur.Kind != TokRParen && p.cur.Kind != TokEOF {
			optName, err := p.expectIdent()
			if err != nil {
				return nil, err
			}
			switch strings.ToUpper(optName) {
			case "FORMAT":
				fmtTok := p.advance()
				f := strings.ToLower(fmtTok.Text)
				if f != "csv" && f != "json" && f != "jsonl" && f != "ndjson" {
					return nil, p.errorf("unsupported COPY format %q (expected csv, json, or jsonl)", fmtTok.Text)
				}
				if f == "ndjson" {
					f = "jsonl"
				}
				stmt.Format = f
			case "HEADER":
				if p.cur.Kind == KwTRUE {
					p.advance()
					stmt.Header = true
				} else if p.cur.Kind == KwFALSE {
					p.advance()
					stmt.Header = false
				} else {
					stmt.Header = true
				}
			case "PRETTY":
				if p.cur.Kind == KwTRUE {
					p.advance()
					stmt.Pretty = true
				} else if p.cur.Kind == KwFALSE {
					p.advance()
					stmt.Pretty = false
				} else {
					stmt.Pretty = true
				}
			case "DELIMITER":
				if p.cur.Kind != TokString {
					return nil, p.errorf("expected single-character string after DELIMITER, got %q", p.cur.Text)
				}
				delStr := p.advance().Text
				runes := []rune(delStr)
				if len(runes) != 1 {
					return nil, p.errorf("DELIMITER must be a single character, got %q", delStr)
				}
				stmt.Delimiter = runes[0]
			default:
				return nil, p.errorf("unknown COPY option %q", optName)
			}
			if p.cur.Kind == TokComma {
				p.advance()
				continue
			}
			break
		}
		if _, err := p.expect(TokRParen); err != nil {
			return nil, err
		}
		return stmt, nil
	}

	// Legacy PostgreSQL unparenthesized options: CSV HEADER / JSON / JSONL / DELIMITER ','
	for p.cur.Kind == TokIdent {
		switch strings.ToUpper(p.cur.Text) {
		case "CSV":
			p.advance()
			stmt.Format = "csv"
		case "JSON":
			p.advance()
			stmt.Format = "json"
		case "JSONL", "NDJSON":
			p.advance()
			stmt.Format = "jsonl"
		case "HEADER":
			p.advance()
			stmt.Header = true
		case "PRETTY":
			p.advance()
			stmt.Pretty = true
		case "DELIMITER":
			p.advance()
			if p.cur.Kind != TokString {
				return nil, p.errorf("expected single-character string after DELIMITER")
			}
			runes := []rune(p.advance().Text)
			if len(runes) != 1 {
				return nil, p.errorf("DELIMITER must be a single character")
			}
			stmt.Delimiter = runes[0]
		default:
			return stmt, nil
		}
	}
	return stmt, nil
}

// --- DDL Parsing ---

func (p *parser) parseCreateStmt() (Stmt, error) {
	p.advance() // CREATE
	unique := false
	if p.cur.Kind == KwUNIQUE {
		unique = true
		p.advance()
	}
	switch p.cur.Kind {
	case KwTABLE:
		if unique {
			return nil, p.errorf("UNIQUE cannot precede TABLE")
		}
		return p.parseCreateTable()
	case KwINDEX:
		return p.parseCreateIndex(unique)
	default:
		return nil, p.errorf("expected TABLE or INDEX after CREATE, got %q", p.cur.Text)
	}
}

func (p *parser) parseCreateTable() (*CreateTableStmt, error) {
	p.advance() // TABLE
	stmt := &CreateTableStmt{}
	if p.cur.Kind == KwIF {
		p.advance()
		if _, err := p.expect(KwNOT); err != nil {
			return nil, err
		}
		if _, err := p.expect(KwEXISTS); err != nil {
			return nil, err
		}
		stmt.IfNotExists = true
	}
	name, err := p.expectIdent()
	if err != nil {
		return nil, err
	}
	stmt.Name = name
	if _, err := p.expect(TokLParen); err != nil {
		return nil, err
	}

	for {
		if p.cur.Kind == KwPRIMARY || p.cur.Kind == KwUNIQUE || p.cur.Kind == KwCHECK || p.cur.Kind == KwFOREIGN || p.cur.Kind == KwCONSTRAINT {
			tc, err := p.parseTableConstraint()
			if err != nil {
				return nil, err
			}
			stmt.Constraints = append(stmt.Constraints, tc)
		} else {
			col, err := p.parseColumnSpec()
			if err != nil {
				return nil, err
			}
			stmt.Columns = append(stmt.Columns, col)
		}
		if p.cur.Kind == TokComma {
			p.advance()
			if p.cur.Kind == TokRParen {
				break
			}
			continue
		}
		break
	}
	if _, err := p.expect(TokRParen); err != nil {
		return nil, err
	}
	return stmt, nil
}

func (p *parser) parseTableConstraint() (TableConstraint, error) {
	var tc TableConstraint
	if p.cur.Kind == KwCONSTRAINT {
		p.advance()
		cname, err := p.expectIdent()
		if err != nil {
			return tc, err
		}
		tc.Name = cname
	}
	switch p.cur.Kind {
	case KwPRIMARY:
		p.advance()
		if _, err := p.expect(KwKEY); err != nil {
			return tc, err
		}
		tc.IsPrimaryKey = true
		cols, err := p.parseIdentList()
		if err != nil {
			return tc, err
		}
		tc.Columns = cols
		return tc, nil
	case KwUNIQUE:
		p.advance()
		tc.IsUnique = true
		cols, err := p.parseIdentList()
		if err != nil {
			return tc, err
		}
		tc.Columns = cols
		return tc, nil
	case KwCHECK:
		chk, err := p.parseCheckClause(tc.Name)
		if err != nil {
			return tc, err
		}
		tc.IsCheck = true
		tc.Check = chk
		return tc, nil
	case KwFOREIGN:
		p.advance()
		if _, err := p.expect(KwKEY); err != nil {
			return tc, err
		}
		cols, err := p.parseIdentList()
		if err != nil {
			return tc, err
		}
		fk, err := p.parseReferencesClause(tc.Name, cols)
		if err != nil {
			return tc, err
		}
		tc.IsForeignKey = true
		tc.Columns = cols
		tc.ForeignKey = fk
		return tc, nil
	default:
		return tc, p.errorf("expected PRIMARY KEY, UNIQUE, CHECK, or FOREIGN KEY in constraint, got %q", p.cur.Text)
	}
}

func (p *parser) parseReferencesClause(name string, cols []string) (ForeignKeySpec, error) {
	if _, err := p.expect(KwREFERENCES); err != nil {
		return ForeignKeySpec{}, err
	}
	refTable, err := p.expectIdent()
	if err != nil {
		return ForeignKeySpec{}, err
	}
	var refCols []string
	if p.cur.Kind == TokLParen {
		refCols, err = p.parseIdentList()
		if err != nil {
			return ForeignKeySpec{}, err
		}
	}
	fk := ForeignKeySpec{
		Name:       name,
		Columns:    cols,
		RefTable:   refTable,
		RefColumns: refCols,
		OnDelete:   FKActionNoAction,
		OnUpdate:   FKActionNoAction,
	}
	for {
		if p.cur.Kind == TokIdent && strings.EqualFold(p.cur.Text, "MATCH") {
			p.advance()
			if p.cur.Kind != TokIdent || !strings.EqualFold(p.cur.Text, "SIMPLE") {
				return fk, p.errorf("only MATCH SIMPLE is supported for FOREIGN KEY, got %q", p.cur.Text)
			}
			p.advance()
			continue
		}
		if p.cur.Kind == KwON {
			p.advance()
			switch p.cur.Kind {
			case KwDELETE:
				p.advance()
				act, err := p.parseFKAction()
				if err != nil {
					return fk, err
				}
				fk.OnDelete = act
			case KwUPDATE:
				p.advance()
				act, err := p.parseFKAction()
				if err != nil {
					return fk, err
				}
				fk.OnUpdate = act
			default:
				return fk, p.errorf("expected DELETE or UPDATE after ON in FOREIGN KEY, got %q", p.cur.Text)
			}
			continue
		}
		break
	}
	return fk, nil
}

func (p *parser) parseFKAction() (FKAction, error) {
	if p.cur.Kind == TokIdent {
		switch strings.ToUpper(p.cur.Text) {
		case "NO":
			p.advance()
			if p.cur.Kind != TokIdent || !strings.EqualFold(p.cur.Text, "ACTION") {
				return FKActionNoAction, p.errorf("expected ACTION after NO, got %q", p.cur.Text)
			}
			p.advance()
			return FKActionNoAction, nil
		case "RESTRICT":
			p.advance()
			return FKActionRestrict, nil
		case "CASCADE":
			p.advance()
			return FKActionCascade, nil
		}
	}
	if p.cur.Kind == KwSET {
		p.advance()
		switch p.cur.Kind {
		case KwNULL:
			p.advance()
			return FKActionSetNull, nil
		case KwDEFAULT:
			p.advance()
			return FKActionSetDefault, nil
		default:
			return FKActionNoAction, p.errorf("expected NULL or DEFAULT after SET, got %q", p.cur.Text)
		}
	}
	return FKActionNoAction, p.errorf("expected NO ACTION, RESTRICT, CASCADE, SET NULL, or SET DEFAULT, got %q", p.cur.Text)
}

func (p *parser) parseCheckClause(name string) (CheckSpec, error) {
	p.advance() // CHECK
	if _, err := p.expect(TokLParen); err != nil {
		return CheckSpec{}, err
	}
	exprStart := p.cur.Pos
	expr, err := p.parseExpr(precLowest)
	if err != nil {
		return CheckSpec{}, err
	}
	exprEnd := p.cur.Pos
	if _, err := p.expect(TokRParen); err != nil {
		return CheckSpec{}, err
	}
	raw := ""
	src := p.lex.Source()
	if exprStart >= 0 && exprEnd >= exprStart && exprEnd <= len(src) {
		raw = strings.TrimSpace(src[exprStart:exprEnd])
	}
	return CheckSpec{Name: name, Expr: expr, ExprSQL: raw}, nil
}

func (p *parser) parseColumnSpec() (ColumnSpec, error) {
	colName, err := p.expectIdent()
	if err != nil {
		return ColumnSpec{}, err
	}
	dt, isSerial, err := p.parseDataTypeWithSerial()
	if err != nil {
		return ColumnSpec{}, err
	}
	cs := ColumnSpec{
		Name:          colName,
		Type:          dt,
		AutoIncrement: isSerial,
		NotNull:       isSerial,
	}

	// Parse column constraints in any order (including PostgreSQL CONSTRAINT name ..., CHECK (...), GENERATED ... AS IDENTITY)
	for {
		var pendingName string
		if p.cur.Kind == KwCONSTRAINT {
			p.advance()
			pendingName, err = p.expectIdent()
			if err != nil {
				return cs, err
			}
		}
		switch p.cur.Kind {
		case KwPRIMARY:
			p.advance()
			if _, err := p.expect(KwKEY); err != nil {
				return cs, err
			}
			cs.PrimaryKey = true
			cs.NotNull = true
		case KwNOT:
			p.advance()
			if _, err := p.expect(KwNULL); err != nil {
				return cs, err
			}
			cs.NotNull = true
		case KwNULL:
			p.advance()
		case KwUNIQUE:
			p.advance()
			cs.Unique = true
			if pendingName != "" {
				cs.UniqueName = pendingName
			}
		case KwAUTO_INCREMENT:
			p.advance()
			cs.AutoIncrement = true
		case KwGENERATED:
			p.advance()
			if p.cur.Kind == KwALWAYS {
				p.advance()
				cs.GeneratedAlways = true
			} else if p.cur.Kind == KwBY {
				p.advance()
				if _, err := p.expect(KwDEFAULT); err != nil {
					return cs, err
				}
			} else {
				return cs, p.errorf("expected ALWAYS or BY DEFAULT after GENERATED, got %q", p.cur.Text)
			}
			if _, err := p.expect(KwAS); err != nil {
				return cs, err
			}
			if _, err := p.expect(KwIDENTITY); err != nil {
				return cs, err
			}
			cs.AutoIncrement = true
			cs.NotNull = true
		case KwCHECK:
			chk, err := p.parseCheckClause(pendingName)
			if err != nil {
				return cs, err
			}
			cs.Checks = append(cs.Checks, chk)
		case KwREFERENCES:
			fk, err := p.parseReferencesClause(pendingName, []string{colName})
			if err != nil {
				return cs, err
			}
			cs.References = &fk
		case KwDEFAULT:
			p.advance()
			defExpr, err := p.parseExpr(precLowest)
			if err != nil {
				return cs, err
			}
			cs.DefaultExpr = defExpr
		default:
			if pendingName != "" {
				return cs, p.errorf("expected constraint type after CONSTRAINT %q, got %q", pendingName, p.cur.Text)
			}
			return cs, nil
		}
	}
}

func (p *parser) parseDataType() (types.DataType, error) {
	dt, _, err := p.parseDataTypeWithSerial()
	return dt, err
}

func (p *parser) parseDataTypeWithSerial() (types.DataType, bool, error) {
	if p.cur.Kind != TokIdent {
		return types.TypeNull, false, p.errorf("expected data type, got %q", p.cur.Text)
	}
	typeName := strings.ToUpper(p.advance().Text)
	isSerial := typeName == "SERIAL" || typeName == "BIGSERIAL" || typeName == "SMALLSERIAL"
	// Handle multi-word SQL types like DOUBLE PRECISION or CHARACTER VARYING
	if typeName == "DOUBLE" && p.cur.Kind == TokIdent && strings.ToUpper(p.cur.Text) == "PRECISION" {
		p.advance()
		typeName = "DOUBLE PRECISION"
	} else if typeName == "CHARACTER" && p.cur.Kind == TokIdent && strings.ToUpper(p.cur.Text) == "VARYING" {
		p.advance()
		typeName = "CHARACTER VARYING"
	}
	// Consume optional length/precision specifier like VARCHAR(255), DECIMAL(10,2), or TIMESTAMP(6)
	if p.cur.Kind == TokLParen {
		p.advance()
		for p.cur.Kind != TokRParen && p.cur.Kind != TokEOF {
			p.advance()
		}
		if _, err := p.expect(TokRParen); err != nil {
			return types.TypeNull, false, err
		}
	}
	// Handle TIMESTAMP [(p)] WITH TIME ZONE and TIMESTAMP [(p)] WITHOUT TIME ZONE
	if typeName == "TIMESTAMP" {
		if p.cur.Kind == KwWITH {
			p.advance()
			if p.cur.Kind != TokIdent || !strings.EqualFold(p.cur.Text, "TIME") {
				return types.TypeNull, false, p.errorf("expected TIME after TIMESTAMP WITH, got %q", p.cur.Text)
			}
			p.advance()
			if p.cur.Kind != TokIdent || !strings.EqualFold(p.cur.Text, "ZONE") {
				return types.TypeNull, false, p.errorf("expected ZONE after TIMESTAMP WITH TIME, got %q", p.cur.Text)
			}
			p.advance()
			typeName = "TIMESTAMP WITH TIME ZONE"
		} else if p.cur.Kind == TokIdent && strings.EqualFold(p.cur.Text, "WITHOUT") {
			p.advance()
			if p.cur.Kind != TokIdent || !strings.EqualFold(p.cur.Text, "TIME") {
				return types.TypeNull, false, p.errorf("expected TIME after TIMESTAMP WITHOUT, got %q", p.cur.Text)
			}
			p.advance()
			if p.cur.Kind != TokIdent || !strings.EqualFold(p.cur.Text, "ZONE") {
				return types.TypeNull, false, p.errorf("expected ZONE after TIMESTAMP WITHOUT TIME, got %q", p.cur.Text)
			}
			p.advance()
			typeName = "TIMESTAMP WITHOUT TIME ZONE"
		}
	}
	dt, ok := types.ParseDataType(typeName)
	if !ok {
		return types.TypeNull, false, p.errorf("unknown data type %q", typeName)
	}
	return dt, isSerial, nil
}

func (p *parser) parseCreateIndex(unique bool) (*CreateIndexStmt, error) {
	p.advance() // INDEX
	stmt := &CreateIndexStmt{Unique: unique}
	if p.cur.Kind == KwIF {
		p.advance()
		if _, err := p.expect(KwNOT); err != nil {
			return nil, err
		}
		if _, err := p.expect(KwEXISTS); err != nil {
			return nil, err
		}
		stmt.IfNotExists = true
	}
	idxName, err := p.expectIdent()
	if err != nil {
		return nil, err
	}
	stmt.Name = idxName
	if _, err := p.expect(KwON); err != nil {
		return nil, err
	}
	tblName, err := p.expectIdent()
	if err != nil {
		return nil, err
	}
	stmt.TableName = tblName
	if _, err := p.expect(TokLParen); err != nil {
		return nil, err
	}
	for {
		colName, err := p.expectIdent()
		if err != nil {
			return nil, err
		}
		desc := false
		if p.cur.Kind == KwASC {
			p.advance()
		} else if p.cur.Kind == KwDESC {
			desc = true
			p.advance()
		}
		stmt.Columns = append(stmt.Columns, IndexColumnSpec{Name: colName, Desc: desc})
		if p.cur.Kind == TokComma {
			p.advance()
			continue
		}
		break
	}
	if _, err := p.expect(TokRParen); err != nil {
		return nil, err
	}
	return stmt, nil
}

func (p *parser) parseDropStmt() (Stmt, error) {
	p.advance() // DROP
	switch p.cur.Kind {
	case KwTABLE:
		p.advance()
		ifExists := false
		if p.cur.Kind == KwIF {
			p.advance()
			if _, err := p.expect(KwEXISTS); err != nil {
				return nil, err
			}
			ifExists = true
		}
		name, err := p.expectIdent()
		if err != nil {
			return nil, err
		}
		cascade := false
		if p.cur.Kind == TokIdent {
			if strings.EqualFold(p.cur.Text, "CASCADE") {
				cascade = true
				p.advance()
			} else if strings.EqualFold(p.cur.Text, "RESTRICT") {
				p.advance()
			}
		}
		return &DropTableStmt{Name: name, IfExists: ifExists, Cascade: cascade}, nil
	case KwINDEX:
		p.advance()
		ifExists := false
		if p.cur.Kind == KwIF {
			p.advance()
			if _, err := p.expect(KwEXISTS); err != nil {
				return nil, err
			}
			ifExists = true
		}
		name, err := p.expectIdent()
		if err != nil {
			return nil, err
		}
		// Optional "ON table"
		if p.cur.Kind == KwON {
			p.advance()
			if _, err := p.expectIdent(); err != nil {
				return nil, err
			}
		}
		return &DropIndexStmt{Name: name, IfExists: ifExists}, nil
	default:
		return nil, p.errorf("expected TABLE or INDEX after DROP, got %q", p.cur.Text)
	}
}

func (p *parser) parseAlterTableStmt() (*AlterTableStmt, error) {
	p.advance() // ALTER
	if _, err := p.expect(KwTABLE); err != nil {
		return nil, err
	}
	tblName, err := p.expectIdent()
	if err != nil {
		return nil, err
	}
	stmt := &AlterTableStmt{TableName: tblName}
	switch p.cur.Kind {
	case KwADD:
		p.advance()
		if p.cur.Kind == KwCONSTRAINT || p.cur.Kind == KwCHECK || p.cur.Kind == KwUNIQUE || p.cur.Kind == KwPRIMARY || p.cur.Kind == KwFOREIGN {
			tc, err := p.parseTableConstraint()
			if err != nil {
				return nil, err
			}
			stmt.Action = AlterAddConstraint
			stmt.Constraint = tc
		} else {
			if p.cur.Kind == KwCOLUMN {
				p.advance()
			}
			col, err := p.parseColumnSpec()
			if err != nil {
				return nil, err
			}
			stmt.Action = AlterAddColumn
			stmt.NewColumn = col
		}
	case KwDROP:
		p.advance()
		if p.cur.Kind == KwCONSTRAINT {
			p.advance()
			ifExists := false
			if p.cur.Kind == KwIF {
				p.advance()
				if _, err := p.expect(KwEXISTS); err != nil {
					return nil, err
				}
				ifExists = true
			}
			cname, err := p.expectIdent()
			if err != nil {
				return nil, err
			}
			cascade := false
			if p.cur.Kind == TokIdent {
				if strings.EqualFold(p.cur.Text, "CASCADE") {
					cascade = true
					p.advance()
				} else if strings.EqualFold(p.cur.Text, "RESTRICT") {
					p.advance()
				}
			}
			stmt.Action = AlterDropConstraint
			stmt.ConstraintName = cname
			stmt.IfExists = ifExists
			stmt.Cascade = cascade
		} else {
			if p.cur.Kind == KwCOLUMN {
				p.advance()
			}
			ifExists := false
			if p.cur.Kind == KwIF {
				p.advance()
				if _, err := p.expect(KwEXISTS); err != nil {
					return nil, err
				}
				ifExists = true
			}
			colName, err := p.expectIdent()
			if err != nil {
				return nil, err
			}
			cascade := false
			if p.cur.Kind == TokIdent {
				if strings.EqualFold(p.cur.Text, "CASCADE") {
					cascade = true
					p.advance()
				} else if strings.EqualFold(p.cur.Text, "RESTRICT") {
					p.advance()
				}
			}
			stmt.Action = AlterDropColumn
			stmt.ColumnName = colName
			stmt.IfExists = ifExists
			stmt.Cascade = cascade
		}
	case KwRENAME:
		p.advance()
		if _, err := p.expect(KwTO); err != nil {
			return nil, err
		}
		newName, err := p.expectIdent()
		if err != nil {
			return nil, err
		}
		stmt.Action = AlterRenameTable
		stmt.NewName = newName
	default:
		return nil, p.errorf("expected ADD, DROP, or RENAME in ALTER TABLE, got %q", p.cur.Text)
	}
	return stmt, nil
}

// --- DML Parsing ---

func (p *parser) parseInsertStmt() (*InsertStmt, error) {
	p.advance() // INSERT
	if _, err := p.expect(KwINTO); err != nil {
		return nil, err
	}
	tblName, err := p.expectIdent()
	if err != nil {
		return nil, err
	}
	stmt := &InsertStmt{TableName: tblName}
	if p.cur.Kind == TokLParen {
		cols, err := p.parseIdentList()
		if err != nil {
			return nil, err
		}
		stmt.Columns = cols
	}

	if p.cur.Kind == KwVALUES {
		p.advance()
		for {
			if _, err := p.expect(TokLParen); err != nil {
				return nil, err
			}
			var rowExprs []Expr
			for {
				e, err := p.parseExpr(precLowest)
				if err != nil {
					return nil, err
				}
				rowExprs = append(rowExprs, e)
				if p.cur.Kind == TokComma {
					p.advance()
					continue
				}
				break
			}
			if _, err := p.expect(TokRParen); err != nil {
				return nil, err
			}
			stmt.Values = append(stmt.Values, rowExprs)
			if p.cur.Kind == TokComma {
				p.advance()
				continue
			}
			break
		}
	} else if p.cur.Kind == KwSELECT || p.cur.Kind == KwWITH {
		sel, err := p.parseSelectStmt()
		if err != nil {
			return nil, err
		}
		stmt.Select = sel
	} else {
		return nil, p.errorf("expected VALUES or SELECT in INSERT, got %q", p.cur.Text)
	}

	if p.cur.Kind == KwRETURNING {
		p.advance()
		items, err := p.parseSelectItems()
		if err != nil {
			return nil, err
		}
		stmt.Returning = items
	}
	return stmt, nil
}

func (p *parser) parseUpdateStmt() (*UpdateStmt, error) {
	p.advance() // UPDATE
	tblName, err := p.expectIdent()
	if err != nil {
		return nil, err
	}
	stmt := &UpdateStmt{TableName: tblName}
	if p.cur.Kind == KwAS {
		p.advance()
		stmt.Alias, err = p.expectIdent()
		if err != nil {
			return nil, err
		}
	} else if p.cur.Kind == TokIdent {
		stmt.Alias = p.advance().Text
	}
	if _, err := p.expect(KwSET); err != nil {
		return nil, err
	}
	for {
		col, err := p.expectIdent()
		if err != nil {
			return nil, err
		}
		if _, err := p.expect(TokEq); err != nil {
			return nil, err
		}
		val, err := p.parseExpr(precLowest)
		if err != nil {
			return nil, err
		}
		stmt.Assignments = append(stmt.Assignments, UpdateAssign{Column: col, Value: val})
		if p.cur.Kind == TokComma {
			p.advance()
			continue
		}
		break
	}
	if p.cur.Kind == KwWHERE {
		p.advance()
		stmt.Where, err = p.parseExpr(precLowest)
		if err != nil {
			return nil, err
		}
	}
	if p.cur.Kind == KwRETURNING {
		p.advance()
		stmt.Returning, err = p.parseSelectItems()
		if err != nil {
			return nil, err
		}
	}
	return stmt, nil
}

func (p *parser) parseDeleteStmt() (*DeleteStmt, error) {
	p.advance() // DELETE
	if _, err := p.expect(KwFROM); err != nil {
		return nil, err
	}
	tblName, err := p.expectIdent()
	if err != nil {
		return nil, err
	}
	stmt := &DeleteStmt{TableName: tblName}
	if p.cur.Kind == KwAS {
		p.advance()
		stmt.Alias, err = p.expectIdent()
		if err != nil {
			return nil, err
		}
	} else if p.cur.Kind == TokIdent {
		stmt.Alias = p.advance().Text
	}
	if p.cur.Kind == KwWHERE {
		p.advance()
		stmt.Where, err = p.parseExpr(precLowest)
		if err != nil {
			return nil, err
		}
	}
	if p.cur.Kind == KwRETURNING {
		p.advance()
		stmt.Returning, err = p.parseSelectItems()
		if err != nil {
			return nil, err
		}
	}
	return stmt, nil
}

// --- SELECT Parsing ---

func (p *parser) parseSelectStmt() (*SelectStmt, error) {
	var ctes []CTE
	if p.cur.Kind == KwWITH {
		p.advance()
		for {
			cteName, err := p.expectIdent()
			if err != nil {
				return nil, err
			}
			if _, err := p.expect(KwAS); err != nil {
				return nil, err
			}
			if _, err := p.expect(TokLParen); err != nil {
				return nil, err
			}
			q, err := p.parseSelectStmt()
			if err != nil {
				return nil, err
			}
			if _, err := p.expect(TokRParen); err != nil {
				return nil, err
			}
			ctes = append(ctes, CTE{Name: cteName, Query: q})
			if p.cur.Kind == TokComma {
				p.advance()
				continue
			}
			break
		}
	}

	left, err := p.parseSelectCore()
	if err != nil {
		return nil, err
	}
	left.CTEs = ctes

	// Optional set operations (UNION [ALL] | INTERSECT | EXCEPT)
	cur := left
	for p.cur.Kind == KwUNION || p.cur.Kind == KwINTERSECT || p.cur.Kind == KwEXCEPT {
		op := SetOpNone
		switch p.cur.Kind {
		case KwUNION:
			p.advance()
			if p.cur.Kind == KwALL {
				p.advance()
				op = SetOpUnionAll
			} else {
				if p.cur.Kind == KwDISTINCT {
					p.advance()
				}
				op = SetOpUnion
			}
		case KwINTERSECT:
			p.advance()
			op = SetOpIntersect
		case KwEXCEPT:
			p.advance()
			op = SetOpExcept
		}
		right, err := p.parseSelectCore()
		if err != nil {
			return nil, err
		}
		cur.SetOp = op
		cur.SetRight = right
		cur = right
	}

	// Trailing ORDER BY / LIMIT / OFFSET apply to the overall select (or set op result).
	if p.cur.Kind == KwORDER {
		p.advance()
		if _, err := p.expect(KwBY); err != nil {
			return nil, err
		}
		orderBy, err := p.parseOrderByList()
		if err != nil {
			return nil, err
		}
		left.OrderBy = orderBy
	}
	if p.cur.Kind == KwLIMIT {
		p.advance()
		lim, err := p.parseExpr(precLowest)
		if err != nil {
			return nil, err
		}
		left.Limit = lim
	}
	if p.cur.Kind == KwOFFSET {
		p.advance()
		off, err := p.parseExpr(precLowest)
		if err != nil {
			return nil, err
		}
		left.Offset = off
	}
	return left, nil
}

func (p *parser) parseSelectCore() (*SelectStmt, error) {
	if _, err := p.expect(KwSELECT); err != nil {
		return nil, err
	}
	stmt := &SelectStmt{}
	if p.cur.Kind == KwDISTINCT {
		stmt.Distinct = true
		p.advance()
	} else if p.cur.Kind == KwALL {
		p.advance()
	}

	items, err := p.parseSelectItems()
	if err != nil {
		return nil, err
	}
	stmt.Columns = items

	if p.cur.Kind == KwFROM {
		p.advance()
		from, err := p.parseFromClause()
		if err != nil {
			return nil, err
		}
		stmt.From = from
	}
	if p.cur.Kind == KwWHERE {
		p.advance()
		stmt.Where, err = p.parseExpr(precLowest)
		if err != nil {
			return nil, err
		}
	}
	if p.cur.Kind == KwGROUP {
		p.advance()
		if _, err := p.expect(KwBY); err != nil {
			return nil, err
		}
		for {
			e, err := p.parseExpr(precLowest)
			if err != nil {
				return nil, err
			}
			stmt.GroupBy = append(stmt.GroupBy, e)
			if p.cur.Kind == TokComma {
				p.advance()
				continue
			}
			break
		}
	}
	if p.cur.Kind == KwHAVING {
		p.advance()
		stmt.Having, err = p.parseExpr(precLowest)
		if err != nil {
			return nil, err
		}
	}
	return stmt, nil
}

func (p *parser) parseSelectItems() ([]SelectItem, error) {
	var items []SelectItem
	for {
		var item SelectItem
		if p.cur.Kind == TokStar {
			p.advance()
			item.Star = true
		} else if p.cur.Kind == TokIdent && p.peek.Kind == TokDot {
			// Could be tbl.* OR tbl.col — peek carefully
			savedName := p.advance().Text
			p.advance() // consume '.'
			if p.cur.Kind == TokStar {
				p.advance()
				item.Star = true
				item.StarTable = savedName
			} else {
				colName, err := p.expectIdent()
				if err != nil {
					return nil, err
				}
				// Re-enter expression parsing with IdentExpr as the left prefix!
				expr, err := p.parseExprContinuing(&IdentExpr{Table: savedName, Name: colName}, precLowest)
				if err != nil {
					return nil, err
				}
				item.Expr = expr
				item.Alias, err = p.parseOptionalAlias()
				if err != nil {
					return nil, err
				}
			}
		} else {
			expr, err := p.parseExpr(precLowest)
			if err != nil {
				return nil, err
			}
			item.Expr = expr
			item.Alias, err = p.parseOptionalAlias()
			if err != nil {
				return nil, err
			}
		}
		items = append(items, item)
		if p.cur.Kind == TokComma {
			p.advance()
			continue
		}
		break
	}
	return items, nil
}

func (p *parser) parseOptionalAlias() (string, error) {
	if p.cur.Kind == KwAS {
		p.advance()
		return p.expectIdent()
	}
	if p.cur.Kind == TokIdent {
		return p.advance().Text, nil
	}
	return "", nil
}

func (p *parser) parseFromClause() (TableRef, error) {
	left, err := p.parseTableFactor()
	if err != nil {
		return nil, err
	}
	for {
		// Comma join (implicit CROSS JOIN)
		if p.cur.Kind == TokComma {
			p.advance()
			right, err := p.parseTableFactor()
			if err != nil {
				return nil, err
			}
			left = &JoinTableRef{Left: left, Right: right, JoinType: JoinCross}
			continue
		}

		// Explicit JOIN
		jtype, isJoin := p.tryParseJoinType()
		if !isJoin {
			break
		}
		right, err := p.parseTableFactor()
		if err != nil {
			return nil, err
		}
		j := &JoinTableRef{Left: left, Right: right, JoinType: jtype}
		if p.cur.Kind == KwON {
			p.advance()
			j.On, err = p.parseExpr(precLowest)
			if err != nil {
				return nil, err
			}
		} else if p.cur.Kind == KwUSING {
			p.advance()
			j.Using, err = p.parseIdentList()
			if err != nil {
				return nil, err
			}
		}
		left = j
	}
	return left, nil
}

func (p *parser) tryParseJoinType() (JoinType, bool) {
	switch p.cur.Kind {
	case KwJOIN:
		p.advance()
		return JoinInner, true
	case KwINNER:
		p.advance()
		if p.cur.Kind == KwJOIN {
			p.advance()
		}
		return JoinInner, true
	case KwLEFT:
		p.advance()
		if p.cur.Kind == KwOUTER {
			p.advance()
		}
		if p.cur.Kind == KwJOIN {
			p.advance()
		}
		return JoinLeft, true
	case KwRIGHT:
		p.advance()
		if p.cur.Kind == KwOUTER {
			p.advance()
		}
		if p.cur.Kind == KwJOIN {
			p.advance()
		}
		return JoinRight, true
	case KwFULL:
		p.advance()
		if p.cur.Kind == KwOUTER {
			p.advance()
		}
		if p.cur.Kind == KwJOIN {
			p.advance()
		}
		return JoinFull, true
	case KwCROSS:
		p.advance()
		if p.cur.Kind == KwJOIN {
			p.advance()
		}
		return JoinCross, true
	default:
		return JoinInner, false
	}
}

func (p *parser) parseTableFactor() (TableRef, error) {
	if p.cur.Kind == TokLParen {
		p.advance()
		if p.cur.Kind == KwSELECT || p.cur.Kind == KwWITH {
			sub, err := p.parseSelectStmt()
			if err != nil {
				return nil, err
			}
			if _, err := p.expect(TokRParen); err != nil {
				return nil, err
			}
			alias, err := p.parseOptionalAlias()
			if err != nil {
				return nil, err
			}
			return &SubqueryTableRef{Query: sub, Alias: alias}, nil
		}
		// Parenthesized join expression
		inner, err := p.parseFromClause()
		if err != nil {
			return nil, err
		}
		if _, err := p.expect(TokRParen); err != nil {
			return nil, err
		}
		return inner, nil
	}

	name, err := p.expectIdent()
	if err != nil {
		return nil, err
	}
	alias, err := p.parseOptionalAlias()
	if err != nil {
		return nil, err
	}
	return &TableNameRef{Name: name, Alias: alias}, nil
}

func (p *parser) parseOrderByList() ([]OrderByItem, error) {
	var list []OrderByItem
	for {
		e, err := p.parseExpr(precLowest)
		if err != nil {
			return nil, err
		}
		item := OrderByItem{Expr: e}
		if p.cur.Kind == KwASC {
			p.advance()
		} else if p.cur.Kind == KwDESC {
			item.Desc = true
			p.advance()
		}
		if p.cur.Kind == KwNULLS {
			p.advance()
			if p.cur.Kind == KwFIRST {
				b := true
				item.NullsFirst = &b
				p.advance()
			} else if p.cur.Kind == KwLAST {
				b := false
				item.NullsFirst = &b
				p.advance()
			} else {
				return nil, p.errorf("expected FIRST or LAST after NULLS")
			}
		}
		list = append(list, item)
		if p.cur.Kind == TokComma {
			p.advance()
			continue
		}
		break
	}
	return list, nil
}

func (p *parser) parseIdentList() ([]string, error) {
	if _, err := p.expect(TokLParen); err != nil {
		return nil, err
	}
	var cols []string
	for {
		name, err := p.expectIdent()
		if err != nil {
			return nil, err
		}
		cols = append(cols, name)
		if p.cur.Kind == TokComma {
			p.advance()
			continue
		}
		break
	}
	if _, err := p.expect(TokRParen); err != nil {
		return nil, err
	}
	return cols, nil
}

// --- Pratt Expression Parser ---

const (
	precLowest     = 1
	precOr         = 2
	precAnd        = 3
	precNot        = 4
	precCompare    = 5  // =, !=, <, <=, >, >=, IS, IN, BETWEEN, LIKE
	precConcat     = 6  // ||
	precAdd        = 7  // +, -
	precMul        = 8  // *, /, %
	precUnary      = 9  // -x, +x
	precAtTimeZone = 10 // AT TIME ZONE
)

func infixPrecedence(k TokenKind) int {
	switch k {
	case KwOR:
		return precOr
	case KwAND:
		return precAnd
	case TokEq, TokNeq, TokLt, TokLte, TokGt, TokGte, KwIS, KwIN, KwBETWEEN, KwLIKE, KwILIKE, KwNOT:
		return precCompare
	case TokConcat:
		return precConcat
	case TokPlus, TokMinus:
		return precAdd
	case TokStar, TokSlash, TokPercent:
		return precMul
	default:
		return 0
	}
}

func (p *parser) parseExpr(minPrec int) (Expr, error) {
	left, err := p.parsePrefix()
	if err != nil {
		return nil, err
	}
	return p.parseExprContinuing(left, minPrec)
}

func (p *parser) parseExprContinuing(left Expr, minPrec int) (Expr, error) {
	for {
		isAtTZ := p.cur.Kind == TokIdent && strings.EqualFold(p.cur.Text, "AT") &&
			p.peek.Kind == TokIdent && strings.EqualFold(p.peek.Text, "TIME")
		prec := infixPrecedence(p.cur.Kind)
		if isAtTZ {
			prec = precAtTimeZone
		}
		if prec == 0 || prec < minPrec {
			break
		}

		if isAtTZ {
			p.advance() // AT
			p.advance() // TIME
			if p.cur.Kind != TokIdent || !strings.EqualFold(p.cur.Text, "ZONE") {
				return nil, p.errorf("expected ZONE after AT TIME, got %q", p.cur.Text)
			}
			p.advance() // ZONE
			zoneExpr, err := p.parseExpr(precAtTimeZone + 1)
			if err != nil {
				return nil, err
			}
			left = &AtTimeZoneExpr{Expr: left, Zone: zoneExpr}
			continue
		}

		// Handle NOT IN / NOT BETWEEN / NOT LIKE / NOT ILIKE
		if p.cur.Kind == KwNOT {
			switch p.peek.Kind {
			case KwIN, KwBETWEEN, KwLIKE, KwILIKE:
				p.advance() // consume NOT
				var err error
				left, err = p.parseSpecialInfix(left, true)
				if err != nil {
					return nil, err
				}
				continue
			default:
				return left, nil
			}
		}

		switch p.cur.Kind {
		case KwIS:
			p.advance()
			not := false
			if p.cur.Kind == KwNOT {
				not = true
				p.advance()
			}
			if _, err := p.expect(KwNULL); err != nil {
				return nil, err
			}
			left = &IsNullExpr{Expr: left, Not: not}

		case KwIN, KwBETWEEN, KwLIKE, KwILIKE:
			var err error
			left, err = p.parseSpecialInfix(left, false)
			if err != nil {
				return nil, err
			}

		default:
			op := p.advance().Kind
			right, err := p.parseExpr(prec + 1)
			if err != nil {
				return nil, err
			}
			left = &BinaryExpr{Op: op, Left: left, Right: right}
		}
	}
	return left, nil
}

func (p *parser) parseSpecialInfix(left Expr, not bool) (Expr, error) {
	switch p.cur.Kind {
	case KwIN:
		p.advance()
		if _, err := p.expect(TokLParen); err != nil {
			return nil, err
		}
		if p.cur.Kind == KwSELECT || p.cur.Kind == KwWITH {
			sub, err := p.parseSelectStmt()
			if err != nil {
				return nil, err
			}
			if _, err := p.expect(TokRParen); err != nil {
				return nil, err
			}
			return &InExpr{Expr: left, Not: not, Subquery: sub}, nil
		}
		var list []Expr
		if p.cur.Kind != TokRParen {
			for {
				e, err := p.parseExpr(precLowest)
				if err != nil {
					return nil, err
				}
				list = append(list, e)
				if p.cur.Kind == TokComma {
					p.advance()
					continue
				}
				break
			}
		}
		if _, err := p.expect(TokRParen); err != nil {
			return nil, err
		}
		return &InExpr{Expr: left, Not: not, List: list}, nil

	case KwBETWEEN:
		p.advance()
		// Parse low/high above precAnd so the AND of BETWEEN isn't consumed as boolean AND!
		low, err := p.parseExpr(precCompare)
		if err != nil {
			return nil, err
		}
		if _, err := p.expect(KwAND); err != nil {
			return nil, err
		}
		high, err := p.parseExpr(precCompare)
		if err != nil {
			return nil, err
		}
		return &BetweenExpr{Expr: left, Not: not, Low: low, High: high}, nil

	case KwLIKE, KwILIKE:
		ci := p.cur.Kind == KwILIKE
		p.advance()
		pat, err := p.parseExpr(precCompare + 1)
		if err != nil {
			return nil, err
		}
		return &LikeExpr{Expr: left, Pattern: pat, Not: not, CaseInsensitive: ci}, nil
	}
	return nil, p.errorf("unexpected token %q", p.cur.Text)
}

func (p *parser) parsePrefix() (Expr, error) {
	tok := p.cur
	switch tok.Kind {
	case TokInt:
		p.advance()
		v, err := strconv.ParseInt(tok.Text, 10, 64)
		if err != nil {
			// Overflow into float64 if very large integer literal
			fv, ferr := strconv.ParseFloat(tok.Text, 64)
			if ferr != nil {
				return nil, p.errorf("invalid integer literal %q", tok.Text)
			}
			return &LiteralExpr{Val: types.FloatValue(fv)}, nil
		}
		return &LiteralExpr{Val: types.IntValue(v)}, nil

	case TokFloat:
		p.advance()
		v, err := strconv.ParseFloat(tok.Text, 64)
		if err != nil {
			return nil, p.errorf("invalid float literal %q", tok.Text)
		}
		return &LiteralExpr{Val: types.FloatValue(v)}, nil

	case TokString:
		p.advance()
		return &LiteralExpr{Val: types.TextValue(tok.Text)}, nil

	case KwTRUE:
		p.advance()
		return &LiteralExpr{Val: types.BoolValue(true)}, nil

	case KwFALSE:
		p.advance()
		return &LiteralExpr{Val: types.BoolValue(false)}, nil

	case KwNULL:
		p.advance()
		return &LiteralExpr{Val: types.NullValue()}, nil

	case KwDEFAULT:
		p.advance()
		return &DefaultValueExpr{}, nil

	case KwCURRENT_TIMESTAMP:
		p.advance()
		if p.cur.Kind == TokLParen {
			p.advance()
			if p.cur.Kind == TokInt {
				p.advance()
			}
			if _, err := p.expect(TokRParen); err != nil {
				return nil, err
			}
		}
		return &CallExpr{Name: "CURRENT_TIMESTAMP"}, nil

	case TokParam:
		p.advance()
		idx, err := strconv.Atoi(tok.Text)
		if err != nil || idx <= 0 {
			return nil, p.errorf("invalid parameter index %q", tok.Text)
		}
		return &ParamExpr{Index: idx}, nil

	case TokMinus, TokPlus:
		p.advance()
		inner, err := p.parseExpr(precUnary)
		if err != nil {
			return nil, err
		}
		// Fold negative numeric literal immediately for cleaner AST & index bounds.
		if tok.Kind == TokMinus {
			if lit, ok := inner.(*LiteralExpr); ok {
				if lit.Val.Type == types.TypeInt {
					return &LiteralExpr{Val: types.IntValue(-lit.Val.Int)}, nil
				}
				if lit.Val.Type == types.TypeFloat {
					return &LiteralExpr{Val: types.FloatValue(-lit.Val.AsFloat())}, nil
				}
			}
		}
		return &UnaryExpr{Op: tok.Kind, Expr: inner}, nil

	case KwNOT:
		p.advance()
		if p.cur.Kind == KwEXISTS {
			p.advance()
			if _, err := p.expect(TokLParen); err != nil {
				return nil, err
			}
			sub, err := p.parseSelectStmt()
			if err != nil {
				return nil, err
			}
			if _, err := p.expect(TokRParen); err != nil {
				return nil, err
			}
			return &ExistsExpr{Query: sub, Not: true}, nil
		}
		inner, err := p.parseExpr(precNot)
		if err != nil {
			return nil, err
		}
		return &UnaryExpr{Op: KwNOT, Expr: inner}, nil

	case KwEXISTS:
		p.advance()
		if _, err := p.expect(TokLParen); err != nil {
			return nil, err
		}
		sub, err := p.parseSelectStmt()
		if err != nil {
			return nil, err
		}
		if _, err := p.expect(TokRParen); err != nil {
			return nil, err
		}
		return &ExistsExpr{Query: sub, Not: false}, nil

	case KwCASE:
		return p.parseCaseExpr()

	case KwCAST:
		p.advance()
		if _, err := p.expect(TokLParen); err != nil {
			return nil, err
		}
		expr, err := p.parseExpr(precLowest)
		if err != nil {
			return nil, err
		}
		if _, err := p.expect(KwAS); err != nil {
			return nil, err
		}
		dt, err := p.parseDataType()
		if err != nil {
			return nil, err
		}
		if _, err := p.expect(TokRParen); err != nil {
			return nil, err
		}
		return &CastExpr{Expr: expr, Target: dt}, nil

	case TokLParen:
		p.advance()
		if p.cur.Kind == KwSELECT || p.cur.Kind == KwWITH {
			sub, err := p.parseSelectStmt()
			if err != nil {
				return nil, err
			}
			if _, err := p.expect(TokRParen); err != nil {
				return nil, err
			}
			return &SubqueryExpr{Query: sub}, nil
		}
		inner, err := p.parseExpr(precLowest)
		if err != nil {
			return nil, err
		}
		if _, err := p.expect(TokRParen); err != nil {
			return nil, err
		}
		return inner, nil

	case TokIdent, KwLEFT, KwRIGHT, KwREPLACE_UNUSED_GUARD:
		// Fall through to ident / function call parsing below
	}

	// Identifier or Function call (also allow LEFT/RIGHT as string functions when followed by '(')
	if tok.Kind == TokIdent || ((tok.Kind == KwLEFT || tok.Kind == KwRIGHT) && p.peek.Kind == TokLParen) ||
		tok.Kind == KwKEY || tok.Kind == KwFIRST || tok.Kind == KwLAST || tok.Kind == KwOFFSET {
		// SQL EXTRACT(field FROM expr)
		if tok.Kind == TokIdent && strings.EqualFold(tok.Text, "EXTRACT") && p.peek.Kind == TokLParen {
			return p.parseExtractExpr()
		}
		// Typed timestamp literals: TIMESTAMPTZ '...', TIMESTAMP '...', TIMESTAMP [WITH|WITHOUT] TIME ZONE '...'
		if tok.Kind == TokIdent && strings.EqualFold(tok.Text, "TIMESTAMPTZ") && p.peek.Kind == TokString {
			p.advance()
			s := p.advance().Text
			return &CastExpr{Expr: &LiteralExpr{Val: types.TextValue(s)}, Target: types.TypeTimestamptz}, nil
		}
		if tok.Kind == TokIdent && strings.EqualFold(tok.Text, "TIMESTAMP") {
			if p.peek.Kind == TokString {
				p.advance()
				s := p.advance().Text
				return &CastExpr{Expr: &LiteralExpr{Val: types.TextValue(s)}, Target: types.TypeTimestamp}, nil
			}
			if p.peek.Kind == KwWITH || (p.peek.Kind == TokIdent && strings.EqualFold(p.peek.Text, "WITHOUT")) {
				p.advance() // TIMESTAMP
				isWith := p.cur.Kind == KwWITH
				p.advance() // WITH or WITHOUT
				if p.cur.Kind != TokIdent || !strings.EqualFold(p.cur.Text, "TIME") {
					return nil, p.errorf("expected TIME in TIMESTAMP literal, got %q", p.cur.Text)
				}
				p.advance()
				if p.cur.Kind != TokIdent || !strings.EqualFold(p.cur.Text, "ZONE") {
					return nil, p.errorf("expected ZONE in TIMESTAMP literal, got %q", p.cur.Text)
				}
				p.advance()
				strTok, err := p.expect(TokString)
				if err != nil {
					return nil, err
				}
				target := types.TypeTimestamp
				if isWith {
					target = types.TypeTimestamptz
				}
				return &CastExpr{Expr: &LiteralExpr{Val: types.TextValue(strTok.Text)}, Target: target}, nil
			}
		}
		name := p.advance().Text
		if p.cur.Kind == TokLParen {
			return p.parseCallExpr(name)
		}
		if p.cur.Kind == TokDot {
			p.advance()
			col, err := p.expectIdent()
			if err != nil {
				return nil, err
			}
			return &IdentExpr{Table: name, Name: col}, nil
		}
		return &IdentExpr{Name: name}, nil
	}

	return nil, p.errorf("unexpected token %q in expression", tok.Text)
}

// sentinel to keep switch tidy
const KwREPLACE_UNUSED_GUARD TokenKind = -1

func (p *parser) parseExtractExpr() (*ExtractExpr, error) {
	p.advance() // EXTRACT
	if _, err := p.expect(TokLParen); err != nil {
		return nil, err
	}
	if p.cur.Kind != TokIdent {
		return nil, p.errorf("expected date/time field name in EXTRACT, got %q", p.cur.Text)
	}
	field := strings.ToUpper(p.advance().Text)
	if _, err := p.expect(KwFROM); err != nil {
		return nil, err
	}
	expr, err := p.parseExpr(precLowest)
	if err != nil {
		return nil, err
	}
	if _, err := p.expect(TokRParen); err != nil {
		return nil, err
	}
	return &ExtractExpr{Field: field, Expr: expr}, nil
}

func (p *parser) parseCallExpr(name string) (*CallExpr, error) {
	p.advance() // '('
	call := &CallExpr{Name: strings.ToUpper(name)}
	if p.cur.Kind == TokRParen {
		p.advance()
		return call, nil
	}
	if p.cur.Kind == TokStar {
		p.advance()
		call.Star = true
		if _, err := p.expect(TokRParen); err != nil {
			return nil, err
		}
		return call, nil
	}
	if p.cur.Kind == KwDISTINCT {
		call.Distinct = true
		p.advance()
	}
	for {
		arg, err := p.parseExpr(precLowest)
		if err != nil {
			return nil, err
		}
		call.Args = append(call.Args, arg)
		if p.cur.Kind == TokComma {
			p.advance()
			continue
		}
		break
	}
	if _, err := p.expect(TokRParen); err != nil {
		return nil, err
	}
	return call, nil
}

func (p *parser) parseCaseExpr() (*CaseExpr, error) {
	p.advance() // CASE
	ce := &CaseExpr{}
	if p.cur.Kind != KwWHEN {
		op, err := p.parseExpr(precLowest)
		if err != nil {
			return nil, err
		}
		ce.Operand = op
	}
	for p.cur.Kind == KwWHEN {
		p.advance()
		w, err := p.parseExpr(precLowest)
		if err != nil {
			return nil, err
		}
		if _, err := p.expect(KwTHEN); err != nil {
			return nil, err
		}
		t, err := p.parseExpr(precLowest)
		if err != nil {
			return nil, err
		}
		ce.Whens = append(ce.Whens, CaseWhen{When: w, Then: t})
	}
	if p.cur.Kind == KwELSE {
		p.advance()
		e, err := p.parseExpr(precLowest)
		if err != nil {
			return nil, err
		}
		ce.Else = e
	}
	if _, err := p.expect(KwEND); err != nil {
		return nil, err
	}
	return ce, nil
}
