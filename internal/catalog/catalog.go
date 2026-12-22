package catalog

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"sync/atomic"

	"sandb/internal/btree"
	"sandb/internal/storage"
	"sandb/internal/types"
)

var (
	ErrTableExists          = errors.New("table already exists")
	ErrTableNotFound        = errors.New("table not found")
	ErrIndexExists          = errors.New("index already exists")
	ErrIndexNotFound        = errors.New("index not found")
	ErrColumnExists         = errors.New("column already exists")
	ErrColumnNotFound       = errors.New("column not found")
	ErrConstraintExists     = errors.New("constraint already exists")
	ErrConstraintNotFound   = errors.New("constraint not found")
	ErrForeignKeyDependency = errors.New("foreign key dependency")
	ErrFunctionExists       = errors.New("function already exists")
	ErrFunctionNotFound     = errors.New("function not found")
	ErrSchemaExists         = errors.New("schema already exists")
	ErrSchemaNotFound       = errors.New("schema not found")
)

// NormalizeTableName splits an optional "schema.table" name into (schema, canonicalName).
// Unqualified names and "public.table" both normalize to schema "public" and canonicalName "table"
// so unqualified lookups remain 100% compatible with existing tables.
func NormalizeTableName(name string) (schema, canonical string) {
	if dot := strings.IndexByte(name, '.'); dot >= 0 {
		s := strings.TrimSpace(name[:dot])
		t := strings.TrimSpace(name[dot+1:])
		if s == "" || strings.EqualFold(s, "public") {
			return "public", t
		}
		return s, s + "." + t
	}
	return "public", name
}

// TableKey returns the normalized lowercase catalog lookup key for a table name.
func TableKey(name string) string {
	_, canonical := NormalizeTableName(name)
	return strings.ToLower(canonical)
}

// FuncParamDef describes a single input parameter of a persisted custom SQL function.
type FuncParamDef struct {
	Name           string         `json:"name,omitempty"`
	Type           types.DataType `json:"type"`
	HasDefault     bool           `json:"has_default,omitempty"`
	DefaultVal     types.Value    `json:"default_val,omitempty"`
	DefaultExprSQL string         `json:"default_expr_sql,omitempty"`
}

// FuncReturnCol describes one column in a RETURNS TABLE (...) custom SQL function.
type FuncReturnCol struct {
	Name string         `json:"name"`
	Type types.DataType `json:"type"`
}

// FunctionDef describes a persisted custom SQL function stored in the catalog.
type FunctionDef struct {
	Name        string          `json:"name"`
	Params      []FuncParamDef  `json:"params,omitempty"`
	ReturnType  types.DataType  `json:"return_type,omitempty"`
	ReturnTable []FuncReturnCol `json:"return_table,omitempty"`
	BodySQL     string          `json:"body_sql"`
	Language    string          `json:"language"`
	Strict      bool            `json:"strict,omitempty"`
	Volatility  string          `json:"volatility,omitempty"`
}

// IsTableFunc reports whether this function returns a table (RETURNS TABLE (...)).
func (f *FunctionDef) IsTableFunc() bool {
	return len(f.ReturnTable) > 0
}

// MinArgs returns the minimum number of arguments required when calling f.
func (f *FunctionDef) MinArgs() int {
	n := 0
	for _, p := range f.Params {
		if !p.HasDefault {
			n++
		}
	}
	return n
}

// MaxArgs returns the maximum number of arguments accepted by f.
func (f *FunctionDef) MaxArgs() int {
	return len(f.Params)
}

// SignatureString formats the parameter list for SHOW FUNCTIONS display.
func (f *FunctionDef) SignatureString() string {
	parts := make([]string, len(f.Params))
	for i, p := range f.Params {
		var s string
		if p.Name != "" {
			s = p.Name + " " + p.Type.String()
		} else {
			s = p.Type.String()
		}
		if p.HasDefault {
			if p.DefaultExprSQL != "" {
				s += " DEFAULT " + p.DefaultExprSQL
			} else {
				s += " DEFAULT " + p.DefaultVal.String()
			}
		}
		parts[i] = s
	}
	return strings.Join(parts, ", ")
}

// ReturnString formats the return type or RETURNS TABLE signature for SHOW FUNCTIONS display.
func (f *FunctionDef) ReturnString() string {
	if len(f.ReturnTable) > 0 {
		cols := make([]string, len(f.ReturnTable))
		for i, c := range f.ReturnTable {
			cols[i] = c.Name + " " + c.Type.String()
		}
		return "TABLE(" + strings.Join(cols, ", ") + ")"
	}
	return f.ReturnType.String()
}

// CheckConstraint describes a persisted PostgreSQL-style CHECK constraint on a table.
type CheckConstraint struct {
	Name    string `json:"name"`
	ExprSQL string `json:"expr_sql"`
}

// FKAction specifies the referential action on parent DELETE or UPDATE.
type FKAction uint8

const (
	FKNoAction FKAction = iota
	FKRestrict
	FKCascade
	FKSetNull
	FKSetDefault
)

func (a FKAction) String() string {
	switch a {
	case FKNoAction:
		return "NO ACTION"
	case FKRestrict:
		return "RESTRICT"
	case FKCascade:
		return "CASCADE"
	case FKSetNull:
		return "SET NULL"
	case FKSetDefault:
		return "SET DEFAULT"
	default:
		return "NO ACTION"
	}
}

// ForeignKeyDef describes a persisted FOREIGN KEY constraint on a table.
type ForeignKeyDef struct {
	Name          string   `json:"name"`
	Columns       []string `json:"columns"`
	ColIndices    []int    `json:"col_indices"`
	RefTable      string   `json:"ref_table"`
	RefColumns    []string `json:"ref_columns"`
	RefColIndices []int    `json:"ref_col_indices"`
	OnDelete      FKAction `json:"on_delete,omitempty"`
	OnUpdate      FKAction `json:"on_update,omitempty"`
}

// ReferencingFK pairs a child TableDef with a ForeignKeyDef that references a parent table.
type ReferencingFK struct {
	ChildTable *TableDef
	FK         ForeignKeyDef
}

// ColumnDef describes a single column in a table schema.
type ColumnDef struct {
	Name            string         `json:"name"`
	Type            types.DataType `json:"type"`
	NotNull         bool           `json:"not_null,omitempty"`
	PrimaryKey      bool           `json:"primary_key,omitempty"`
	AutoIncrement   bool           `json:"auto_increment,omitempty"`
	GeneratedAlways bool           `json:"generated_always,omitempty"`
	Unique          bool           `json:"unique,omitempty"`
	HasDefault      bool           `json:"has_default,omitempty"`
	DefaultVal      types.Value    `json:"default_val,omitempty"`
	DefaultExprSQL  string         `json:"default_expr_sql,omitempty"`
	// MissingVal is what rows written before ALTER TABLE ADD COLUMN contain when the default
	// is not a constant (e.g. CURRENT_TIMESTAMP, evaluated once when the column was added).
	MissingVal *types.Value `json:"missing_val,omitempty"`
}

// ColumnStats holds basic statistics populated by ANALYZE for cost-based optimization.
type ColumnStats struct {
	NDV       int64       `json:"ndv"`
	NullCount int64       `json:"null_count"`
	MinVal    types.Value `json:"min_val"`
	MaxVal    types.Value `json:"max_val"`
}

// TableStats stores table-level and column-level cardinality estimates.
type TableStats struct {
	RowCount int64         `json:"row_count"`
	ColStats []ColumnStats `json:"col_stats,omitempty"`
}

