package storage

import (
	"encoding/binary"
	"hash/crc32"
)

const (
	// PageSize is 8KB, balancing high B+Tree fanout with compact I/O units.
	PageSize = 8192

	// PageHeaderSize is the fixed common header at the start of every page.
	PageHeaderSize = 40

	// SlotSize is (offset uint16, length uint16).
	SlotSize = 4

	// OverflowPayloadCap is the max payload stored in one overflow page.
	OverflowPayloadCap = PageSize - PageHeaderSize

	// InvalidPageID represents a null/absent page pointer.
	InvalidPageID PageID = 0
)

// PageID uniquely identifies an 8KB page in a database file.
type PageID uint32

// PageType identifies the structural role of a page.
type PageType uint8

const (
	PageTypeInvalid       PageType = 0
	PageTypeMeta          PageType = 1
	PageTypeBTreeInternal PageType = 2
	PageTypeBTreeLeaf     PageType = 3
	PageTypeOverflow      PageType = 4
	PageTypeFreeList      PageType = 5
)

// Header field byte offsets.
const (
	offChecksum     = 0  // uint32
	offPageID       = 4  // uint32
	offLSN          = 8  // uint64
	offPageType     = 16 // uint8
	offFlags        = 17 // uint8
	offSlotCount    = 18 // uint16
	offFreeStart    = 20 // uint16
	offFreeEnd      = 22 // uint16
	offFragmented   = 24 // uint16
	offReserved     = 26 // uint16
	offRightSibling = 28 // uint32
	offLeftSibling  = 32 // uint32
	offExtra        = 36 // uint32
)

// crc32cTable uses Castagnoli polynomial for hardware-accelerated SSE4.2 / ARM64 CRC32C.
var crc32cTable = crc32.MakeTable(crc32.Castagnoli)

// ChecksumBytes returns the hardware-accelerated CRC32C checksum of b.
func ChecksumBytes(b []byte) uint32 {
	return crc32.Checksum(b, crc32cTable)
}

// Page is a fixed 8KB slotted page buffer.
type Page [PageSize]byte

// Init initializes a blank slotted page with the given id and type.
func (p *Page) Init(id PageID, typ PageType) {
	clear(p[:])
	binary.LittleEndian.PutUint32(p[offPageID:], uint32(id))
	p[offPageType] = uint8(typ)
	binary.LittleEndian.PutUint16(p[offSlotCount:], 0)
	binary.LittleEndian.PutUint16(p[offFreeStart:], PageHeaderSize)
	binary.LittleEndian.PutUint16(p[offFreeEnd:], PageSize)
	binary.LittleEndian.PutUint16(p[offFragmented:], 0)
}

func (p *Page) Checksum() uint32     { return binary.LittleEndian.Uint32(p[offChecksum:]) }
func (p *Page) PageID() PageID       { return PageID(binary.LittleEndian.Uint32(p[offPageID:])) }
func (p *Page) SetPageID(id PageID)  { binary.LittleEndian.PutUint32(p[offPageID:], uint32(id)) }
func (p *Page) LSN() uint64          { return binary.LittleEndian.Uint64(p[offLSN:]) }
func (p *Page) SetLSN(lsn uint64)    { binary.LittleEndian.PutUint64(p[offLSN:], lsn) }
func (p *Page) Type() PageType       { return PageType(p[offPageType]) }
func (p *Page) SetType(t PageType)   { p[offPageType] = uint8(t) }
func (p *Page) Flags() uint8         { return p[offFlags] }
func (p *Page) SetFlags(f uint8)     { p[offFlags] = f }
func (p *Page) SlotCount() int       { return int(binary.LittleEndian.Uint16(p[offSlotCount:])) }
func (p *Page) FreeStart() int       { return int(binary.LittleEndian.Uint16(p[offFreeStart:])) }
func (p *Page) FreeEnd() int         { return int(binary.LittleEndian.Uint16(p[offFreeEnd:])) }
func (p *Page) Fragmented() int      { return int(binary.LittleEndian.Uint16(p[offFragmented:])) }
func (p *Page) RightSibling() PageID { return PageID(binary.LittleEndian.Uint32(p[offRightSibling:])) }
func (p *Page) SetRightSibling(id PageID) {
	binary.LittleEndian.PutUint32(p[offRightSibling:], uint32(id))
}
func (p *Page) LeftSibling() PageID { return PageID(binary.LittleEndian.Uint32(p[offLeftSibling:])) }
func (p *Page) SetLeftSibling(id PageID) {
	binary.LittleEndian.PutUint32(p[offLeftSibling:], uint32(id))
}
func (p *Page) Extra() uint32     { return binary.LittleEndian.Uint32(p[offExtra:]) }
func (p *Page) SetExtra(v uint32) { binary.LittleEndian.PutUint32(p[offExtra:], v) }

