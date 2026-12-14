package types

import (
	"bytes"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

// DataType identifies the logical SQL type of a column or expression value.
type DataType uint8

const (
	TypeNull DataType = iota
	TypeBool
	TypeInt
	TypeFloat
	TypeText
	TypeBlob
	TypeTimestamp
)

func (t DataType) String() string {
	switch t {
	case TypeNull:
		return "NULL"
	case TypeBool:
		return "BOOLEAN"
	case TypeInt:
		return "INTEGER"
	case TypeFloat:
		return "FLOAT"
	case TypeText:
		return "TEXT"
	case TypeBlob:
		return "BLOB"
	case TypeTimestamp:
		return "TIMESTAMP"
	default:
		return "UNKNOWN"
	}
}

// ParseDataType converts a SQL type name into a DataType.
func ParseDataType(name string) (DataType, bool) {
	switch strings.ToUpper(strings.TrimSpace(name)) {
	case "INT", "INTEGER", "BIGINT", "SMALLINT", "TINYINT", "INT4", "INT8", "SERIAL", "BIGSERIAL", "SMALLSERIAL":
		return TypeInt, true
	case "FLOAT", "DOUBLE", "REAL", "DOUBLE PRECISION", "NUMERIC", "DECIMAL", "FLOAT4", "FLOAT8":
		return TypeFloat, true
	case "TEXT", "VARCHAR", "CHAR", "CHARACTER", "CHARACTER VARYING", "STRING", "CLOB":
		return TypeText, true
	case "BOOL", "BOOLEAN":
		return TypeBool, true
	case "BLOB", "BYTEA", "BINARY", "VARBINARY", "BYTES":
		return TypeBlob, true
	case "TIMESTAMP", "DATETIME", "DATE", "TIMESTAMPTZ":
		return TypeTimestamp, true
	default:
		return TypeNull, false
	}
}

// Value is a compact, immutable, 32-byte value type that avoids interface{} boxing.
//
// Layout:
//   - Type: logical type tag
//   - Int:  stores int64, bool (0/1), float64 bits (via math.Float64bits), or timestamp unix nanos
//   - Str:  stores UTF-8 text for TypeText and immutable raw bytes for TypeBlob
type Value struct {
	Type DataType
	Int  int64
	Str  string
}

// Row is a slice of column values.
type Row []Value

var nullVal = Value{Type: TypeNull}

func NullValue() Value {
	return nullVal
}

func BoolValue(b bool) Value {
	if b {
		return Value{Type: TypeBool, Int: 1}
	}
	return Value{Type: TypeBool, Int: 0}
}

func IntValue(v int64) Value {
	return Value{Type: TypeInt, Int: v}
}

func FloatValue(v float64) Value {
	if v == 0 {
		v = 0 // canonicalize -0.0 to +0.0
	}
	return Value{Type: TypeFloat, Int: int64(math.Float64bits(v))}
}

func TextValue(s string) Value {
	return Value{Type: TypeText, Str: s}
}

func BlobValue(b []byte) Value {
	return Value{Type: TypeBlob, Str: string(b)}
}

func TimestampValue(t time.Time) Value {
	return Value{Type: TypeTimestamp, Int: t.UTC().UnixNano()}
}

func TimestampNanosValue(ns int64) Value {
	return Value{Type: TypeTimestamp, Int: ns}
}

func (v Value) IsNull() bool {
	return v.Type == TypeNull
}

func (v Value) AsBool() bool {
	return v.Int != 0
}

func (v Value) AsInt() int64 {
	return v.Int
}

func (v Value) AsFloat() float64 {
	if v.Type == TypeInt {
		return float64(v.Int)
	}
	return math.Float64frombits(uint64(v.Int))
}

func (v Value) AsText() string {
	return v.Str
}

func (v Value) AsBlob() []byte {
	if v.Str == "" {
		return []byte{}
	}
	return []byte(v.Str)
}

func (v Value) AsTime() time.Time {
	return time.Unix(0, v.Int).UTC()
}

// ToInterface converts Value to a Go stdlib / database/sql compatible value.
func (v Value) ToInterface() any {
	switch v.Type {
	case TypeNull:
		return nil
	case TypeBool:
		return v.Int != 0
	case TypeInt:
		return v.Int
	case TypeFloat:
		return math.Float64frombits(uint64(v.Int))
	case TypeText:
		return v.Str
	case TypeBlob:
		return []byte(v.Str)
	case TypeTimestamp:
		return time.Unix(0, v.Int).UTC()
	default:
		return nil
	}
}

// FromInterface converts a Go value into a sandb Value.
func FromInterface(x any) (Value, error) {
	if x == nil {
		return NullValue(), nil
	}
	switch v := x.(type) {
	case Value:
		return v, nil
	case bool:
		return BoolValue(v), nil
	case int:
		return IntValue(int64(v)), nil
	case int8:
		return IntValue(int64(v)), nil
	case int16:
		return IntValue(int64(v)), nil
	case int32:
		return IntValue(int64(v)), nil
	case int64:
		return IntValue(v), nil
	case uint:
		return IntValue(int64(v)), nil
	case uint8:
		return IntValue(int64(v)), nil
	case uint16:
		return IntValue(int64(v)), nil
	case uint32:
		return IntValue(int64(v)), nil
	case uint64:
		return IntValue(int64(v)), nil
	case float32:
		return FloatValue(float64(v)), nil
	case float64:
		return FloatValue(v), nil
	case string:
		return TextValue(v), nil
	case []byte:
		return BlobValue(v), nil
	case time.Time:
		return TimestampValue(v), nil
	default:
		return NullValue(), fmt.Errorf("unsupported Go value type %T", x)
	}
}

// String renders a human-readable string representation of Value.
func (v Value) String() string {
	switch v.Type {
	case TypeNull:
		return "NULL"
	case TypeBool:
		if v.Int != 0 {
			return "true"
		}
		return "false"
	case TypeInt:
		return strconv.FormatInt(v.Int, 10)
	case TypeFloat:
		return strconv.FormatFloat(v.AsFloat(), 'g', -1, 64)
	case TypeText:
		return v.Str
	case TypeBlob:
		return fmt.Sprintf("\\x%x", []byte(v.Str))
	case TypeTimestamp:
		return time.Unix(0, v.Int).UTC().Format(time.RFC3339Nano)
	default:
		return "NULL"
	}
}

// Compare compares two Values with a total ordering (NULL sorts first).
// Returns -1 if a < b, 0 if a == b, +1 if a > b.
func Compare(a, b Value) int {
	if a.Type == TypeNull {
		if b.Type == TypeNull {
			return 0
		}
		return -1
	}
	if b.Type == TypeNull {
		return 1
	}

	if a.Type == b.Type {
		switch a.Type {
		case TypeBool, TypeInt, TypeTimestamp:
			if a.Int < b.Int {
				return -1
			}
			if a.Int > b.Int {
				return 1
			}
			return 0
		case TypeFloat:
			af, bf := a.AsFloat(), b.AsFloat()
			if math.IsNaN(af) {
				if math.IsNaN(bf) {
					return 0
				}
				return 1
			}
			if math.IsNaN(bf) {
				return -1
			}
			if af < bf {
				return -1
			}
			if af > bf {
				return 1
			}
			return 0
		case TypeText, TypeBlob:
			if a.Str < b.Str {
				return -1
			}
			if a.Str > b.Str {
				return 1
			}
			return 0
		}
	}

	// Cross-type numeric promotion (INT <-> FLOAT)
	if (a.Type == TypeInt && b.Type == TypeFloat) || (a.Type == TypeFloat && b.Type == TypeInt) {
		af, bf := a.AsFloat(), b.AsFloat()
		if math.IsNaN(af) {
			if math.IsNaN(bf) {
				return 0
			}
			return 1
		}
		if math.IsNaN(bf) {
			return -1
		}
		if af < bf {
			return -1
		}
		if af > bf {
			return 1
		}
		return 0
	}

	// Cross-type Timestamp <-> Text
	if a.Type == TypeTimestamp && b.Type == TypeText {
		if bt, err := ParseTimestamp(b.Str); err == nil {
			return Compare(a, TimestampValue(bt))
		}
	}
	if a.Type == TypeText && b.Type == TypeTimestamp {
		if at, err := ParseTimestamp(a.Str); err == nil {
			return Compare(TimestampValue(at), b)
		}
	}

	// Cross-type Text <-> Blob
	if (a.Type == TypeText && b.Type == TypeBlob) || (a.Type == TypeBlob && b.Type == TypeText) {
		return bytes.Compare([]byte(a.Str), []byte(b.Str))
	}

	// Fallback deterministic ordering by DataType
	if a.Type < b.Type {
		return -1
	}
	return 1
}

// ParseTimestamp parses common SQL timestamp/date string formats.
func ParseTimestamp(s string) (time.Time, error) {
	s = strings.TrimSpace(s)
	formats := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04:05",
		"2006-01-02T15:04:05",
		"2006-01-02",
	}
	for _, layout := range formats {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("cannot parse timestamp %q", s)
}

// Cast converts v to target DataType according to SQL casting semantics.
func Cast(v Value, target DataType) (Value, error) {
	if v.Type == TypeNull || target == TypeNull {
		return NullValue(), nil
	}
	if v.Type == target {
		return v, nil
	}

	switch target {
	case TypeInt:
		switch v.Type {
		case TypeBool:
			return IntValue(v.Int), nil
		case TypeFloat:
			return IntValue(int64(v.AsFloat())), nil
		case TypeText:
			s := strings.TrimSpace(v.Str)
			if i, err := strconv.ParseInt(s, 10, 64); err == nil {
				return IntValue(i), nil
			}
			if f, err := strconv.ParseFloat(s, 64); err == nil {
				return IntValue(int64(f)), nil
			}
			return NullValue(), fmt.Errorf("cannot cast %q to INTEGER", v.Str)
		case TypeTimestamp:
			return IntValue(v.Int), nil
		}

	case TypeFloat:
		switch v.Type {
		case TypeBool:
			return FloatValue(float64(v.Int)), nil
		case TypeInt:
			return FloatValue(float64(v.Int)), nil
		case TypeText:
			f, err := strconv.ParseFloat(strings.TrimSpace(v.Str), 64)
			if err != nil {
				return NullValue(), fmt.Errorf("cannot cast %q to FLOAT", v.Str)
			}
			return FloatValue(f), nil
		}

	case TypeBool:
		switch v.Type {
		case TypeInt:
			return BoolValue(v.Int != 0), nil
		case TypeFloat:
			return BoolValue(v.AsFloat() != 0), nil
		case TypeText:
			switch strings.ToLower(strings.TrimSpace(v.Str)) {
			case "true", "t", "1", "yes", "on":
				return BoolValue(true), nil
			case "false", "f", "0", "no", "off":
				return BoolValue(false), nil
			default:
				return NullValue(), fmt.Errorf("cannot cast %q to BOOLEAN", v.Str)
			}
		}

	case TypeText:
		switch v.Type {
		case TypeBlob:
			return TextValue(v.Str), nil
		default:
			return TextValue(v.String()), nil
		}

	case TypeBlob:
		switch v.Type {
		case TypeText:
			return Value{Type: TypeBlob, Str: v.Str}, nil
		default:
			return Value{Type: TypeBlob, Str: v.String()}, nil
		}

	case TypeTimestamp:
		switch v.Type {
		case TypeInt:
			return TimestampNanosValue(v.Int), nil
		case TypeText:
			t, err := ParseTimestamp(v.Str)
			if err != nil {
				return NullValue(), err
			}
			return TimestampValue(t), nil
		}
	}

	return NullValue(), fmt.Errorf("cannot cast %s to %s", v.Type, target)
}

// HashValue mixes v into an FNV-1a 64-bit hash state with zero heap allocations.
func HashValue(h uint64, v Value) uint64 {
	const prime64 = 1099511628211
	// Normalize INT and FLOAT with identical integer values so JOIN hash matches!
	if v.Type == TypeInt {
		// Check if it fits cleanly as float64? Actually hash exact int64 as TypeInt;
		// for cross-type join keys the planner inserts a Cast or we hash numeric uniformly.
		// Hashing canonical float64 for both Int and Float ensures int(5) and float(5.0)
		// land in the same hash bucket! For int64 beyond 2^53, float64 loses precision
		// only for bucket hash (equality check still uses exact Compare), which is still valid!
		bits := math.Float64bits(float64(v.Int))
		h ^= uint64(TypeFloat)
		h *= prime64
		for i := 0; i < 8; i++ {
			h ^= uint64(byte(bits >> (i * 8)))
			h *= prime64
		}
		return h
	}
	h ^= uint64(v.Type)
	h *= prime64
	switch v.Type {
	case TypeNull:
		return h
	case TypeBool, TypeTimestamp:
		u := uint64(v.Int)
		for i := 0; i < 8; i++ {
			h ^= uint64(byte(u >> (i * 8)))
			h *= prime64
		}
	case TypeFloat:
		f := v.AsFloat()
		if f == 0 {
			f = 0
		}
		u := math.Float64bits(f)
		for i := 0; i < 8; i++ {
			h ^= uint64(byte(u >> (i * 8)))
			h *= prime64
		}
	case TypeText, TypeBlob:
		for i := 0; i < len(v.Str); i++ {
			h ^= uint64(v.Str[i])
			h *= prime64
		}
	}
	return h
}

const FNVOffset64 uint64 = 14695981039346656037