// IndexDef describes a secondary B+Tree index on a table.
type IndexDef struct {
	ID         uint32         `json:"id"`
	Name       string         `json:"name"`
	TableID    uint32         `json:"table_id"`
	TableName  string         `json:"table_name"`
	Columns    []string       `json:"columns"`
	ColIndices []int          `json:"col_indices"`
	DescFlags  []bool         `json:"desc_flags"`
	Unique     bool           `json:"unique,omitempty"`
	RootPageID storage.PageID `json:"root_page_id"`

	// validFrom is the commit timestamp of the index backfill. The index holds no entries
	// for older snapshots, so those must read the table instead. nil means always valid.
	validFrom *atomic.Uint64
}

// MarkBuilding makes the index unusable for every snapshot until SetValidFrom is called.
func (idx *IndexDef) MarkBuilding() {
	idx.validFrom = new(atomic.Uint64)
	idx.validFrom.Store(math.MaxUint64)
}

// SetValidFrom publishes the index to transactions that began at or after ts.
func (idx *IndexDef) SetValidFrom(ts uint64) {
	if idx.validFrom != nil {
		idx.validFrom.Store(ts)
	}
}

// ValidFor reports whether the index is complete for a transaction that began at beginTS.
func (idx *IndexDef) ValidFor(beginTS uint64) bool {
	return idx.validFrom == nil || idx.validFrom.Load() <= beginTS
}

// TableDef describes a relational table's schema, storage roots, indexes, and statistics.
type TableDef struct {
	ID               uint32            `json:"id"`
	Name             string            `json:"name"`
	Columns          []ColumnDef       `json:"columns"`
	PKCols           []int             `json:"pk_cols"`
	HasImplicitRowID bool              `json:"has_implicit_rowid"`
	AutoIncCol       int               `json:"auto_inc_col"`
	NextRowIDVal     int64             `json:"next_rowid"`
	RootPageID       storage.PageID    `json:"root_page_id"`
	Indexes          []*IndexDef       `json:"indexes,omitempty"`
	Checks           []CheckConstraint `json:"checks,omitempty"`
	ForeignKeys      []ForeignKeyDef   `json:"foreign_keys,omitempty"`
	Stats            TableStats        `json:"stats"`

	// Runtime cached fields (not serialized)
	// Counters are shared by all copy-on-write versions of the same table.
	nextRowID *atomic.Int64
	rowCount  *atomic.Int64
	statsPtr  atomic.Pointer[TableStats]
	colMap    map[string]int
	colTypes  []types.DataType
	defaults  []types.Value
}

// InitRuntime populates runtime lookup caches and counters on TableDef when loading/creating.
func (td *TableDef) InitRuntime() {
	td.nextRowID = new(atomic.Int64)
	td.rowCount = new(atomic.Int64)
	td.nextRowID.Store(td.NextRowIDVal)
	td.rowCount.Store(td.Stats.RowCount)
	stCopy := td.Stats
	td.statsPtr.Store(&stCopy)
	td.refreshColumnCaches()
}

func (td *TableDef) refreshColumnCaches() {
	td.colMap = make(map[string]int, len(td.Columns))
	td.colTypes = make([]types.DataType, len(td.Columns))
	td.defaults = make([]types.Value, len(td.Columns))
	for i, c := range td.Columns {
		td.colMap[strings.ToLower(c.Name)] = i
		td.colTypes[i] = c.Type
		if c.MissingVal != nil {
			td.defaults[i] = *c.MissingVal
		} else if c.HasDefault {
			td.defaults[i] = c.DefaultVal
		} else {
			td.defaults[i] = types.NullValue()
		}
	}
}

// EstimatedRows returns the approximate row count thread-safely.
func (td *TableDef) EstimatedRows() int64 {
	return td.rowCount.Load()
}

// AddRowCount adjusts the approximate row count atomically.
func (td *TableDef) AddRowCount(delta int64) {
	for {
		cur := td.rowCount.Load()
		next := cur + delta
		if next < 0 {
			next = 0
		}
		if td.rowCount.CompareAndSwap(cur, next) {
			return
		}
	}
}

// LoadStats returns a snapshot pointer to column/table statistics thread-safely.
func (td *TableDef) LoadStats() *TableStats {
	return td.statsPtr.Load()
}

// ColIndex returns the 0-based index of column name (case-insensitive) or -1.
func (td *TableDef) ColIndex(name string) int {
	if idx, ok := td.colMap[strings.ToLower(name)]; ok {
		return idx
	}
	return -1
}

// ColTypes returns the cached DataType slice for fast tuple decoding.
func (td *TableDef) ColTypes() []types.DataType {
	return td.colTypes
}

// Defaults returns the cached default Value slice for fast tuple decoding.
func (td *TableDef) Defaults() []types.Value {
	return td.defaults
}

// AllocRowID allocates the next auto-increment / implicit rowid value atomically.
func (td *TableDef) AllocRowID() int64 {
	return td.nextRowID.Add(1)
}

// BumpRowID ensures nextRowID is at least val (when an explicit PK value is inserted).
func (td *TableDef) BumpRowID(val int64) {
	for {
		cur := td.nextRowID.Load()
		if val <= cur || td.nextRowID.CompareAndSwap(cur, val) {
			return
		}
	}
}

// CurrentRowID returns the current auto-increment watermark.
func (td *TableDef) CurrentRowID() int64 {
	return td.nextRowID.Load()
}

// EncodePK builds the logical primary key bytes for a row (or implicit rowid).
func (td *TableDef) EncodePK(dst []byte, row []types.Value, implicitRowID int64) []byte {
	if td.HasImplicitRowID {
		return types.AppendKeyValue(dst, types.IntValue(implicitRowID), false)
	}
	for _, ci := range td.PKCols {
		dst = types.AppendKeyValue(dst, row[ci], false)
	}
	return dst
}

// EncodeIndexPrefix builds encoded(indexCols...) for a row.
// Also reports whether any indexed column is NULL (relevant for UNIQUE enforcement).
func (idx *IndexDef) EncodeIndexPrefix(dst []byte, row []types.Value) ([]byte, bool) {
	hasNull := false
	for i, ci := range idx.ColIndices {
		v := row[ci]
		if v.IsNull() {
			hasNull = true
		}
		desc := false
		if i < len(idx.DescFlags) {
			desc = idx.DescFlags[i]
		}
		dst = types.AppendKeyValue(dst, v, desc)
	}
	return dst, hasNull
}

// EncodeIndexKey builds logical secondary index key: encoded(indexCols...) || encoded(pkKey).
func (idx *IndexDef) EncodeIndexKey(dst []byte, row []types.Value, pkLogicalKey []byte) ([]byte, bool) {
	dst, hasNull := idx.EncodeIndexPrefix(dst, row)
	dst = append(dst, pkLogicalKey...)
	return dst, hasNull
}

// Catalog manages all table & index metadata and their live B+Tree handles.
type Catalog struct {
	mu            sync.RWMutex
	bp            *storage.BufferPool
	catTree       *btree.BTree
	tables        map[string]*TableDef
	tablesByID    map[uint32]*TableDef
	indexes       map[string]*IndexDef
	indexesByID   map[uint32]*IndexDef
	tableTrees    map[uint32]*btree.BTree
	indexTrees    map[uint32]*btree.BTree
	functions     map[string]*FunctionDef
	schemas       map[string]string // lowercase schema name -> canonical name
	nextTableID   uint32
	nextIndexID   uint32
	schemaVersion atomic.Uint64
}