func (p *Page) setSlotCount(n int)  { binary.LittleEndian.PutUint16(p[offSlotCount:], uint16(n)) }
func (p *Page) setFreeStart(n int)  { binary.LittleEndian.PutUint16(p[offFreeStart:], uint16(n)) }
func (p *Page) setFreeEnd(n int)    { binary.LittleEndian.PutUint16(p[offFreeEnd:], uint16(n)) }
func (p *Page) setFragmented(n int) { binary.LittleEndian.PutUint16(p[offFragmented:], uint16(n)) }

// UpdateChecksum computes and writes the CRC32C checksum over bytes [4:PageSize].
func (p *Page) UpdateChecksum() {
	sum := ChecksumBytes(p[4:])
	binary.LittleEndian.PutUint32(p[offChecksum:], sum)
}

// VerifyChecksum checks whether the stored CRC32C matches the page contents.
func (p *Page) VerifyChecksum() bool {
	return p.Checksum() == ChecksumBytes(p[4:])
}

// ContiguousFreeSpace returns the immediately usable contiguous gap between slots and cells.
func (p *Page) ContiguousFreeSpace() int {
	return p.FreeEnd() - p.FreeStart()
}

// TotalFreeSpace returns total free space available after compaction.
func (p *Page) TotalFreeSpace() int {
	return (p.FreeEnd() - p.FreeStart()) + p.Fragmented()
}

// UsedBytes returns bytes actively occupied by slots and live cells (excluding header).
func (p *Page) UsedBytes() int {
	return (PageSize - PageHeaderSize) - p.TotalFreeSpace()
}

// SlotMeta returns the (offset, length) of slot idx.
func (p *Page) SlotMeta(idx int) (uint16, uint16) {
	pos := PageHeaderSize + idx*SlotSize
	return binary.LittleEndian.Uint16(p[pos:]), binary.LittleEndian.Uint16(p[pos+2:])
}

func (p *Page) setSlotMeta(idx int, offset, length uint16) {
	pos := PageHeaderSize + idx*SlotSize
	binary.LittleEndian.PutUint16(p[pos:], offset)
	binary.LittleEndian.PutUint16(p[pos+2:], length)
}

// Cell returns a zero-copy slice pointing directly to the payload of slot idx inside the page.
// Callers must hold the page latch while reading this slice.
func (p *Page) Cell(idx int) []byte {
	off, length := p.SlotMeta(idx)
	return p[off : off+length]
}

// InsertSlotAt inserts cell at slot position idx (0 <= idx <= SlotCount), shifting later slots right.
// Returns false if the page does not have enough space (even after compaction).
func (p *Page) InsertSlotAt(idx int, cell []byte) bool {
	needed := len(cell) + SlotSize
	if p.ContiguousFreeSpace() < needed {
		if p.TotalFreeSpace() < needed {
			return false
		}
		p.Compact()
		if p.ContiguousFreeSpace() < needed {
			return false
		}
	}

	sc := p.SlotCount()
	newOff := p.FreeEnd() - len(cell)
	copy(p[newOff:newOff+len(cell)], cell)
	p.setFreeEnd(newOff)

	// Shift slot entries [idx..sc) right by 1 slot (4 bytes).
	if idx < sc {
		srcStart := PageHeaderSize + idx*SlotSize
		srcEnd := PageHeaderSize + sc*SlotSize
		copy(p[srcStart+SlotSize:srcEnd+SlotSize], p[srcStart:srcEnd])
	}
	p.setSlotMeta(idx, uint16(newOff), uint16(len(cell)))
	p.setSlotCount(sc + 1)
	p.setFreeStart(PageHeaderSize + (sc+1)*SlotSize)
	return true
}

