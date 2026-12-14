package types

import (
	"encoding/binary"
	"fmt"
	"math"
)

const (
	keyTagNull        byte = 0x00
	keyTagBool        byte = 0x01
	keyTagInt         byte = 0x02
	keyTagFloat       byte = 0x03
	keyTagText        byte = 0x04
	keyTagBlob        byte = 0x05
	keyTagTimestamp   byte = 0x06
	keyTagTimestamptz byte = 0x07
)

// AppendKeyValue appends an order-preserving, self-delimiting encoding of v to dst.
// When desc is true, every appended byte is bitwise-inverted so lexicographic order is reversed.
func AppendKeyValue(dst []byte, v Value, desc bool) []byte {
	start := len(dst)
	switch v.Type {
	case TypeNull:
		dst = append(dst, keyTagNull)
	case TypeBool:
		var b byte
		if v.Int != 0 {
			b = 1
		}
		dst = append(dst, keyTagBool, b)
	case TypeInt:
		var buf [9]byte
		buf[0] = keyTagInt
		binary.BigEndian.PutUint64(buf[1:], uint64(v.Int)^(1<<63))
		dst = append(dst, buf[:]...)
	case TypeFloat:
		var buf [9]byte
		buf[0] = keyTagFloat
		f := v.AsFloat()
		if f == 0 {
			f = 0
		}
		bits := math.Float64bits(f)
		if bits&(1<<63) != 0 {
			bits = ^bits
		} else {
			bits ^= 1 << 63
		}
		binary.BigEndian.PutUint64(buf[1:], bits)
		dst = append(dst, buf[:]...)
	case TypeText:
		dst = append(dst, keyTagText)
		dst = appendEscapedBytes(dst, v.Str)
	case TypeBlob:
		dst = append(dst, keyTagBlob)
		dst = appendEscapedBytes(dst, v.Str)
	case TypeTimestamp:
		var buf [9]byte
		buf[0] = keyTagTimestamp
		binary.BigEndian.PutUint64(buf[1:], uint64(v.Int)^(1<<63))
		dst = append(dst, buf[:]...)
	case TypeTimestamptz:
		var buf [9]byte
		buf[0] = keyTagTimestamptz
		binary.BigEndian.PutUint64(buf[1:], uint64(v.Int)^(1<<63))
		dst = append(dst, buf[:]...)
	default:
		dst = append(dst, keyTagNull)
	}

	if desc {
		for i := start; i < len(dst); i++ {
			dst[i] = ^dst[i]
		}
	}
	return dst
}

func appendEscapedBytes(dst []byte, s string) []byte {
	for i := 0; i < len(s); i++ {
		b := s[i]
		if b == 0x00 {
			dst = append(dst, 0x00, 0xFF)
		} else {
			dst = append(dst, b)
		}
	}
	return append(dst, 0x00, 0x00)
}

// EncodeKey encodes a slice of values into a single order-preserving byte slice.
// descFlags may be nil (all ascending) or have len(descFlags) == len(vals).
func EncodeKey(dst []byte, vals []Value, descFlags []bool) []byte {
	for i, v := range vals {
		desc := false
		if i < len(descFlags) {
			desc = descFlags[i]
		}
		dst = AppendKeyValue(dst, v, desc)
	}
	return dst
}