// OpenCatalog initializes or reloads the system catalog from catRoot in bp.
func OpenCatalog(bp *storage.BufferPool, catRoot storage.PageID, nextTableID, nextIndexID uint32) (*Catalog, error) {
	var catTree *btree.BTree
	var err error
	if catRoot == storage.InvalidPageID {
		catTree, err = btree.Create(bp)
		if err != nil {
			return nil, err
		}
	} else {
		catTree = btree.Open(bp, catRoot)
	}
	if nextTableID == 0 {
		nextTableID = 1
	}
	if nextIndexID == 0 {
		nextIndexID = 1
	}
	c := &Catalog{
		bp:          bp,
		catTree:     catTree,
		tables:      make(map[string]*TableDef),
		tablesByID:  make(map[uint32]*TableDef),
		indexes:     make(map[string]*IndexDef),
		indexesByID: make(map[uint32]*IndexDef),
		tableTrees:  make(map[uint32]*btree.BTree),
		indexTrees:  make(map[uint32]*btree.BTree),
		functions:   make(map[string]*FunctionDef),
		schemas:     map[string]string{"public": "public"},
		nextTableID: nextTableID,
		nextIndexID: nextIndexID,
	}
	if err := c.loadFromTree(); err != nil {
		return nil, err
	}
	return c, nil
}

func (c *Catalog) loadFromTree() error {
	cur := c.catTree.NewCursor(false)
	if err := cur.SeekFirst(); err != nil {
		return err
	}
	var batch []btree.KV
	var err error
	for cur.Valid() {
		batch, err = cur.NextBatch(batch, 64, nil, false)
		if err != nil {
			return err
		}
		for _, kv := range batch {
			if len(kv.Key) < 2 || kv.Key[1] != ':' {
				continue
			}
			if kv.Key[0] == 'S' {
				name := string(kv.Val)
				if name != "" {
					c.schemas[strings.ToLower(name)] = name
				}
				continue
			}
			if kv.Key[0] == 'F' {
				var fn FunctionDef
				if err := json.Unmarshal(kv.Val, &fn); err != nil {
					return fmt.Errorf("corrupt catalog function entry %q: %w", string(kv.Key), err)
				}
				c.functions[strings.ToLower(fn.Name)] = &fn
				continue
			}
			if kv.Key[0] != 'T' {
				continue
			}
			var td TableDef
			if err := json.Unmarshal(kv.Val, &td); err != nil {
				return fmt.Errorf("corrupt catalog entry %q: %w", string(kv.Key), err)
			}
			td.InitRuntime()
			schema, canonical := NormalizeTableName(td.Name)
			td.Name = canonical
			if schema != "" && !strings.EqualFold(schema, "public") {
				if _, ok := c.schemas[strings.ToLower(schema)]; !ok {
					c.schemas[strings.ToLower(schema)] = schema
				}
			}
			lname := strings.ToLower(td.Name)
			c.tables[lname] = &td
			c.tablesByID[td.ID] = &td
			c.tableTrees[td.ID] = btree.Open(c.bp, td.RootPageID)
			if td.ID >= c.nextTableID {
				c.nextTableID = td.ID + 1
			}
			for _, idx := range td.Indexes {
				c.indexes[strings.ToLower(idx.Name)] = idx
				c.indexesByID[idx.ID] = idx
				c.indexTrees[idx.ID] = btree.Open(c.bp, idx.RootPageID)
				if idx.ID >= c.nextIndexID {
					c.nextIndexID = idx.ID + 1
				}
			}
		}
	}
	return nil
}

// RootPageID returns the current root page ID of the system catalog B+Tree.
func (c *Catalog) RootPageID() storage.PageID {
	return c.catTree.RootPageID()
}

// NextIDs returns (nextTableID, nextIndexID) for MetaPage persistence.
func (c *Catalog) NextIDs() (uint32, uint32) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.nextTableID, c.nextIndexID
}

// SchemaVersion returns a monotonically increasing version bumped on every DDL change.
func (c *Catalog) SchemaVersion() uint64 {
	return c.schemaVersion.Load()
}

// BumpSchemaVersion increments the schema version to invalidate cached plans/functions.
func (c *Catalog) BumpSchemaVersion() {
	c.schemaVersion.Add(1)
}

// FlushMetadata syncs latest B+Tree RootPageIDs & NextRowIDs into the persistent catalog tree.
func (c *Catalog) FlushMetadata() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, td := range c.tablesByID {
		if t, ok := c.tableTrees[td.ID]; ok {
			td.RootPageID = t.RootPageID()
		}
		td.NextRowIDVal = td.nextRowID.Load()
		td.Stats.RowCount = td.rowCount.Load()
		for _, idx := range td.Indexes {
			if it, ok := c.indexTrees[idx.ID]; ok {
				idx.RootPageID = it.RootPageID()
			}
		}
		if err := c.persistTableLocked(td); err != nil {
			return err
		}
	}
	return nil
}

// editTableLocked replaces td with a private copy that may be mutated, and registers the copy.
// Running queries keep using the version they started with, so published TableDef and
// IndexDef values are never modified (apart from fields guarded by c.mu).
func (c *Catalog) editTableLocked(td *TableDef) *TableDef {
	n := &TableDef{
		ID:               td.ID,
		Name:             td.Name,
		Columns:          append([]ColumnDef(nil), td.Columns...),
		PKCols:           append([]int(nil), td.PKCols...),
		HasImplicitRowID: td.HasImplicitRowID,
		AutoIncCol:       td.AutoIncCol,
		NextRowIDVal:     td.NextRowIDVal,
		RootPageID:       td.RootPageID,
		Checks:           append([]CheckConstraint(nil), td.Checks...),
		ForeignKeys:      append([]ForeignKeyDef(nil), td.ForeignKeys...),
		Stats:            td.Stats,
		nextRowID:        td.nextRowID,
		rowCount:         td.rowCount,
	}
	n.statsPtr.Store(td.statsPtr.Load())
	for _, idx := range td.Indexes {
		cp := *idx
		n.Indexes = append(n.Indexes, &cp)
		c.indexes[strings.ToLower(cp.Name)] = &cp
		c.indexesByID[cp.ID] = &cp
	}
	n.refreshColumnCaches()
	c.tables[strings.ToLower(td.Name)] = n
	c.tablesByID[td.ID] = n
	return n
}

func (c *Catalog) persistTableLocked(td *TableDef) error {
	raw, err := json.Marshal(td)
	if err != nil {
		return err
	}
	key := []byte("T:" + strings.ToLower(td.Name))
	return c.catTree.Put(key, raw)
}

func (c *Catalog) GetTable(name string) (*TableDef, bool) {
	c.mu.RLock()
	td, ok := c.tables[TableKey(name)]
	c.mu.RUnlock()
	return td, ok
}

// HasSchema reports whether schema name exists in the catalog (case-insensitive).
func (c *Catalog) HasSchema(name string) bool {
	c.mu.RLock()
	_, ok := c.schemas[strings.ToLower(name)]
	c.mu.RUnlock()
	return ok
}

// ListSchemas returns all schema names in the catalog.
func (c *Catalog) ListSchemas() []string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make([]string, 0, len(c.schemas))
	for _, s := range c.schemas {
		out = append(out, s)
	}
	return out
}

