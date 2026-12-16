package sql

import (
	"fmt"
	"strings"
)

// TokenKind identifies the syntactic category of a SQL token.
type TokenKind int

const (
	TokEOF TokenKind = iota
	TokIllegal

	// Literals & Identifiers
	TokIdent
	TokInt
	TokFloat
	TokString
	TokParam // $1 or ?

	// Punctuation & Operators
	TokLParen    // (
	TokRParen    // )
	TokComma     // ,
	TokSemicolon // ;
	TokDot       // .
	TokPlus      // +
	TokMinus     // -
	TokStar      // *
	TokSlash     // /
	TokPercent   // %
	TokConcat    // ||
	TokEq        // =
	TokNeq       // != or <>
	TokLt        // <
	TokLte       // <=
	TokGt        // >
	TokGte       // >=

	// Keywords
	KwSELECT
	KwFROM
	KwWHERE
	KwAS
	KwAND
	KwOR
	KwNOT
	KwNULL
	KwTRUE
	KwFALSE
	KwIS
	KwIN
	KwBETWEEN
	KwLIKE
	KwILIKE
	KwCASE
	KwWHEN
	KwTHEN
	KwELSE
	KwEND
	KwCAST
	KwDISTINCT
	KwALL
	KwORDER
	KwBY
	KwASC
	KwDESC
	KwNULLS
	KwFIRST
	KwLAST
	KwLIMIT
	KwOFFSET
	KwGROUP
	KwHAVING
	KwJOIN
	KwINNER
	KwLEFT
	KwRIGHT
	KwFULL
	KwOUTER
	KwCROSS
	KwON
	KwUSING
	KwUNION
	KwINTERSECT
	KwEXCEPT
	KwEXISTS
	KwWITH
	KwINSERT
	KwINTO
	KwVALUES
	KwUPDATE
	KwSET
	KwDELETE
	KwRETURNING
	KwCREATE
	KwDROP
	KwALTER
	KwTABLE
	KwINDEX
	KwUNIQUE
	KwPRIMARY
	KwKEY
	KwAUTO_INCREMENT
	KwDEFAULT
	KwIF
	KwADD
	KwCOLUMN
	KwRENAME
	KwTO
	KwBEGIN
	KwTRANSACTION
	KwCOMMIT
	KwROLLBACK
	KwEXPLAIN
	KwANALYZE
	KwVACUUM
	KwCHECKPOINT
	KwSHOW
	KwTABLES
	KwINDEXES
	KwCONSTRAINTS
	KwDESCRIBE
	KwCONSTRAINT
	KwCHECK
	KwGENERATED
	KwALWAYS
	KwIDENTITY
	KwCOPY
	KwFOREIGN
	KwREFERENCES
	KwCURRENT_TIMESTAMP
)

