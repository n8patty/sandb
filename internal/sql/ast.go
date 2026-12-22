package sql

import "sandb/internal/types"

// Stmt is the marker interface for all top-level SQL statements.
type Stmt interface {
	stmtNode()
}

// Expr is the marker interface for all SQL expressions.
type Expr interface {
	exprNode()
}

// --- DDL Statements ---

type CheckSpec struct {
	Name    string
	Expr    Expr
	ExprSQL string
}

// FKAction specifies the referential action for ON DELETE / ON UPDATE clauses.
type FKAction uint8

const (
	FKActionNoAction FKAction = iota
	FKActionRestrict
	FKActionCascade
	FKActionSetNull
	FKActionSetDefault
)

func (a FKAction) String() string {
	switch a {
	case FKActionNoAction:
		return "NO ACTION"
	case FKActionRestrict:
		return "RESTRICT"
	case FKActionCascade:
		return "CASCADE"
	case FKActionSetNull:
		return "SET NULL"
	case FKActionSetDefault:
		return "SET DEFAULT"
	default:
		return "NO ACTION"
	}
}

type ForeignKeySpec struct {
	Name       string
	Columns    []string
	RefTable   string
	RefColumns []string
	OnDelete   FKAction
	OnUpdate   FKAction
}

type ColumnSpec struct {
	Name            string
	Type            types.DataType
	NotNull         bool
	PrimaryKey      bool
	AutoIncrement   bool
	GeneratedAlways bool
	Unique          bool
	UniqueName      string
	DefaultExpr     Expr
	Checks          []CheckSpec
	References      *ForeignKeySpec
}

type TableConstraint struct {
	IsPrimaryKey bool
	IsUnique     bool
	IsCheck      bool
	IsForeignKey bool
	Name         string
	Columns      []string
	Check        CheckSpec
	ForeignKey   ForeignKeySpec
}

type CreateSchemaStmt struct {
	Name        string
	IfNotExists bool
}

func (*CreateSchemaStmt) stmtNode() {}

type DropSchemaStmt struct {
	Name     string
	IfExists bool
	Cascade  bool
}

func (*DropSchemaStmt) stmtNode() {}

type CreateTableStmt struct {
	Name        string
	IfNotExists bool
	Columns     []ColumnSpec
	Constraints []TableConstraint
}

func (*CreateTableStmt) stmtNode() {}

type DropTableStmt struct {
	Name     string
	IfExists bool
	Cascade  bool
}

func (*DropTableStmt) stmtNode() {}

type IndexColumnSpec struct {
	Name string
	Desc bool
}

type CreateIndexStmt struct {
	Name        string
	TableName   string
	Unique      bool
	IfNotExists bool
	Columns     []IndexColumnSpec
}

func (*CreateIndexStmt) stmtNode() {}

type DropIndexStmt struct {
	Name     string
	IfExists bool
}

func (*DropIndexStmt) stmtNode() {}

type FuncParamSpec struct {
	Name        string
	Type        types.DataType
	HasDefault  bool
	DefaultExpr Expr
	DefaultSQL  string
}

type FuncReturnColSpec struct {
	Name string
	Type types.DataType
}

type CreateFunctionStmt struct {
	Name        string
	OrReplace   bool
	IfNotExists bool
	Params      []FuncParamSpec
	ReturnType  types.DataType      // scalar return type (when len(ReturnTable) == 0)
	ReturnTable []FuncReturnColSpec // non-empty for RETURNS TABLE (...)
	BodySQL     string              // SQL expression or SELECT statement body
	Language    string              // "sql"
	Strict      bool                // STRICT / RETURNS NULL ON NULL INPUT
	Volatility  string              // "IMMUTABLE", "STABLE", or "VOLATILE"
}

func (*CreateFunctionStmt) stmtNode() {}

type DropFunctionStmt struct {
	Name     string
	IfExists bool
}

func (*DropFunctionStmt) stmtNode() {}

type AlterTableAction uint8

const (
	AlterAddColumn AlterTableAction = iota
	AlterDropColumn
	AlterRenameTable
	AlterAddConstraint
	AlterDropConstraint
)

type AlterTableStmt struct {
	TableName      string
	Action         AlterTableAction
	NewColumn      ColumnSpec
	ColumnName     string
	NewName        string
	Constraint     TableConstraint
	ConstraintName string
	IfExists       bool
	Cascade        bool
}

func (*AlterTableStmt) stmtNode() {}

// --- DML Statements ---

type OnConflictAction uint8

const (
	OnConflictNone OnConflictAction = iota
	OnConflictDoNothing
	OnConflictDoUpdate
)

type OnConflictClause struct {
	TargetColumns []string // optional for DO NOTHING; required for DO UPDATE
	Action        OnConflictAction
	Assignments   []UpdateAssign
	Where         Expr
}