// CreateSchema creates and persists a new schema namespace.
func (c *Catalog) CreateSchema(name string, ifNotExists bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	lname := strings.ToLower(strings.TrimSpace(name))
	if lname == "" {
		return fmt.Errorf("schema name cannot be empty")
	}
	if _, exists := c.schemas[lname]; exists {
		if ifNotExists {
			return nil
		}
		return fmt.Errorf("%w: %s", ErrSchemaExists, name)
	}
	if err := c.catTree.Put([]byte("S:"+lname), []byte(name)); err != nil {
		return err
	}
	c.schemas[lname] = name
	c.schemaVersion.Add(1)
	return nil
}

// ValidateDropSchema checks whether schema name can be dropped before writing to WAL.
func (c *Catalog) ValidateDropSchema(name string, ifExists, cascade bool) (bool, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	lname := strings.ToLower(strings.TrimSpace(name))
	if lname == "public" {
		return false, fmt.Errorf("cannot drop default schema %q", "public")
	}
	if _, exists := c.schemas[lname]; !exists {
		if ifExists {
			return false, nil
		}
		return false, fmt.Errorf("%w: %s", ErrSchemaNotFound, name)
	}
	if !cascade {
		prefix := lname + "."
		for tkey, td := range c.tables {
			if strings.HasPrefix(tkey, prefix) {
				return false, fmt.Errorf("cannot drop schema %q because table %q depends on it (use CASCADE)", name, td.Name)
			}
		}
	}
	return true, nil
}

// DropSchema removes a schema (and its tables when cascade is true).
func (c *Catalog) DropSchema(name string, ifExists, cascade bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	lname := strings.ToLower(strings.TrimSpace(name))
	if lname == "public" {
		return fmt.Errorf("cannot drop default schema %q", "public")
	}
	if _, exists := c.schemas[lname]; !exists {
		if ifExists {
			return nil
		}
		return fmt.Errorf("%w: %s", ErrSchemaNotFound, name)
	}
	prefix := lname + "."
	var toDrop []string
	for tkey, td := range c.tables {
		if strings.HasPrefix(tkey, prefix) {
			if !cascade {
				return fmt.Errorf("cannot drop schema %q because table %q depends on it (use CASCADE)", name, td.Name)
			}
			toDrop = append(toDrop, td.Name)
		}
	}
	for _, tname := range toDrop {
		if _, err := c.dropTableLocked(tname, true); err != nil {
			return err
		}
	}
	_, _ = c.catTree.Delete([]byte("S:" + lname))
	delete(c.schemas, lname)
	c.schemaVersion.Add(1)
	return nil
}

func (c *Catalog) GetTableByID(id uint32) (*TableDef, bool) {
	c.mu.RLock()
	td, ok := c.tablesByID[id]
	c.mu.RUnlock()
	return td, ok
}

func (c *Catalog) GetTableTree(tableID uint32) (*btree.BTree, bool) {
	c.mu.RLock()
	t, ok := c.tableTrees[tableID]
	c.mu.RUnlock()
	return t, ok
}

func (c *Catalog) GetIndexTree(indexID uint32) (*btree.BTree, bool) {
	c.mu.RLock()
	t, ok := c.indexTrees[indexID]
	c.mu.RUnlock()
	return t, ok
}

func (c *Catalog) GetIndex(name string) (*IndexDef, bool) {
	c.mu.RLock()
	idx, ok := c.indexes[strings.ToLower(name)]
	c.mu.RUnlock()
	return idx, ok
}

func (c *Catalog) ListTables() []*TableDef {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make([]*TableDef, 0, len(c.tables))
	for _, td := range c.tables {
		out = append(out, td)
	}
	return out
}

// CreateTable creates a new table, allocates its primary B+Tree (and any UNIQUE column indexes),
// and persists it into the catalog. If forcedID > 0 (WAL replay), uses that ID idempotently.
func (c *Catalog) CreateTable(td *TableDef, forcedID uint32) (*TableDef, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	schema, canonical := NormalizeTableName(td.Name)
	td.Name = canonical
	if !strings.EqualFold(schema, "public") {
		if _, ok := c.schemas[strings.ToLower(schema)]; !ok {
			if forcedID > 0 {
				c.schemas[strings.ToLower(schema)] = schema
			} else {
				return nil, fmt.Errorf("%w: %s", ErrSchemaNotFound, schema)
			}
		}
	}

	lname := strings.ToLower(td.Name)
	if existing, exists := c.tables[lname]; exists {
		if forcedID > 0 && existing.ID == forcedID {
			return existing, nil // Idempotent WAL replay!
		}
		return nil, fmt.Errorf("%w: %s", ErrTableExists, td.Name)
	}

	if forcedID > 0 {
		td.ID = forcedID
		if forcedID >= c.nextTableID {
			c.nextTableID = forcedID + 1
		}
	} else {
		td.ID = c.nextTableID
		c.nextTableID++
	}

	// Create primary clustered B+Tree.
	tree, err := btree.Create(c.bp)
	if err != nil {
		return nil, err
	}
	td.RootPageID = tree.RootPageID()

	// Create B+Trees for any initial UNIQUE constraints/indexes defined in CREATE TABLE.
	for _, idx := range td.Indexes {
		if idx.ID == 0 {
			idx.ID = c.nextIndexID
			c.nextIndexID++
		} else if idx.ID >= c.nextIndexID {
			c.nextIndexID = idx.ID + 1
		}
		idx.TableID = td.ID
		idx.TableName = td.Name
		itree, err := btree.Create(c.bp)
		if err != nil {
			return nil, err
		}
		idx.RootPageID = itree.RootPageID()
		c.indexes[strings.ToLower(idx.Name)] = idx
		c.indexesByID[idx.ID] = idx
		c.indexTrees[idx.ID] = itree
	}

	td.InitRuntime()
	c.tables[lname] = td
	c.tablesByID[td.ID] = td
	c.tableTrees[td.ID] = tree

	if err := c.persistTableLocked(td); err != nil {
		return nil, err
	}
	c.schemaVersion.Add(1)
	return td, nil
}

// ReferencingForeignKeys returns all foreign key constraints (across all tables, including
// self-references) that reference parentTable.
func (c *Catalog) ReferencingForeignKeys(parentTable string) []ReferencingFK {
	c.mu.RLock()
	defer c.mu.RUnlock()
	parentKey := TableKey(parentTable)
	var refs []ReferencingFK
	for _, td := range c.tables {
		for _, fk := range td.ForeignKeys {
			if TableKey(fk.RefTable) == parentKey {
				refs = append(refs, ReferencingFK{ChildTable: td, FK: fk})
			}
		}
	}
	return refs
}

// DropTable removes a table and frees its primary and secondary index B+Trees.
// If cascade is false and another table holds a FOREIGN KEY referencing this table,
// DropTable fails with ErrForeignKeyDependency. If cascade is true, dependent foreign
// key constraints on child tables are dropped (PostgreSQL semantics).
func (c *Catalog) DropTable(name string, cascade bool) (*TableDef, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.dropTableLocked(name, cascade)
}