var keywords = map[string]TokenKind{
	"SELECT":            KwSELECT,
	"FROM":              KwFROM,
	"WHERE":             KwWHERE,
	"AS":                KwAS,
	"AND":               KwAND,
	"OR":                KwOR,
	"NOT":               KwNOT,
	"NULL":              KwNULL,
	"TRUE":              KwTRUE,
	"FALSE":             KwFALSE,
	"IS":                KwIS,
	"IN":                KwIN,
	"BETWEEN":           KwBETWEEN,
	"LIKE":              KwLIKE,
	"ILIKE":             KwILIKE,
	"CASE":              KwCASE,
	"WHEN":              KwWHEN,
	"THEN":              KwTHEN,
	"ELSE":              KwELSE,
	"END":               KwEND,
	"CAST":              KwCAST,
	"DISTINCT":          KwDISTINCT,
	"ALL":               KwALL,
	"ORDER":             KwORDER,
	"BY":                KwBY,
	"ASC":               KwASC,
	"DESC":              KwDESC,
	"NULLS":             KwNULLS,
	"FIRST":             KwFIRST,
	"LAST":              KwLAST,
	"LIMIT":             KwLIMIT,
	"OFFSET":            KwOFFSET,
	"GROUP":             KwGROUP,
	"HAVING":            KwHAVING,
	"JOIN":              KwJOIN,
	"INNER":             KwINNER,
	"LEFT":              KwLEFT,
	"RIGHT":             KwRIGHT,
	"FULL":              KwFULL,
	"OUTER":             KwOUTER,
	"CROSS":             KwCROSS,
	"ON":                KwON,
	"USING":             KwUSING,
	"UNION":             KwUNION,
	"INTERSECT":         KwINTERSECT,
	"EXCEPT":            KwEXCEPT,
	"EXISTS":            KwEXISTS,
	"WITH":              KwWITH,
	"INSERT":            KwINSERT,
	"INTO":              KwINTO,
	"VALUES":            KwVALUES,
	"UPDATE":            KwUPDATE,
	"SET":               KwSET,
	"DELETE":            KwDELETE,
	"RETURNING":         KwRETURNING,
	"CREATE":            KwCREATE,
	"DROP":              KwDROP,
	"ALTER":             KwALTER,
	"TABLE":             KwTABLE,
	"INDEX":             KwINDEX,
	"UNIQUE":            KwUNIQUE,
	"PRIMARY":           KwPRIMARY,
	"KEY":               KwKEY,
	"AUTO_INCREMENT":    KwAUTO_INCREMENT,
	"AUTOINCREMENT":     KwAUTO_INCREMENT,
	"DEFAULT":           KwDEFAULT,
	"IF":                KwIF,
	"ADD":               KwADD,
	"COLUMN":            KwCOLUMN,
	"RENAME":            KwRENAME,
	"TO":                KwTO,
	"BEGIN":             KwBEGIN,
	"TRANSACTION":       KwTRANSACTION,
	"COMMIT":            KwCOMMIT,
	"ROLLBACK":          KwROLLBACK,
	"EXPLAIN":           KwEXPLAIN,
	"ANALYZE":           KwANALYZE,
	"VACUUM":            KwVACUUM,
	"CHECKPOINT":        KwCHECKPOINT,
	"SHOW":              KwSHOW,
	"TABLES":            KwTABLES,
	"INDEXES":           KwINDEXES,
	"CONSTRAINTS":       KwCONSTRAINTS,
	"DESCRIBE":          KwDESCRIBE,
	"CONSTRAINT":        KwCONSTRAINT,
	"CHECK":             KwCHECK,
	"GENERATED":         KwGENERATED,
	"ALWAYS":            KwALWAYS,
	"IDENTITY":          KwIDENTITY,
	"COPY":              KwCOPY,
	"FOREIGN":           KwFOREIGN,
	"REFERENCES":        KwREFERENCES,
	"CURRENT_TIMESTAMP": KwCURRENT_TIMESTAMP,
}

// Token is a single lexical unit with source position.
type Token struct {
	Kind TokenKind
	Text string
	Pos  int
	Line int
	Col  int
}

// Lexer scans SQL input into Tokens.
type Lexer struct {
	src        string
	pos        int
	line       int
	col        int
	paramCount int
}

func NewLexer(src string) *Lexer {
	return &Lexer{src: src, line: 1, col: 1}
}

func (l *Lexer) Source() string {
	return l.src
}

