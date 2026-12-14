package types

import (
	"encoding/binary"
	"fmt"
	"math"
)

// Tuple binary layout:
//   [0]       flags: bit 0 = wideOffsets (0 -> uint16 offsets, 1 -> uint32 offsets)
//   [1..2]    colCount uint16 (little endian)
//   [3..3+B)  nullBitmap of length B = (colCount+7)/8 (bit i set => col i is NULL)
//   offsets   (colCount+1) * (2 or 4 bytes): relative byte offset into payload section
//   payload   concatenated non-null column encodings:
//               Bool:      1 byte (0 or 1)
//               Int:       8 bytes LE
//               Float:     8 bytes LE (IEEE754 bits)
//               Timestamp: 8 bytes LE (unix nanos)
//               Text/Blob: raw bytes (exact length = offsets[i+1] - offsets[i])

const tupleFlagWideOffsets byte = 1 << 0

// EncodeTuple encodes row values into dst and returns the resulting slice.
func EncodeTuple(dst []byte, row []Value) []byte {
	n := len(row)
	nullBytes := (n + 7) / 8

	// Compute exact payload size first so we know whether uint16 offsets suffice.
	payloadSize := 0
	for i := 0; i < n; i++ {
		v := row[i]
		switch v.Type {
		case TypeNull:
		case TypeBool:
			payloadSize += 1
		case TypeInt, TypeFloat, TypeTimestamp, TypeTimestamptz:
			payloadSize += 8
		case TypeText, TypeBlob:
			payloadSize += len(v.Str)
		}
	}

	wide := payloadSize > math.MaxUint16
	offsetEntrySize := 2
	if wide {
		offsetEntrySize = 4
	}

	headerSize := 1 + 2 + nullBytes + (n+1)*offsetEntrySize
	totalSize := headerSize + payloadSize

	base := len(dst)
	if cap(dst)-base < totalSize {
		grown := make([]byte, base+totalSize)
		copy(grown, dst)
		dst = grown
	} else {
		dst = dst[:base+totalSize]
	}

	buf := dst[base:]
	if wide {
		buf[0] = tupleFlagWideOffsets
	} else {
		buf[0] = 0
	}
	binary.LittleEndian.PutUint16(buf[1:3], uint16(n))

	nullMap := buf[3 : 3+nullBytes]
	for i := range nullMap {
		nullMap[i] = 0
	}

	offsetsPos := 3 + nullBytes
	payloadPos := headerSize
	cur := 0

	for i := 0; i < n; i++ {
		if wide {
			binary.LittleEndian.PutUint32(buf[offsetsPos+i*4:], uint32(cur))
		} else {
			binary.LittleEndian.PutUint16(buf[offsetsPos+i*2:], uint16(cur))
		}

		v := row[i]
		switch v.Type {
		case TypeNull:
			nullMap[i>>3] |= 1 << (uint(i) & 7)
		case TypeBool:
			if v.Int != 0 {
				buf[payloadPos+cur] = 1
			} else {
				buf[payloadPos+cur] = 0
			}
			cur += 1
		case TypeInt, TypeFloat, TypeTimestamp, TypeTimestamptz:
			binary.LittleEndian.PutUint64(buf[payloadPos+cur:], uint64(v.Int))
			cur += 8
		case TypeText, TypeBlob:
			copy(buf[payloadPos+cur:], v.Str)
			cur += len(v.Str)
		}
	}

	if wide {
		binary.LittleEndian.PutUint32(buf[offsetsPos+n*4:], uint32(cur))
	} else {
		binary.LittleEndian.PutUint16(buf[offsetsPos+n*2:], uint16(cur))
	}

	return dst
}