func (c *Catalog) dropTableLocked(name string, cascade bool) (*TableDef, error) {
	lname := TableKey(name)
	td, ok := c.tables[lname]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrTableNotFound, name)
	}

	// Check for foreign key dependencies from other tables (self-referencing FKs are allowed to drop).
	for _, other := range c.tables {
		if other.ID == td.ID {
			continue
		}
		var kept []ForeignKeyDef
		removed := false
		for _, fk := range other.ForeignKeys {
			if strings.EqualFold(fk.RefTable, td.Name) {
				if !cascade {
					return nil, fmt.Errorf("%w: cannot drop table %q because foreign key %q on table %q depends on it",
						ErrForeignKeyDependency, td.Name, fk.Name, other.Name)
				}
				removed = true
				continue
			}
			kept = append(kept, fk)
		}
		if removed {
			other = c.editTableLocked(other)
			other.ForeignKeys = kept
			if err := c.persistTableLocked(other); err != nil {
				return nil, err
			}
		}
	}

	for _, idx := range td.Indexes {
		if it, ok := c.indexTrees[idx.ID]; ok {
			_ = it.Drop()
			delete(c.indexTrees, idx.ID)
		}
		delete(c.indexes, strings.ToLower(idx.Name))
		delete(c.indexesByID, idx.ID)
	}
	if tt, ok := c.tableTrees[td.ID]; ok {
		_ = tt.Drop()
		delete(c.tableTrees, td.ID)
	}
	delete(c.tables, lname)
	delete(c.tablesByID, td.ID)
	_, _ = c.catTree.Delete([]byte("T:" + lname))
	c.schemaVersion.Add(1)
	return td, nil
}

// CreateIndex registers a new secondary index on tableName and allocates its B+Tree.
// Caller is responsible for backfilling existing table rows into the returned B+Tree.
func (c *Catalog) CreateIndex(idx *IndexDef, forcedID uint32) (*IndexDef, *btree.BTree, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	lidxName := strings.ToLower(idx.Name)
	if existing, ok := c.indexes[lidxName]; ok {
		if forcedID > 0 && existing.ID == forcedID {
			return existing, c.indexTrees[existing.ID], nil
		}
		return nil, nil, fmt.Errorf("%w: %s", ErrIndexExists, idx.Name)
	}
	td, ok := c.tables[TableKey(idx.TableName)]
	if !ok {
		return nil, nil, fmt.Errorf("%w: %s", ErrTableNotFound, idx.TableName)
	}

	colIndices := make([]int, len(idx.Columns))
	for i, colName := range idx.Columns {
		ci := td.ColIndex(colName)
		if ci < 0 {
			return nil, nil, fmt.Errorf("%w: %s on table %s", ErrColumnNotFound, colName, td.Name)
		}
		colIndices[i] = ci
	}
	idx.ColIndices = colIndices
	idx.TableID = td.ID
	idx.TableName = td.Name

	if forcedID > 0 {
		idx.ID = forcedID
		if forcedID >= c.nextIndexID {
			c.nextIndexID = forcedID + 1
		}
	} else {
		idx.ID = c.nextIndexID
		c.nextIndexID++
	}

	itree, err := btree.Create(c.bp)
	if err != nil {
		return nil, nil, err
	}
	idx.RootPageID = itree.RootPageID()

	td = c.editTableLocked(td)
	td.Indexes = append(td.Indexes, idx)
	c.indexes[lidxName] = idx
	c.indexesByID[idx.ID] = idx
	c.indexTrees[idx.ID] = itree

	if err := c.persistTableLocked(td); err != nil {
		return nil, nil, err
	}
	c.schemaVersion.Add(1)
	return idx, itree, nil
}

// DropIndex removes a secondary index and frees its B+Tree.
func (c *Catalog) DropIndex(name string) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	lidxName := strings.ToLower(name)
	idx, ok := c.indexes[lidxName]
	if !ok {
		return fmt.Errorf("%w: %s", ErrIndexNotFound, name)
	}
	if td, ok := c.tablesByID[idx.TableID]; ok {
		if idx.Unique {
			if err := c.checkUniqueIndexNotReferencedByFKLocked(td, idx); err != nil {
				return err
			}
		}
		td = c.editTableLocked(td)
		kept := td.Indexes[:0]
		for _, cur := range td.Indexes {
			if cur.ID != idx.ID {
				kept = append(kept, cur)
			}
		}
		td.Indexes = kept
		_ = c.persistTableLocked(td)
	}
	if it, ok := c.indexTrees[idx.ID]; ok {
		_ = it.Drop()
		delete(c.indexTrees, idx.ID)
	}
	delete(c.indexes, lidxName)
	delete(c.indexesByID, idx.ID)
	c.schemaVersion.Add(1)
	return nil
}

// AddColumn appends a column (and any inline CHECK / FOREIGN KEY constraints) to an existing table
// in O(1) without rewriting stored tuples.
func (c *Catalog) AddColumn(tableName string, col ColumnDef, checks []CheckConstraint, fks []ForeignKeyDef) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	td, ok := c.tables[TableKey(tableName)]
	if !ok {
		return fmt.Errorf("%w: %s", ErrTableNotFound, tableName)
	}
	if td.ColIndex(col.Name) >= 0 {
		return fmt.Errorf("%w: %s", ErrColumnExists, col.Name)
	}
	for _, chk := range checks {
		if c.hasConstraintNameLocked(td, chk.Name) {
			return fmt.Errorf("%w: %s", ErrConstraintExists, chk.Name)
		}
	}
	for _, fk := range fks {
		if c.hasConstraintNameLocked(td, fk.Name) {
			return fmt.Errorf("%w: %s", ErrConstraintExists, fk.Name)
		}
	}
	td = c.editTableLocked(td)
	td.Columns = append(td.Columns, col)
	td.Checks = append(td.Checks, checks...)
	td.ForeignKeys = append(td.ForeignKeys, fks...)
	td.NextRowIDVal = td.nextRowID.Load()
	td.Stats.RowCount = td.rowCount.Load()
	td.refreshColumnCaches()
	if err := c.persistTableLocked(td); err != nil {
		return err
	}
	c.schemaVersion.Add(1)
	return nil
}

func containsInt(s []int, target int) bool {
	for _, v := range s {
		if v == target {
			return true
		}
	}
	return false
}

func shiftIndicesAfterDrop(s []int, dropIdx int) []int {
	if len(s) == 0 {
		return nil
	}
	out := make([]int, len(s))
	for i, v := range s {
		if v > dropIdx {
			out[i] = v - 1
		} else {
			out[i] = v
		}
	}
	return out
}

// ValidateDropColumn checks whether colName can be dropped from tableName before mutating storage or WAL.
// Returns (td, dropIdx, exists, err). When ifExists is true and the column does not exist, returns (td, -1, false, nil).
func (c *Catalog) ValidateDropColumn(tableName, colName string, ifExists, cascade bool) (*TableDef, int, bool, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	td, ok := c.tables[TableKey(tableName)]
	if !ok {
		return nil, -1, false, fmt.Errorf("%w: %s", ErrTableNotFound, tableName)
	}
	dropIdx := td.ColIndex(colName)
	if dropIdx < 0 {
		if ifExists {
			return td, -1, false, nil
		}
		return nil, -1, false, fmt.Errorf("%w: %s on table %s", ErrColumnNotFound, colName, td.Name)
	}
	if len(td.Columns) <= 1 {
		return nil, -1, false, fmt.Errorf("cannot drop the only column %q on table %q", td.Columns[dropIdx].Name, td.Name)
	}
	if !td.HasImplicitRowID && containsInt(td.PKCols, dropIdx) {
		return nil, -1, false, fmt.Errorf("cannot drop PRIMARY KEY column %q on table %q", td.Columns[dropIdx].Name, td.Name)
	}
	if !cascade {
		for _, other := range c.tables {
			if other.ID == td.ID {
				continue
			}
			for _, fk := range other.ForeignKeys {
				if strings.EqualFold(fk.RefTable, td.Name) && containsInt(fk.RefColIndices, dropIdx) {
					return nil, -1, false, fmt.Errorf("%w: cannot drop column %q on table %q because foreign key %q on table %q depends on it",
						ErrForeignKeyDependency, td.Columns[dropIdx].Name, td.Name, fk.Name, other.Name)
				}
			}
		}
	}
	return td, dropIdx, true, nil
}