func (l *Lexer) NextToken() Token {
	l.skipWhitespaceAndComments()
	if l.pos >= len(l.src) {
		return Token{Kind: TokEOF, Pos: l.pos, Line: l.line, Col: l.col}
	}

	startPos, startLine, startCol := l.pos, l.line, l.col
	ch := l.src[l.pos]

	// Single-quoted string literal
	if ch == '\'' {
		return l.scanString(startPos, startLine, startCol)
	}
	// Double-quoted or backtick identifier
	if ch == '"' || ch == '`' {
		return l.scanQuotedIdent(ch, startPos, startLine, startCol)
	}
	// Positional parameter ? or $1
	if ch == '?' {
		l.advance()
		l.paramCount++
		return Token{Kind: TokParam, Text: fmt.Sprintf("%d", l.paramCount), Pos: startPos, Line: startLine, Col: startCol}
	}
	if ch == '$' {
		// Positional parameter ($1, $2, ...)
		if l.pos+1 < len(l.src) && isDigit(l.src[l.pos+1]) {
			l.advance()
			numStart := l.pos
			for l.pos < len(l.src) && isDigit(l.src[l.pos]) {
				l.advance()
			}
			return Token{Kind: TokParam, Text: l.src[numStart:l.pos], Pos: startPos, Line: startLine, Col: startCol}
		}
		// PostgreSQL dollar-quoted string literal: $$...$$ or $tag$...$tag$
		if tok, ok := l.tryScanDollarString(startPos, startLine, startCol); ok {
			return tok
		}
		l.advance()
		return Token{Kind: TokIllegal, Text: "$", Pos: startPos, Line: startLine, Col: startCol}
	}
	// Number literal
	if isDigit(ch) || (ch == '.' && l.pos+1 < len(l.src) && isDigit(l.src[l.pos+1])) {
		return l.scanNumber(startPos, startLine, startCol)
	}
	// Identifier or keyword
	if isIdentStart(ch) {
		return l.scanIdentOrKeyword(startPos, startLine, startCol)
	}

	// Operators & punctuation
	l.advance()
	switch ch {
	case '(':
		return Token{Kind: TokLParen, Text: "(", Pos: startPos, Line: startLine, Col: startCol}
	case ')':
		return Token{Kind: TokRParen, Text: ")", Pos: startPos, Line: startLine, Col: startCol}
	case ',':
		return Token{Kind: TokComma, Text: ",", Pos: startPos, Line: startLine, Col: startCol}
	case ';':
		return Token{Kind: TokSemicolon, Text: ";", Pos: startPos, Line: startLine, Col: startCol}
	case '.':
		return Token{Kind: TokDot, Text: ".", Pos: startPos, Line: startLine, Col: startCol}
	case '+':
		return Token{Kind: TokPlus, Text: "+", Pos: startPos, Line: startLine, Col: startCol}
	case '-':
		return Token{Kind: TokMinus, Text: "-", Pos: startPos, Line: startLine, Col: startCol}
	case '*':
		return Token{Kind: TokStar, Text: "*", Pos: startPos, Line: startLine, Col: startCol}
	case '/':
		return Token{Kind: TokSlash, Text: "/", Pos: startPos, Line: startLine, Col: startCol}
	case '%':
		return Token{Kind: TokPercent, Text: "%", Pos: startPos, Line: startLine, Col: startCol}
	case '=':
		return Token{Kind: TokEq, Text: "=", Pos: startPos, Line: startLine, Col: startCol}
	case '!':
		if l.pos < len(l.src) && l.src[l.pos] == '=' {
			l.advance()
			return Token{Kind: TokNeq, Text: "!=", Pos: startPos, Line: startLine, Col: startCol}
		}
		return Token{Kind: TokIllegal, Text: "!", Pos: startPos, Line: startLine, Col: startCol}
	case '<':
		if l.pos < len(l.src) {
			if l.src[l.pos] == '=' {
				l.advance()
				return Token{Kind: TokLte, Text: "<=", Pos: startPos, Line: startLine, Col: startCol}
			}
			if l.src[l.pos] == '>' {
				l.advance()
				return Token{Kind: TokNeq, Text: "<>", Pos: startPos, Line: startLine, Col: startCol}
			}
		}
		return Token{Kind: TokLt, Text: "<", Pos: startPos, Line: startLine, Col: startCol}
	case '>':
		if l.pos < len(l.src) && l.src[l.pos] == '=' {
			l.advance()
			return Token{Kind: TokGte, Text: ">=", Pos: startPos, Line: startLine, Col: startCol}
		}
		return Token{Kind: TokGt, Text: ">", Pos: startPos, Line: startLine, Col: startCol}
	case '|':
		if l.pos < len(l.src) && l.src[l.pos] == '|' {
			l.advance()
			return Token{Kind: TokConcat, Text: "||", Pos: startPos, Line: startLine, Col: startCol}
		}
		return Token{Kind: TokIllegal, Text: "|", Pos: startPos, Line: startLine, Col: startCol}
	default:
		return Token{Kind: TokIllegal, Text: string(ch), Pos: startPos, Line: startLine, Col: startCol}
	}
}

func (l *Lexer) advance() {
	if l.pos < len(l.src) {
		if l.src[l.pos] == '\n' {
			l.line++
			l.col = 1
		} else {
			l.col++
		}
		l.pos++
	}
}

func (l *Lexer) skipWhitespaceAndComments() {
	for l.pos < len(l.src) {
		ch := l.src[l.pos]
		if ch == ' ' || ch == '\t' || ch == '\r' || ch == '\n' {
			l.advance()
			continue
		}
		// -- line comment
		if ch == '-' && l.pos+1 < len(l.src) && l.src[l.pos+1] == '-' {
			l.advance()
			l.advance()
			for l.pos < len(l.src) && l.src[l.pos] != '\n' {
				l.advance()
			}
			continue
		}
		// /* block comment */
		if ch == '/' && l.pos+1 < len(l.src) && l.src[l.pos+1] == '*' {
			l.advance()
			l.advance()
			for l.pos+1 < len(l.src) && !(l.src[l.pos] == '*' && l.src[l.pos+1] == '/') {
				l.advance()
			}
			if l.pos+1 < len(l.src) {
				l.advance()
				l.advance()
			}
			continue
		}
		break
	}
}