// UpdateSlot replaces the payload of slot idx.
// Returns false without modifying the page if the new cell cannot fit.
func (p *Page) UpdateSlot(idx int, cell []byte) bool {
	oldOff, oldLen := p.SlotMeta(idx)
	newLen := len(cell)

	// Fast path: fits in place!
	if newLen <= int(oldLen) {
		copy(p[oldOff:int(oldOff)+newLen], cell)
		p.setSlotMeta(idx, oldOff, uint16(newLen))
		if newLen < int(oldLen) {
			p.setFragmented(p.Fragmented() + (int(oldLen) - newLen))
		}
		return true
	}

	// Check if total space (including old cell's bytes) is enough.
	if p.TotalFreeSpace()+int(oldLen) < newLen {
		return false
	}

	// If contiguous free space is enough without compacting, allocate directly.
	if p.ContiguousFreeSpace() >= newLen {
		newOff := p.FreeEnd() - newLen
		copy(p[newOff:newOff+newLen], cell)
		p.setFreeEnd(newOff)
		p.setSlotMeta(idx, uint16(newOff), uint16(newLen))
		p.setFragmented(p.Fragmented() + int(oldLen))
		return true
	}

	// Mark old slot length 0 temporarily so Compact reclaims it cleanly, then place new cell.
	p.setSlotMeta(idx, 0, 0)
	p.setFragmented(p.Fragmented() + int(oldLen))
	p.Compact()

	newOff := p.FreeEnd() - newLen
	copy(p[newOff:newOff+newLen], cell)
	p.setFreeEnd(newOff)
	p.setSlotMeta(idx, uint16(newOff), uint16(newLen))
	return true
}

// DeleteSlot removes slot idx, shifting subsequent slots left.
func (p *Page) DeleteSlot(idx int) {
	sc := p.SlotCount()
	_, oldLen := p.SlotMeta(idx)

	if idx+1 < sc {
		dstStart := PageHeaderSize + idx*SlotSize
		srcStart := PageHeaderSize + (idx+1)*SlotSize
		srcEnd := PageHeaderSize + sc*SlotSize
		copy(p[dstStart:srcEnd-SlotSize], p[srcStart:srcEnd])
	}
	p.setSlotCount(sc - 1)
	p.setFreeStart(PageHeaderSize + (sc-1)*SlotSize)
	p.setFragmented(p.Fragmented() + int(oldLen))
}

// Compact defragments the cell area using a stack-allocated buffer (zero heap allocations).
func (p *Page) Compact() {
	var scratch Page
	copy(scratch[:PageHeaderSize], p[:PageHeaderSize])

	sc := p.SlotCount()
	writeEnd := PageSize
	for i := 0; i < sc; i++ {
		off, length := p.SlotMeta(i)
		if length == 0 {
			scratch.setSlotMeta(i, 0, 0)
			continue
		}
		writeEnd -= int(length)
		copy(scratch[writeEnd:writeEnd+int(length)], p[off:off+length])
		scratch.setSlotMeta(i, uint16(writeEnd), length)
	}
	scratch.setFreeStart(PageHeaderSize + sc*SlotSize)
	scratch.setFreeEnd(writeEnd)
	scratch.setFragmented(0)

	*p = scratch
}

// ResetSlots clears all slots on a page while preserving header fields like PageID/Type/Siblings.
func (p *Page) ResetSlots() {
	p.setSlotCount(0)
	p.setFreeStart(PageHeaderSize)
	p.setFreeEnd(PageSize)
	p.setFragmented(0)
}