// DropColumn removes colName from tableName's schema, drops dependent same-table indexes/checks/FKs
// (and cross-table referencing FKs when cascade is true), shifts all remaining column indices, and
// persists updated catalog entries. Caller must rewrite existing stored tuples beforehand.
func (c *Catalog) DropColumn(tableName, colName string, ifExists, cascade bool, dropCheckNames []string) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	td, ok := c.tables[TableKey(tableName)]
	if !ok {
		return false, fmt.Errorf("%w: %s", ErrTableNotFound, tableName)
	}
	dropIdx := td.ColIndex(colName)
	if dropIdx < 0 {
		if ifExists {
			return false, nil
		}
		return false, fmt.Errorf("%w: %s on table %s", ErrColumnNotFound, colName, td.Name)
	}
	if len(td.Columns) <= 1 {
		return false, fmt.Errorf("cannot drop the only column %q on table %q", td.Columns[dropIdx].Name, td.Name)
	}
	if !td.HasImplicitRowID && containsInt(td.PKCols, dropIdx) {
		return false, fmt.Errorf("cannot drop PRIMARY KEY column %q on table %q", td.Columns[dropIdx].Name, td.Name)
	}

	// Pre-check cross-table FK dependencies before mutating any table.
	if !cascade {
		for _, other := range c.tables {
			if other.ID == td.ID {
				continue
			}
			for _, fk := range other.ForeignKeys {
				if strings.EqualFold(fk.RefTable, td.Name) && containsInt(fk.RefColIndices, dropIdx) {
					return false, fmt.Errorf("%w: cannot drop column %q on table %q because foreign key %q on table %q depends on it",
						ErrForeignKeyDependency, td.Columns[dropIdx].Name, td.Name, fk.Name, other.Name)
				}
			}
		}
	}

	td = c.editTableLocked(td)

	// 1. Update or CASCADE-drop cross-table FKs referencing td.
	for _, other := range c.tables {
		if other.ID == td.ID {
			continue
		}
		modified := false
		kept := make([]ForeignKeyDef, 0, len(other.ForeignKeys))
		for _, fk := range other.ForeignKeys {
			if strings.EqualFold(fk.RefTable, td.Name) {
				if containsInt(fk.RefColIndices, dropIdx) {
					modified = true
					continue // CASCADE drop referencing FK
				}
				fkCopy := fk
				fkCopy.RefColIndices = shiftIndicesAfterDrop(fk.RefColIndices, dropIdx)
				kept = append(kept, fkCopy)
				modified = true
			} else {
				kept = append(kept, fk)
			}
		}
		if modified {
			other = c.editTableLocked(other)
			other.ForeignKeys = kept
			if err := c.persistTableLocked(other); err != nil {
				return false, err
			}
		}
	}

	// 2. Drop any secondary/UNIQUE indexes on td involving dropIdx, and shift remaining index ColIndices.
	keptIndexes := make([]*IndexDef, 0, len(td.Indexes))
	for _, idx := range td.Indexes {
		if containsInt(idx.ColIndices, dropIdx) {
			if it, ok := c.indexTrees[idx.ID]; ok {
				_ = it.Drop()
				delete(c.indexTrees, idx.ID)
			}
			delete(c.indexes, strings.ToLower(idx.Name))
			delete(c.indexesByID, idx.ID)
			continue
		}
		idx.ColIndices = shiftIndicesAfterDrop(idx.ColIndices, dropIdx)
		keptIndexes = append(keptIndexes, idx)
	}
	td.Indexes = keptIndexes

	// 3. Drop own FKs involving dropIdx (including self-references), and shift remaining FK indices.
	keptFKs := make([]ForeignKeyDef, 0, len(td.ForeignKeys))
	for _, fk := range td.ForeignKeys {
		isSelf := strings.EqualFold(fk.RefTable, td.Name)
		if containsInt(fk.ColIndices, dropIdx) || (isSelf && containsInt(fk.RefColIndices, dropIdx)) {
			continue
		}
		fkCopy := fk
		fkCopy.ColIndices = shiftIndicesAfterDrop(fk.ColIndices, dropIdx)
		if isSelf {
			fkCopy.RefColIndices = shiftIndicesAfterDrop(fk.RefColIndices, dropIdx)
		}
		keptFKs = append(keptFKs, fkCopy)
	}
	td.ForeignKeys = keptFKs

	// 4. Drop CHECK constraints that referenced the dropped column.
	if len(dropCheckNames) > 0 && len(td.Checks) > 0 {
		dropSet := make(map[string]struct{}, len(dropCheckNames))
		for _, cn := range dropCheckNames {
			dropSet[strings.ToLower(cn)] = struct{}{}
		}
		keptChecks := make([]CheckConstraint, 0, len(td.Checks))
		for _, chk := range td.Checks {
			if _, drop := dropSet[strings.ToLower(chk.Name)]; !drop {
				keptChecks = append(keptChecks, chk)
			}
		}
		td.Checks = keptChecks
	}

	// 5. Remove column and shift PKCols, AutoIncCol, and ColStats.
	newCols := make([]ColumnDef, 0, len(td.Columns)-1)
	newCols = append(newCols, td.Columns[:dropIdx]...)
	newCols = append(newCols, td.Columns[dropIdx+1:]...)
	td.Columns = newCols
	td.PKCols = shiftIndicesAfterDrop(td.PKCols, dropIdx)
	if td.AutoIncCol == dropIdx {
		td.AutoIncCol = -1
	} else if td.AutoIncCol > dropIdx {
		td.AutoIncCol--
	}
	td.NextRowIDVal = td.nextRowID.Load()
	td.Stats.RowCount = td.rowCount.Load()
	if len(td.Stats.ColStats) > dropIdx {
		newStats := make([]ColumnStats, 0, len(td.Stats.ColStats)-1)
		newStats = append(newStats, td.Stats.ColStats[:dropIdx]...)
		newStats = append(newStats, td.Stats.ColStats[dropIdx+1:]...)
		td.Stats.ColStats = newStats
	}
	stCopy := td.Stats
	td.statsPtr.Store(&stCopy)
	if tt, ok := c.tableTrees[td.ID]; ok {
		td.RootPageID = tt.RootPageID()
	}
	td.refreshColumnCaches()

	if err := c.persistTableLocked(td); err != nil {
		return false, err
	}
	c.schemaVersion.Add(1)
	return true, nil
}

func (c *Catalog) hasConstraintNameLocked(td *TableDef, name string) bool {
	for _, existing := range td.Checks {
		if strings.EqualFold(existing.Name, name) {
			return true
		}
	}
	for _, existing := range td.ForeignKeys {
		if strings.EqualFold(existing.Name, name) {
			return true
		}
	}
	for _, idx := range td.Indexes {
		if idx.Unique && strings.EqualFold(idx.Name, name) {
			return true
		}
	}
	return false
}

// AddCheckConstraint adds a named CHECK constraint to tableName and persists it.
func (c *Catalog) AddCheckConstraint(tableName string, chk CheckConstraint) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	td, ok := c.tables[TableKey(tableName)]
	if !ok {
		return fmt.Errorf("%w: %s", ErrTableNotFound, tableName)
	}
	if c.hasConstraintNameLocked(td, chk.Name) {
		return fmt.Errorf("%w: %s", ErrConstraintExists, chk.Name)
	}
	td = c.editTableLocked(td)
	td.Checks = append(td.Checks, chk)
	if err := c.persistTableLocked(td); err != nil {
		return err
	}
	c.schemaVersion.Add(1)
	return nil
}

