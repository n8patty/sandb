package planner

import (
	"sync"

	"sandb/internal/sql"
)

// CachedEntry stores a parsed AST and (for SELECT statements) its pre-compiled immutable PlanNode.
type CachedEntry struct {
	SchemaVer uint64
	Stmt      sql.Stmt
	Plan      PlanNode
}

// PlanCache is a lightweight, thread-safe LRU-evicting query parse & plan cache.
// Because PlanNode trees are immutable, concurrent queries reuse the exact same compiled plan
// with zero lexing, parsing, or optimization overhead.
type PlanCache struct {
	mu      sync.RWMutex
	maxSize int
	entries map[string]*CachedEntry
	order   []string
}

func NewPlanCache(maxSize int) *PlanCache {
	if maxSize <= 0 {
		maxSize = 1024
	}
	return &PlanCache{
		maxSize: maxSize,
		entries: make(map[string]*CachedEntry, maxSize),
		order:   make([]string, 0, maxSize),
	}
}

func (c *PlanCache) Get(query string, schemaVer uint64) (*CachedEntry, bool) {
	c.mu.RLock()
	e, ok := c.entries[query]
	c.mu.RUnlock()
	if !ok || e.SchemaVer != schemaVer {
		return nil, false
	}
	return e, true
}

func (c *PlanCache) Put(query string, entry *CachedEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, exists := c.entries[query]; !exists {
		if len(c.order) >= c.maxSize {
			// Evict oldest FIFO entry (cheap, zero pointer chasing)
			evict := c.order[0]
			copy(c.order, c.order[1:])
			c.order[len(c.order)-1] = query
			delete(c.entries, evict)
		} else {
			c.order = append(c.order, query)
		}
	}
	c.entries[query] = entry
}

func (c *PlanCache) Clear() {
	c.mu.Lock()
	clear(c.entries)
	c.order = c.order[:0]
	c.mu.Unlock()
}