func (l *Lexer) tryScanDollarString(startPos, startLine, startCol int) (Token, bool) {
	// Check for $$ or $[a-zA-Z_][a-zA-Z0-9_]*$
	endTag := l.pos + 1
	if endTag >= len(l.src) {
		return Token{}, false
	}
	if l.src[endTag] != '$' {
		if !isIdentStart(l.src[endTag]) {
			return Token{}, false
		}
		endTag++
		for endTag < len(l.src) && isIdentPart(l.src[endTag]) {
			endTag++
		}
		if endTag >= len(l.src) || l.src[endTag] != '$' {
			return Token{}, false
		}
	}
	delim := l.src[startPos : endTag+1]
	// Advance past opening delimiter
	for i := 0; i < len(delim); i++ {
		l.advance()
	}
	bodyStart := l.pos
	idx := strings.Index(l.src[bodyStart:], delim)
	if idx < 0 {
		for l.pos < len(l.src) {
			l.advance()
		}
		return Token{Kind: TokIllegal, Text: "unterminated dollar-quoted string", Pos: startPos, Line: startLine, Col: startCol}, true
	}
	body := l.src[bodyStart : bodyStart+idx]
	// Advance through body + closing delimiter so line/col remain accurate
	for i := 0; i < idx+len(delim); i++ {
		l.advance()
	}
	return Token{Kind: TokString, Text: body, Pos: startPos, Line: startLine, Col: startCol}, true
}

func (l *Lexer) scanString(startPos, startLine, startCol int) Token {
	l.advance() // skip opening '
	var sb strings.Builder
	for l.pos < len(l.src) {
		ch := l.src[l.pos]
		if ch == '\'' {
			l.advance()
			if l.pos < len(l.src) && l.src[l.pos] == '\'' {
				// SQL escaped single quote ''
				sb.WriteByte('\'')
				l.advance()
				continue
			}
			return Token{Kind: TokString, Text: sb.String(), Pos: startPos, Line: startLine, Col: startCol}
		}
		sb.WriteByte(ch)
		l.advance()
	}
	return Token{Kind: TokIllegal, Text: "unterminated string literal", Pos: startPos, Line: startLine, Col: startCol}
}

func (l *Lexer) scanQuotedIdent(quote byte, startPos, startLine, startCol int) Token {
	l.advance()
	var sb strings.Builder
	for l.pos < len(l.src) {
		ch := l.src[l.pos]
		if ch == quote {
			l.advance()
			if l.pos < len(l.src) && l.src[l.pos] == quote {
				sb.WriteByte(quote)
				l.advance()
				continue
			}
			return Token{Kind: TokIdent, Text: sb.String(), Pos: startPos, Line: startLine, Col: startCol}
		}
		sb.WriteByte(ch)
		l.advance()
	}
	return Token{Kind: TokIllegal, Text: "unterminated quoted identifier", Pos: startPos, Line: startLine, Col: startCol}
}

func (l *Lexer) scanNumber(startPos, startLine, startCol int) Token {
	isFloat := false
	for l.pos < len(l.src) && isDigit(l.src[l.pos]) {
		l.advance()
	}
	if l.pos < len(l.src) && l.src[l.pos] == '.' {
		isFloat = true
		l.advance()
		for l.pos < len(l.src) && isDigit(l.src[l.pos]) {
			l.advance()
		}
	}
	if l.pos < len(l.src) && (l.src[l.pos] == 'e' || l.src[l.pos] == 'E') {
		isFloat = true
		l.advance()
		if l.pos < len(l.src) && (l.src[l.pos] == '+' || l.src[l.pos] == '-') {
			l.advance()
		}
		for l.pos < len(l.src) && isDigit(l.src[l.pos]) {
			l.advance()
		}
	}
	kind := TokInt
	if isFloat {
		kind = TokFloat
	}
	return Token{Kind: kind, Text: l.src[startPos:l.pos], Pos: startPos, Line: startLine, Col: startCol}
}

func (l *Lexer) scanIdentOrKeyword(startPos, startLine, startCol int) Token {
	for l.pos < len(l.src) && isIdentPart(l.src[l.pos]) {
		l.advance()
	}
	raw := l.src[startPos:l.pos]
	upper := strings.ToUpper(raw)
	if kw, ok := keywords[upper]; ok {
		return Token{Kind: kw, Text: raw, Pos: startPos, Line: startLine, Col: startCol}
	}
	return Token{Kind: TokIdent, Text: raw, Pos: startPos, Line: startLine, Col: startCol}
}

func isDigit(b byte) bool {
	return b >= '0' && b <= '9'
}

func isIdentStart(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || b == '_'
}

func isIdentPart(b byte) bool {
	return isIdentStart(b) || isDigit(b)
}