// AddForeignKey adds a named FOREIGN KEY constraint to tableName and persists it.
func (c *Catalog) AddForeignKey(tableName string, fk ForeignKeyDef) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	td, ok := c.tables[TableKey(tableName)]
	if !ok {
		return fmt.Errorf("%w: %s", ErrTableNotFound, tableName)
	}
	if c.hasConstraintNameLocked(td, fk.Name) {
		return fmt.Errorf("%w: %s", ErrConstraintExists, fk.Name)
	}
	td = c.editTableLocked(td)
	td.ForeignKeys = append(td.ForeignKeys, fk)
	if err := c.persistTableLocked(td); err != nil {
		return err
	}
	c.schemaVersion.Add(1)
	return nil
}

// DropConstraint drops a named CHECK, FOREIGN KEY, or UNIQUE constraint from tableName.
func (c *Catalog) DropConstraint(tableName, constraintName string, ifExists bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	td, ok := c.tables[TableKey(tableName)]
	if !ok {
		return fmt.Errorf("%w: %s", ErrTableNotFound, tableName)
	}

	// 1. Check CHECK constraints
	for i, chk := range td.Checks {
		if strings.EqualFold(chk.Name, constraintName) {
			td = c.editTableLocked(td)
			td.Checks = append(td.Checks[:i], td.Checks[i+1:]...)
			if err := c.persistTableLocked(td); err != nil {
				return err
			}
			c.schemaVersion.Add(1)
			return nil
		}
	}

	// 2. Check FOREIGN KEY constraints
	for i, fk := range td.ForeignKeys {
		if strings.EqualFold(fk.Name, constraintName) {
			td = c.editTableLocked(td)
			td.ForeignKeys = append(td.ForeignKeys[:i], td.ForeignKeys[i+1:]...)
			if err := c.persistTableLocked(td); err != nil {
				return err
			}
			c.schemaVersion.Add(1)
			return nil
		}
	}

	// 3. Check UNIQUE constraints backed by secondary indexes on this table
	for i, idx := range td.Indexes {
		if idx.Unique && strings.EqualFold(idx.Name, constraintName) {
			if err := c.checkUniqueIndexNotReferencedByFKLocked(td, idx); err != nil {
				return err
			}
			td = c.editTableLocked(td)
			td.Indexes = append(td.Indexes[:i], td.Indexes[i+1:]...)
			if it, ok := c.indexTrees[idx.ID]; ok {
				_ = it.Drop()
				delete(c.indexTrees, idx.ID)
			}
			delete(c.indexes, strings.ToLower(idx.Name))
			delete(c.indexesByID, idx.ID)
			if err := c.persistTableLocked(td); err != nil {
				return err
			}
			c.schemaVersion.Add(1)
			return nil
		}
	}

	if ifExists {
		return nil
	}
	return fmt.Errorf("%w: %s on table %s", ErrConstraintNotFound, constraintName, td.Name)
}

func (c *Catalog) checkUniqueIndexNotReferencedByFKLocked(parentTD *TableDef, droppingIdx *IndexDef) error {
	sameSet := func(a, b []int) bool {
		if len(a) != len(b) || len(a) == 0 {
			return false
		}
		for _, x := range a {
			found := false
			for _, y := range b {
				if x == y {
					found = true
					break
				}
			}
			if !found {
				return false
			}
		}
		return true
	}

	// If PK or another UNIQUE index on parentTD still covers the same columns, dropping is safe.
	if !parentTD.HasImplicitRowID && sameSet(parentTD.PKCols, droppingIdx.ColIndices) {
		return nil
	}
	for _, other := range parentTD.Indexes {
		if other.ID != droppingIdx.ID && other.Unique && sameSet(other.ColIndices, droppingIdx.ColIndices) {
			return nil
		}
	}

	for _, tbl := range c.tables {
		for _, fk := range tbl.ForeignKeys {
			if strings.EqualFold(fk.RefTable, parentTD.Name) && sameSet(fk.RefColIndices, droppingIdx.ColIndices) {
				return fmt.Errorf("%w: cannot drop unique index/constraint %q on table %q because foreign key %q on table %q depends on it",
					ErrForeignKeyDependency, droppingIdx.Name, parentTD.Name, fk.Name, tbl.Name)
			}
		}
	}
	return nil
}

// resolveRenameTarget keeps an unqualified newName inside oldName's schema
// (matching PostgreSQL ALTER TABLE schema.old RENAME TO new -> schema.new),
// while honoring an explicit schema prefix in newName.
func resolveRenameTarget(oldName, newName string) (targetSchema, targetCanonical string) {
	if strings.ContainsRune(newName, '.') {
		return NormalizeTableName(newName)
	}
	oldSchema, _ := NormalizeTableName(oldName)
	if strings.EqualFold(oldSchema, "public") {
		return "public", newName
	}
	return oldSchema, oldSchema + "." + newName
}

// RenameTable renames a table in the catalog.
func (c *Catalog) RenameTable(oldName, newName string) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	lOld := TableKey(oldName)
	targetSchema, newCanonical := resolveRenameTarget(oldName, newName)
	if !strings.EqualFold(targetSchema, "public") {
		if _, ok := c.schemas[strings.ToLower(targetSchema)]; !ok {
			return fmt.Errorf("%w: %s", ErrSchemaNotFound, targetSchema)
		}
	}
	lNew := strings.ToLower(newCanonical)
	td, ok := c.tables[lOld]
	if !ok {
		return fmt.Errorf("%w: %s", ErrTableNotFound, oldName)
	}
	if _, dup := c.tables[lNew]; dup {
		return fmt.Errorf("%w: %s", ErrTableExists, newName)
	}
	_, _ = c.catTree.Delete([]byte("T:" + lOld))
	td = c.editTableLocked(td)
	delete(c.tables, lOld)
	td.Name = newCanonical
	for _, idx := range td.Indexes {
		idx.TableName = newCanonical
	}
	c.tables[lNew] = td
	// Update any foreign keys (including self-references) pointing at oldName.
	for _, other := range c.tables {
		updated := false
		for i := range other.ForeignKeys {
			if TableKey(other.ForeignKeys[i].RefTable) == lOld {
				if !updated && other.ID != td.ID {
					other = c.editTableLocked(other)
				}
				other.ForeignKeys[i].RefTable = newCanonical
				updated = true
			}
		}
		if updated && other.ID != td.ID {
			if err := c.persistTableLocked(other); err != nil {
				return err
			}
		}
	}
	if err := c.persistTableLocked(td); err != nil {
		return err
	}
	c.schemaVersion.Add(1)
	return nil
}

// ValidateDropTable checks whether table name can be dropped before writing to WAL.
func (c *Catalog) ValidateDropTable(name string, cascade bool) error {
	c.mu.RLock()
	defer c.mu.RUnlock()

	td, ok := c.tables[TableKey(name)]
	if !ok {
		return fmt.Errorf("%w: %s", ErrTableNotFound, name)
	}
	if !cascade {
		for _, other := range c.tables {
			if other.ID == td.ID {
				continue
			}
			for _, fk := range other.ForeignKeys {
				if strings.EqualFold(fk.RefTable, td.Name) {
					return fmt.Errorf("%w: cannot drop table %q because foreign key %q on table %q depends on it",
						ErrForeignKeyDependency, td.Name, fk.Name, other.Name)
				}
			}
		}
	}
	return nil
}