type InsertStmt struct {
	TableName  string
	Alias      string // optional: INSERT INTO tbl AS existing ...
	Columns    []string
	Values     [][]Expr          // non-nil for INSERT ... VALUES
	Select     *SelectStmt       // non-nil for INSERT ... SELECT
	OnConflict *OnConflictClause // optional: ON CONFLICT ...
	Returning  []SelectItem
}

func (*InsertStmt) stmtNode() {}

type UpdateAssign struct {
	Column string
	Value  Expr
}

type UpdateStmt struct {
	TableName   string
	Alias       string
	Assignments []UpdateAssign
	Where       Expr
	Returning   []SelectItem
}

func (*UpdateStmt) stmtNode() {}

type DeleteStmt struct {
	TableName string
	Alias     string
	Where     Expr
	Returning []SelectItem
}

func (*DeleteStmt) stmtNode() {}

// --- DQL (SELECT) Statements ---

type CTE struct {
	Name  string
	Query *SelectStmt
}

type SelectItem struct {
	Expr      Expr
	Alias     string
	Star      bool   // true for * or table.*
	StarTable string // non-empty for table.*
}

type TableRef interface {
	tableRefNode()
}

type TableNameRef struct {
	Name  string
	Alias string
}

func (*TableNameRef) tableRefNode() {}

type SubqueryTableRef struct {
	Query *SelectStmt
	Alias string
}

func (*SubqueryTableRef) tableRefNode() {}

type FuncTableRef struct {
	Name  string
	Args  []Expr
	Alias string
}

func (*FuncTableRef) tableRefNode() {}

type JoinType uint8

const (
	JoinInner JoinType = iota
	JoinLeft
	JoinRight
	JoinFull
	JoinCross
)

func (j JoinType) String() string {
	switch j {
	case JoinInner:
		return "INNER"
	case JoinLeft:
		return "LEFT"
	case JoinRight:
		return "RIGHT"
	case JoinFull:
		return "FULL"
	case JoinCross:
		return "CROSS"
	default:
		return "INNER"
	}
}

type JoinTableRef struct {
	Left     TableRef
	Right    TableRef
	JoinType JoinType
	On       Expr
	Using    []string
}

func (*JoinTableRef) tableRefNode() {}

type OrderByItem struct {
	Expr       Expr
	Desc       bool
	NullsFirst *bool // nil means default (ASC -> NULLS FIRST, DESC -> NULLS LAST)
}

type SetOpType uint8

const (
	SetOpNone SetOpType = iota
	SetOpUnion
	SetOpUnionAll
	SetOpIntersect
	SetOpExcept
)

type SelectStmt struct {
	CTEs     []CTE
	Distinct bool
	Columns  []SelectItem
	From     TableRef
	Where    Expr
	GroupBy  []Expr
	Having   Expr
	OrderBy  []OrderByItem
	Limit    Expr
	Offset   Expr

	// Optional set operation chain (UNION / INTERSECT / EXCEPT)
	SetOp    SetOpType
	SetRight *SelectStmt
}

func (*SelectStmt) stmtNode() {}

// --- Transaction & Utility Statements ---

type TxIsolationLevel uint8

const (
	TxIsolationDefault TxIsolationLevel = iota
	TxIsolationReadCommitted
	TxIsolationRepeatableRead
	TxIsolationSerializable
)

type BeginStmt struct {
	Isolation   TxIsolationLevel
	HasReadOnly bool
	ReadOnly    bool
}

type CommitStmt struct{}

type RollbackStmt struct {
	Savepoint string // non-empty for ROLLBACK TO [SAVEPOINT] name
}

type SavepointStmt struct {
	Name string
}

type ReleaseSavepointStmt struct {
	Name string
}

type SetTransactionStmt struct {
	Session     bool // true for SET SESSION CHARACTERISTICS AS TRANSACTION ...
	Isolation   TxIsolationLevel
	HasReadOnly bool
	ReadOnly    bool
}

type ShowTransactionIsolationStmt struct{}

func (*BeginStmt) stmtNode()                    {}
func (*CommitStmt) stmtNode()                   {}
func (*RollbackStmt) stmtNode()                 {}
func (*SavepointStmt) stmtNode()                {}
func (*ReleaseSavepointStmt) stmtNode()         {}
func (*SetTransactionStmt) stmtNode()           {}
func (*ShowTransactionIsolationStmt) stmtNode() {}

type ExplainStmt struct {
	Analyze bool
	Stmt    Stmt
}

func (*ExplainStmt) stmtNode() {}

type AnalyzeStmt struct {
	TableName string // empty means all tables
}

func (*AnalyzeStmt) stmtNode() {}

type VacuumStmt struct{}
type CheckpointStmt struct{}
type ShowTablesStmt struct{}

type DescribeStmt struct {
	TableName string
}

type ShowIndexesStmt struct {
	TableName string
}

type ShowConstraintsStmt struct {
	TableName string
}

type ShowFunctionsStmt struct{}