// DecodeKeyValue decodes one Value from src (encoded with given desc direction)
// and returns the Value and remaining unread slice.
func DecodeKeyValue(src []byte, desc bool) (Value, []byte, error) {
	if len(src) == 0 {
		return NullValue(), nil, fmt.Errorf("truncated key")
	}
	getByte := func(b byte) byte {
		if desc {
			return ^b
		}
		return b
	}

	tag := getByte(src[0])
	src = src[1:]

	switch tag {
	case keyTagNull:
		return NullValue(), src, nil
	case keyTagBool:
		if len(src) < 1 {
			return NullValue(), nil, fmt.Errorf("truncated bool key")
		}
		return BoolValue(getByte(src[0]) != 0), src[1:], nil
	case keyTagInt:
		if len(src) < 8 {
			return NullValue(), nil, fmt.Errorf("truncated int key")
		}
		var b [8]byte
		for i := 0; i < 8; i++ {
			b[i] = getByte(src[i])
		}
		u := binary.BigEndian.Uint64(b[:]) ^ (1 << 63)
		return IntValue(int64(u)), src[8:], nil
	case keyTagFloat:
		if len(src) < 8 {
			return NullValue(), nil, fmt.Errorf("truncated float key")
		}
		var b [8]byte
		for i := 0; i < 8; i++ {
			b[i] = getByte(src[i])
		}
		bits := binary.BigEndian.Uint64(b[:])
		if bits&(1<<63) != 0 {
			bits ^= 1 << 63
		} else {
			bits = ^bits
		}
		return FloatValue(math.Float64frombits(bits)), src[8:], nil
	case keyTagText, keyTagBlob:
		out := make([]byte, 0, 16)
		i := 0
		for i < len(src) {
			b := getByte(src[i])
			if b == 0x00 {
				if i+1 >= len(src) {
					return NullValue(), nil, fmt.Errorf("truncated escaped bytes key")
				}
				next := getByte(src[i+1])
				if next == 0x00 {
					// Terminator
					if tag == keyTagText {
						return TextValue(string(out)), src[i+2:], nil
					}
					return BlobValue(out), src[i+2:], nil
				}
				if next == 0xFF {
					out = append(out, 0x00)
					i += 2
					continue
				}
				return NullValue(), nil, fmt.Errorf("invalid escape sequence in key")
			}
			out = append(out, b)
			i++
		}
		return NullValue(), nil, fmt.Errorf("unterminated bytes key")
	case keyTagTimestamp:
		if len(src) < 8 {
			return NullValue(), nil, fmt.Errorf("truncated timestamp key")
		}
		var b [8]byte
		for i := 0; i < 8; i++ {
			b[i] = getByte(src[i])
		}
		u := binary.BigEndian.Uint64(b[:]) ^ (1 << 63)
		return TimestampNanosValue(int64(u)), src[8:], nil
	case keyTagTimestamptz:
		if len(src) < 8 {
			return NullValue(), nil, fmt.Errorf("truncated timestamptz key")
		}
		var b [8]byte
		for i := 0; i < 8; i++ {
			b[i] = getByte(src[i])
		}
		u := binary.BigEndian.Uint64(b[:]) ^ (1 << 63)
		return TimestamptzNanosValue(int64(u), ""), src[8:], nil
	default:
		return NullValue(), nil, fmt.Errorf("unknown key tag 0x%02x", tag)
	}
}

// DecodeKey decodes n values from src using optional descFlags.
func DecodeKey(src []byte, n int, descFlags []bool) ([]Value, []byte, error) {
	vals := make([]Value, n)
	rem := src
	for i := 0; i < n; i++ {
		desc := false
		if i < len(descFlags) {
			desc = descFlags[i]
		}
		v, next, err := DecodeKeyValue(rem, desc)
		if err != nil {
			return nil, nil, err
		}
		vals[i] = v
		rem = next
	}
	return vals, rem, nil
}

// AppendVersionedKey appends logicalKey + inverted BigEndian uint64(ts)
// so newer timestamps (larger ts) sort FIRST for any given logicalKey.
func AppendVersionedKey(dst, logicalKey []byte, ts uint64) []byte {
	dst = append(dst, logicalKey...)
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], ^ts)
	return append(dst, buf[:]...)
}

// EncodeVersionedKey returns a newly allocated versioned physical key.
func EncodeVersionedKey(logicalKey []byte, ts uint64) []byte {
	out := make([]byte, len(logicalKey)+8)
	copy(out, logicalKey)
	binary.BigEndian.PutUint64(out[len(logicalKey):], ^ts)
	return out
}

// SplitVersionedKey extracts the logical key prefix and MVCC timestamp from a physical key.
func SplitVersionedKey(physKey []byte) ([]byte, uint64) {
	n := len(physKey) - 8
	ts := ^binary.BigEndian.Uint64(physKey[n:])
	return physKey[:n], ts
}

// PrefixEnd returns the smallest byte slice strictly greater than any slice
// starting with prefix, or nil if prefix consists solely of 0xFF bytes.
func PrefixEnd(prefix []byte) []byte {
	if len(prefix) == 0 {
		return nil
	}
	end := make([]byte, len(prefix))
	copy(end, prefix)
	for i := len(end) - 1; i >= 0; i-- {
		if end[i] < 0xFF {
			end[i]++
			return end[:i+1]
		}
	}
	return nil
}