// ValidateDropIndex checks whether index name can be dropped before writing to WAL.
func (c *Catalog) ValidateDropIndex(name string) error {
	c.mu.RLock()
	defer c.mu.RUnlock()

	idx, ok := c.indexes[strings.ToLower(name)]
	if !ok {
		return fmt.Errorf("%w: %s", ErrIndexNotFound, name)
	}
	if td, ok := c.tablesByID[idx.TableID]; ok && idx.Unique {
		if err := c.checkUniqueIndexNotReferencedByFKLocked(td, idx); err != nil {
			return err
		}
	}
	return nil
}

// ValidateAddColumn checks whether col and its inline constraints can be added before writing to WAL.
func (c *Catalog) ValidateAddColumn(tableName string, col ColumnDef, checks []CheckConstraint, fks []ForeignKeyDef) error {
	c.mu.RLock()
	defer c.mu.RUnlock()

	td, ok := c.tables[TableKey(tableName)]
	if !ok {
		return fmt.Errorf("%w: %s", ErrTableNotFound, tableName)
	}
	if td.ColIndex(col.Name) >= 0 {
		return fmt.Errorf("%w: %s", ErrColumnExists, col.Name)
	}
	for _, chk := range checks {
		if c.hasConstraintNameLocked(td, chk.Name) {
			return fmt.Errorf("%w: %s", ErrConstraintExists, chk.Name)
		}
	}
	for _, fk := range fks {
		if c.hasConstraintNameLocked(td, fk.Name) {
			return fmt.Errorf("%w: %s", ErrConstraintExists, fk.Name)
		}
	}
	return nil
}

// ValidateAddConstraintName checks that constraintName does not already exist on tableName.
func (c *Catalog) ValidateAddConstraintName(tableName, constraintName string) error {
	c.mu.RLock()
	defer c.mu.RUnlock()

	td, ok := c.tables[TableKey(tableName)]
	if !ok {
		return fmt.Errorf("%w: %s", ErrTableNotFound, tableName)
	}
	if c.hasConstraintNameLocked(td, constraintName) {
		return fmt.Errorf("%w: %s", ErrConstraintExists, constraintName)
	}
	return nil
}

// ValidateDropConstraint checks whether constraintName can be dropped before writing to WAL.
// Returns (exists, err).
func (c *Catalog) ValidateDropConstraint(tableName, constraintName string, ifExists bool) (bool, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	td, ok := c.tables[TableKey(tableName)]
	if !ok {
		return false, fmt.Errorf("%w: %s", ErrTableNotFound, tableName)
	}
	for _, chk := range td.Checks {
		if strings.EqualFold(chk.Name, constraintName) {
			return true, nil
		}
	}
	for _, fk := range td.ForeignKeys {
		if strings.EqualFold(fk.Name, constraintName) {
			return true, nil
		}
	}
	for _, idx := range td.Indexes {
		if idx.Unique && strings.EqualFold(idx.Name, constraintName) {
			if err := c.checkUniqueIndexNotReferencedByFKLocked(td, idx); err != nil {
				return false, err
			}
			return true, nil
		}
	}
	if ifExists {
		return false, nil
	}
	return false, fmt.Errorf("%w: %s on table %s", ErrConstraintNotFound, constraintName, td.Name)
}

// ValidateRenameTable checks whether oldName can be renamed to newName before writing to WAL.
func (c *Catalog) ValidateRenameTable(oldName, newName string) error {
	c.mu.RLock()
	defer c.mu.RUnlock()

	if _, ok := c.tables[TableKey(oldName)]; !ok {
		return fmt.Errorf("%w: %s", ErrTableNotFound, oldName)
	}
	targetSchema, newCanonical := resolveRenameTarget(oldName, newName)
	if !strings.EqualFold(targetSchema, "public") {
		if _, ok := c.schemas[strings.ToLower(targetSchema)]; !ok {
			return fmt.Errorf("%w: %s", ErrSchemaNotFound, targetSchema)
		}
	}
	if _, dup := c.tables[strings.ToLower(newCanonical)]; dup {
		return fmt.Errorf("%w: %s", ErrTableExists, newCanonical)
	}
	return nil
}

// --- Custom SQL Functions ---

func (c *Catalog) persistFunctionLocked(fn *FunctionDef) error {
	raw, err := json.Marshal(fn)
	if err != nil {
		return err
	}
	key := []byte("F:" + strings.ToLower(fn.Name))
	return c.catTree.Put(key, raw)
}

func (c *Catalog) GetFunction(name string) (*FunctionDef, bool) {
	c.mu.RLock()
	fn, ok := c.functions[strings.ToLower(name)]
	c.mu.RUnlock()
	return fn, ok
}

func (c *Catalog) ListFunctions() []*FunctionDef {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make([]*FunctionDef, 0, len(c.functions))
	for _, fn := range c.functions {
		out = append(out, fn)
	}
	return out
}

// ValidateCreateFunction checks whether fn name can be created before touching WAL.
// Returns (skip, err): skip is true when ifNotExists is set and the function already exists.
func (c *Catalog) ValidateCreateFunction(name string, orReplace, ifNotExists bool) (bool, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	if _, exists := c.functions[strings.ToLower(name)]; exists {
		if orReplace {
			return false, nil
		}
		if ifNotExists {
			return true, nil
		}
		return false, fmt.Errorf("%w: %s", ErrFunctionExists, name)
	}
	return false, nil
}

// CreateFunction persists a custom SQL function in the catalog.
func (c *Catalog) CreateFunction(fn *FunctionDef, orReplace bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	lname := strings.ToLower(fn.Name)
	if _, exists := c.functions[lname]; exists && !orReplace {
		return fmt.Errorf("%w: %s", ErrFunctionExists, fn.Name)
	}
	cp := *fn
	cp.Params = append([]FuncParamDef(nil), fn.Params...)
	cp.ReturnTable = append([]FuncReturnCol(nil), fn.ReturnTable...)
	if err := c.persistFunctionLocked(&cp); err != nil {
		return err
	}
	c.functions[lname] = &cp
	c.schemaVersion.Add(1)
	return nil
}

// ValidateDropFunction checks whether a custom SQL function can be dropped before touching WAL.
func (c *Catalog) ValidateDropFunction(name string, ifExists bool) (bool, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	if _, ok := c.functions[strings.ToLower(name)]; !ok {
		if ifExists {
			return false, nil
		}
		return false, fmt.Errorf("%w: %s", ErrFunctionNotFound, name)
	}
	return true, nil
}

// DropFunction removes a custom SQL function from the catalog.
func (c *Catalog) DropFunction(name string, ifExists bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	lname := strings.ToLower(name)
	if _, ok := c.functions[lname]; !ok {
		if ifExists {
			return nil
		}
		return fmt.Errorf("%w: %s", ErrFunctionNotFound, name)
	}
	_, _ = c.catTree.Delete([]byte("F:" + lname))
	delete(c.functions, lname)
	c.schemaVersion.Add(1)
	return nil
}

// UpdateStats updates table cardinality & column statistics after ANALYZE.
func (c *Catalog) UpdateStats(tableName string, stats TableStats) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	td, ok := c.tables[TableKey(tableName)]
	if !ok {
		return fmt.Errorf("%w: %s", ErrTableNotFound, tableName)
	}
	td = c.editTableLocked(td)
	td.Stats = stats
	td.rowCount.Store(stats.RowCount)
	stCopy := stats
	td.statsPtr.Store(&stCopy)
	return c.persistTableLocked(td)
}
