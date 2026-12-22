package storage

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
)

var (
	ErrCorruptPage  = errors.New("corrupt page checksum")
	ErrCorruptMeta  = errors.New("corrupt database metadata header")
	ErrPageNotFound = errors.New("page out of bounds")
)

var metaMagic = [8]byte{'S', 'A', 'N', 'D', 'B', '0', '0', '1'}

const metaVersion uint32 = 1

// MetaState represents the durable database superblock persisted in alternating Pages 0 & 1.
type MetaState struct {
	Generation    uint64
	TotalPages    uint32
	CatalogRoot   PageID
	FreeListHead  PageID
	NextTxID      uint64
	CheckpointLSN uint64
	NextTableID   uint32
	NextIndexID   uint32
}

// EncodeMeta serializes MetaState into page (Pages 0 or 1 depending on Generation&1).
func EncodeMeta(p *Page, m MetaState) {
	pid := PageID(m.Generation & 1)
	p.Init(pid, PageTypeMeta)
	pos := PageHeaderSize
	copy(p[pos:pos+8], metaMagic[:])
	pos += 8
	binary.LittleEndian.PutUint32(p[pos:], metaVersion)
	pos += 4
	binary.LittleEndian.PutUint32(p[pos:], PageSize)
	pos += 4
	binary.LittleEndian.PutUint64(p[pos:], m.Generation)
	pos += 8
	binary.LittleEndian.PutUint32(p[pos:], m.TotalPages)
	pos += 4
	binary.LittleEndian.PutUint32(p[pos:], uint32(m.CatalogRoot))
	pos += 4
	binary.LittleEndian.PutUint32(p[pos:], uint32(m.FreeListHead))
	pos += 4
	binary.LittleEndian.PutUint64(p[pos:], m.NextTxID)
	pos += 8
	binary.LittleEndian.PutUint64(p[pos:], m.CheckpointLSN)
	pos += 8
	binary.LittleEndian.PutUint32(p[pos:], m.NextTableID)
	pos += 4
	binary.LittleEndian.PutUint32(p[pos:], m.NextIndexID)
	p.UpdateChecksum()
}

// DecodeMeta parses and verifies a MetaPage.
func DecodeMeta(p *Page) (MetaState, error) {
	if !p.VerifyChecksum() {
		return MetaState{}, ErrCorruptPage
	}
	if p.Type() != PageTypeMeta {
		return MetaState{}, ErrCorruptMeta
	}
	pos := PageHeaderSize
	for i := 0; i < 8; i++ {
		if p[pos+i] != metaMagic[i] {
			return MetaState{}, ErrCorruptMeta
		}
	}
	pos += 8
	ver := binary.LittleEndian.Uint32(p[pos:])
	pos += 4
	ps := binary.LittleEndian.Uint32(p[pos:])
	pos += 4
	if ver != metaVersion || ps != PageSize {
		return MetaState{}, fmt.Errorf("%w: unsupported version=%d pageSize=%d", ErrCorruptMeta, ver, ps)
	}
	var m MetaState
	m.Generation = binary.LittleEndian.Uint64(p[pos:])
	pos += 8
	m.TotalPages = binary.LittleEndian.Uint32(p[pos:])
	pos += 4
	m.CatalogRoot = PageID(binary.LittleEndian.Uint32(p[pos:]))
	pos += 4
	m.FreeListHead = PageID(binary.LittleEndian.Uint32(p[pos:]))
	pos += 4
	m.NextTxID = binary.LittleEndian.Uint64(p[pos:])
	pos += 8
	m.CheckpointLSN = binary.LittleEndian.Uint64(p[pos:])
	pos += 8
	m.NextTableID = binary.LittleEndian.Uint32(p[pos:])
	pos += 4
	m.NextIndexID = binary.LittleEndian.Uint32(p[pos:])
	return m, nil
}

// PageStore abstracts random-access 8KB page storage (disk file or in-memory).
type PageStore interface {
	ReadPage(id PageID, dst *Page) error
	WritePage(id PageID, src *Page) error
	Sync() error
	SizePages() (uint32, error)
	IsMemory() bool
	Path() string
	Close() error
}

// FileStore stores pages in an OS file using lock-free pread/pwrite (ReadAt/WriteAt).
type FileStore struct {
	path string
	file *os.File
}

// ErrDatabaseInUse is returned when the database file is already open elsewhere.
var ErrDatabaseInUse = errors.New("database is already open in another sandb process (such as sandb-tui); close it and try again")

// OpenFileStore opens or creates a paged database file on disk. It holds an exclusive lock
// until Close: each open database caches pages and log positions in memory, so two of them
// on one file would overwrite each other's commits.
func OpenFileStore(path string) (*FileStore, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0644)
	if err != nil {
		return nil, err
	}
	if err := lockFile(f); err != nil {
		_ = f.Close()
		return nil, err
	}
	return &FileStore{path: path, file: f}, nil
}

func (fs *FileStore) ReadPage(id PageID, dst *Page) error {
	off := int64(id) * PageSize
	n, err := fs.file.ReadAt(dst[:], off)
	if err != nil {
		if errors.Is(err, io.EOF) && n < PageSize {
			return fmt.Errorf("%w: page %d", ErrPageNotFound, id)
		}
		return err
	}
	return nil
}

func (fs *FileStore) WritePage(id PageID, src *Page) error {
	off := int64(id) * PageSize
	_, err := fs.file.WriteAt(src[:], off)
	return err
}

func (fs *FileStore) Sync() error {
	return fs.file.Sync()
}

func (fs *FileStore) SizePages() (uint32, error) {
	st, err := fs.file.Stat()
	if err != nil {
		return 0, err
	}
	return uint32(st.Size() / PageSize), nil
}

func (fs *FileStore) IsMemory() bool { return false }
func (fs *FileStore) Path() string   { return fs.path }
func (fs *FileStore) Close() error   { return fs.file.Close() }

// MemStore implements PageStore entirely in RAM for :memory: databases and tests.
type MemStore struct {
	mu    sync.RWMutex
	pages []*Page
}

func NewMemStore() *MemStore {
	return &MemStore{}
}

func (ms *MemStore) ReadPage(id PageID, dst *Page) error {
	ms.mu.RLock()
	defer ms.mu.RUnlock()
	if int(id) >= len(ms.pages) || ms.pages[id] == nil {
		return fmt.Errorf("%w: page %d", ErrPageNotFound, id)
	}
	*dst = *ms.pages[id]
	return nil
}

func (ms *MemStore) WritePage(id PageID, src *Page) error {
	ms.mu.Lock()
	defer ms.mu.Unlock()
	if int(id) >= len(ms.pages) {
		newLen := int(id) + 1
		if newLen > cap(ms.pages) {
			grown := make([]*Page, newLen, max(newLen, cap(ms.pages)*2))
			copy(grown, ms.pages)
			ms.pages = grown
		} else {
			ms.pages = ms.pages[:newLen]
		}
	}
	if ms.pages[id] == nil {
		ms.pages[id] = new(Page)
	}
	*ms.pages[id] = *src
	return nil
}

func (ms *MemStore) Sync() error { return nil }

func (ms *MemStore) SizePages() (uint32, error) {
	ms.mu.RLock()
	defer ms.mu.RUnlock()
	return uint32(len(ms.pages)), nil
}

func (ms *MemStore) IsMemory() bool { return true }
func (ms *MemStore) Path() string   { return ":memory:" }
func (ms *MemStore) Close() error   { return nil }