type ShowSchemasStmt struct{}

type SetTimeZoneStmt struct {
	Zone string
}

type ShowTimeZoneStmt struct{}

// CopyStmt implements PostgreSQL-style COPY <table|(SELECT ...)> TO '<file>'|STDOUT WITH (FORMAT csv|json|jsonl, ...).
type CopyStmt struct {
	TableName string      // non-empty for COPY table
	Columns   []string    // optional column subset for COPY table (c1, c2)
	Query     *SelectStmt // non-empty for COPY (SELECT ...)
	Target    string      // file path; empty when ToStdout == true
	ToStdout  bool
	Format    string // "csv", "json", "jsonl"
	Header    bool   // default true for CSV
	Delimiter rune   // default ',' for CSV
	Pretty    bool   // optional pretty-printed JSON
}

func (*VacuumStmt) stmtNode()          {}
func (*CheckpointStmt) stmtNode()      {}
func (*ShowTablesStmt) stmtNode()      {}
func (*DescribeStmt) stmtNode()        {}
func (*ShowIndexesStmt) stmtNode()     {}
func (*ShowConstraintsStmt) stmtNode() {}
func (*ShowFunctionsStmt) stmtNode()   {}
func (*ShowSchemasStmt) stmtNode()     {}
func (*SetTimeZoneStmt) stmtNode()     {}
func (*ShowTimeZoneStmt) stmtNode()    {}
func (*CopyStmt) stmtNode()            {}

// --- Expressions ---

// DefaultValueExpr represents the SQL DEFAULT keyword inside INSERT VALUES or UPDATE SET.
type DefaultValueExpr struct{}

func (*DefaultValueExpr) exprNode() {}

type LiteralExpr struct {
	Val types.Value
}

func (*LiteralExpr) exprNode() {}

type ParamExpr struct {
	Index int // 1-based parameter index ($1, $2, ...)
}

func (*ParamExpr) exprNode() {}

type IdentExpr struct {
	Table string // optional qualifier
	Name  string
}

func (*IdentExpr) exprNode() {}

type UnaryExpr struct {
	Op   TokenKind // TokMinus, TokPlus, KwNOT
	Expr Expr
}

func (*UnaryExpr) exprNode() {}

type BinaryExpr struct {
	Op    TokenKind // +, -, *, /, %, ||, =, !=, <, <=, >, >=, AND, OR
	Left  Expr
	Right Expr
	chain int // longest path of BinaryExpr nodes below and including this one
}

func (*BinaryExpr) exprNode() {}

type IsNullExpr struct {
	Expr Expr
	Not  bool
}

func (*IsNullExpr) exprNode() {}

// IsDistinctExpr represents PostgreSQL-style "left IS [NOT] DISTINCT FROM right".
type IsDistinctExpr struct {
	Left  Expr
	Right Expr
	Not   bool // true for IS NOT DISTINCT FROM
}

func (*IsDistinctExpr) exprNode() {}

// RowExpr represents a PostgreSQL-style tuple / ROW(e1, e2, ...) constructor.
type RowExpr struct {
	Elems []Expr
}

func (*RowExpr) exprNode() {}

type InExpr struct {
	Expr     Expr
	Not      bool
	List     []Expr
	Subquery *SelectStmt
}

func (*InExpr) exprNode() {}

type BetweenExpr struct {
	Expr Expr
	Not  bool
	Low  Expr
	High Expr
}

func (*BetweenExpr) exprNode() {}

type LikeExpr struct {
	Expr            Expr
	Pattern         Expr
	Not             bool
	CaseInsensitive bool
}

func (*LikeExpr) exprNode() {}

type CaseWhen struct {
	When Expr
	Then Expr
}

type CaseExpr struct {
	Operand Expr // optional: CASE operand WHEN ...
	Whens   []CaseWhen
	Else    Expr // optional
}

func (*CaseExpr) exprNode() {}

type CastExpr struct {
	Expr   Expr
	Target types.DataType
}

func (*CastExpr) exprNode() {}

type AtTimeZoneExpr struct {
	Expr Expr
	Zone Expr
}

func (*AtTimeZoneExpr) exprNode() {}

type ExtractExpr struct {
	Field string // normalized uppercase (YEAR, MONTH, DAY, HOUR, MINUTE, SECOND, EPOCH, DOW, DOY, ...)
	Expr  Expr
}

func (*ExtractExpr) exprNode() {}

type CallExpr struct {
	Name     string // normalized uppercase
	Args     []Expr
	Star     bool // COUNT(*)
	Distinct bool // COUNT(DISTINCT x)
}

func (*CallExpr) exprNode() {}

type SubqueryExpr struct {
	Query *SelectStmt
}

func (*SubqueryExpr) exprNode() {}

type ExistsExpr struct {
	Query *SelectStmt
	Not   bool
}

func (*ExistsExpr) exprNode() {}