// DecodeTuple decodes all schema columns from raw tuple bytes into dst (reusing dst if cap allows).
// If the tuple was written under an older schema with fewer columns, missing columns receive
// defaults[i] (if provided) or NullValue().
func DecodeTuple(raw []byte, colTypes []DataType, defaults []Value, dst []Value) ([]Value, error) {
	if len(raw) < 3 {
		return nil, fmt.Errorf("corrupt tuple: too short (%d bytes)", len(raw))
	}
	wide := (raw[0] & tupleFlagWideOffsets) != 0
	storedCols := int(binary.LittleEndian.Uint16(raw[1:3]))
	nullBytes := (storedCols + 7) / 8
	offsetSize := 2
	if wide {
		offsetSize = 4
	}
	offsetsPos := 3 + nullBytes
	payloadPos := offsetsPos + (storedCols+1)*offsetSize
	if payloadPos > len(raw) {
		return nil, fmt.Errorf("corrupt tuple: header exceeds buffer")
	}

	n := len(colTypes)
	if cap(dst) < n {
		dst = make([]Value, n)
	} else {
		dst = dst[:n]
	}

	nullMap := raw[3 : 3+nullBytes]
	payload := raw[payloadPos:]

	for i := 0; i < n; i++ {
		if i >= storedCols {
			if i < len(defaults) {
				dst[i] = defaults[i]
			} else {
				dst[i] = NullValue()
			}
			continue
		}
		if (nullMap[i>>3] & (1 << (uint(i) & 7))) != 0 {
			dst[i] = NullValue()
			continue
		}
		var start, end int
		if wide {
			start = int(binary.LittleEndian.Uint32(raw[offsetsPos+i*4:]))
			end = int(binary.LittleEndian.Uint32(raw[offsetsPos+(i+1)*4:]))
		} else {
			start = int(binary.LittleEndian.Uint16(raw[offsetsPos+i*2:]))
			end = int(binary.LittleEndian.Uint16(raw[offsetsPos+(i+1)*2:]))
		}
		if end > len(payload) || start > end {
			return nil, fmt.Errorf("corrupt tuple: invalid offset [%d:%d] for len %d", start, end, len(payload))
		}
		dst[i] = decodeColValue(colTypes[i], payload[start:end])
	}
	return dst, nil
}

// DecodeTupleProjected decodes ONLY the requested column indices from raw tuple bytes,
// avoiding decoding (and allocating strings for) unreferenced columns.
func DecodeTupleProjected(raw []byte, colTypes []DataType, defaults []Value, colIndices []int, dst []Value) ([]Value, error) {
	if len(raw) < 3 {
		return nil, fmt.Errorf("corrupt tuple: too short (%d bytes)", len(raw))
	}
	wide := (raw[0] & tupleFlagWideOffsets) != 0
	storedCols := int(binary.LittleEndian.Uint16(raw[1:3]))
	nullBytes := (storedCols + 7) / 8
	offsetSize := 2
	if wide {
		offsetSize = 4
	}
	offsetsPos := 3 + nullBytes
	payloadPos := offsetsPos + (storedCols+1)*offsetSize
	if payloadPos > len(raw) {
		return nil, fmt.Errorf("corrupt tuple: header exceeds buffer")
	}

	outN := len(colIndices)
	if cap(dst) < outN {
		dst = make([]Value, outN)
	} else {
		dst = dst[:outN]
	}

	nullMap := raw[3 : 3+nullBytes]
	payload := raw[payloadPos:]

	for outIdx, colIdx := range colIndices {
		if colIdx >= storedCols {
			if colIdx < len(defaults) {
				dst[outIdx] = defaults[colIdx]
			} else {
				dst[outIdx] = NullValue()
			}
			continue
		}
		if (nullMap[colIdx>>3] & (1 << (uint(colIdx) & 7))) != 0 {
			dst[outIdx] = NullValue()
			continue
		}
		var start, end int
		if wide {
			start = int(binary.LittleEndian.Uint32(raw[offsetsPos+colIdx*4:]))
			end = int(binary.LittleEndian.Uint32(raw[offsetsPos+(colIdx+1)*4:]))
		} else {
			start = int(binary.LittleEndian.Uint16(raw[offsetsPos+colIdx*2:]))
			end = int(binary.LittleEndian.Uint16(raw[offsetsPos+(colIdx+1)*2:]))
		}
		if end > len(payload) || start > end {
			return nil, fmt.Errorf("corrupt tuple: invalid offset [%d:%d] for len %d", start, end, len(payload))
		}
		dst[outIdx] = decodeColValue(colTypes[colIdx], payload[start:end])
	}
	return dst, nil
}

func decodeColValue(dt DataType, b []byte) Value {
	switch dt {
	case TypeBool:
		if len(b) > 0 && b[0] != 0 {
			return BoolValue(true)
		}
		return BoolValue(false)
	case TypeInt:
		if len(b) >= 8 {
			return IntValue(int64(binary.LittleEndian.Uint64(b)))
		}
		return IntValue(0)
	case TypeFloat:
		if len(b) >= 8 {
			return Value{Type: TypeFloat, Int: int64(binary.LittleEndian.Uint64(b))}
		}
		return FloatValue(0)
	case TypeTimestamp:
		if len(b) >= 8 {
			return TimestampNanosValue(int64(binary.LittleEndian.Uint64(b)))
		}
		return TimestampNanosValue(0)
	case TypeTimestamptz:
		if len(b) >= 8 {
			return TimestamptzNanosValue(int64(binary.LittleEndian.Uint64(b)), "")
		}
		return TimestamptzNanosValue(0, "")
	case TypeText:
		return TextValue(string(b))
	case TypeBlob:
		return Value{Type: TypeBlob, Str: string(b)}
	default:
		return NullValue()
	}
}
