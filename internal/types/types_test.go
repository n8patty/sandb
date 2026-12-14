package types

import (
	"bytes"
	"math"
	"strings"
	"testing"
	"time"
)

func TestKeyCodecOrderAndRoundtrip(t *testing.T) {
	// Test ascending ordering of ints
	ints := []int64{math.MinInt64, -1000000, -1, 0, 1, 42, 1000000, math.MaxInt64}
	var prev []byte
	for _, n := range ints {
		v := IntValue(n)
		k := AppendKeyValue(nil, v, false)
		if prev != nil && bytes.Compare(prev, k) >= 0 {
			t.Fatalf("int order broken for %d", n)
		}
		prev = k
		dec, rem, err := DecodeKeyValue(k, false)
		if err != nil || len(rem) != 0 || Compare(dec, v) != 0 {
			t.Fatalf("int roundtrip failed for %d: %v %v", n, dec, err)
		}
	}

	// Test descending ordering of ints
	prev = nil
	for i := len(ints) - 1; i >= 0; i-- {
		v := IntValue(ints[i])
		k := AppendKeyValue(nil, v, true)
		if prev != nil && bytes.Compare(prev, k) >= 0 {
			t.Fatalf("desc int order broken for %d", ints[i])
		}
		prev = k
		dec, rem, err := DecodeKeyValue(k, true)
		if err != nil || len(rem) != 0 || Compare(dec, v) != 0 {
			t.Fatalf("desc int roundtrip failed for %d: %v %v", ints[i], dec, err)
		}
	}

	// Test floats including -Inf, negatives, -0, +0, positives, +Inf
	floats := []float64{math.Inf(-1), -1e100, -3.14, -1e-100, 0.0, 1e-100, 3.14, 1e100, math.Inf(1)}
	prev = nil
	for _, f := range floats {
		v := FloatValue(f)
		k := AppendKeyValue(nil, v, false)
		if prev != nil && bytes.Compare(prev, k) >= 0 {
			t.Fatalf("float order broken for %g", f)
		}
		prev = k
		dec, rem, err := DecodeKeyValue(k, false)
		if err != nil || len(rem) != 0 || Compare(dec, v) != 0 {
			t.Fatalf("float roundtrip failed for %g: %v %v", f, dec, err)
		}
	}

	// Test strings including embedded NULs and 0xFFs
	strs := []string{"", "\x00", "\x00\x00", "a", "a\x00", "a\x00\xff", "aa", "ab", "\xff", "\xff\xff"}
	for _, desc := range []bool{false, true} {
		prev = nil
		for idx := 0; idx < len(strs); idx++ {
			i := idx
			if desc {
				i = len(strs) - 1 - idx
			}
			v := TextValue(strs[i])
			k := AppendKeyValue(nil, v, desc)
			if prev != nil && bytes.Compare(prev, k) >= 0 {
				t.Fatalf("string order (desc=%v) broken at %q", desc, strs[i])
			}
			prev = k
			dec, rem, err := DecodeKeyValue(k, desc)
			if err != nil || len(rem) != 0 || dec.Str != strs[i] {
				t.Fatalf("string roundtrip (desc=%v) failed at %q: got %q err=%v", desc, strs[i], dec.Str, err)
			}
		}
	}

	// Test composite key with mixed ASC/DESC
	now := time.Now().UTC().Truncate(time.Nanosecond)
	vals := []Value{IntValue(10), TextValue("hello\x00world"), FloatValue(-42.5), BoolValue(true), TimestampValue(now), NullValue()}
	descFlags := []bool{false, true, false, true, false, false}
	encoded := EncodeKey(nil, vals, descFlags)
	decoded, rem, err := DecodeKey(encoded, len(vals), descFlags)
	if err != nil || len(rem) != 0 {
		t.Fatalf("composite decode failed: err=%v rem=%d", err, len(rem))
	}
	for i := range vals {
		if Compare(vals[i], decoded[i]) != 0 {
			t.Fatalf("col %d mismatch: want %v got %v", i, vals[i], decoded[i])
		}
	}
}

func TestVersionedKeyOrder(t *testing.T) {
	logical := AppendKeyValue(nil, IntValue(100), false)
	k1 := EncodeVersionedKey(logical, 1)
	k2 := EncodeVersionedKey(logical, 2)
	k100 := EncodeVersionedKey(logical, 100)
	// Newer timestamps must sort FIRST!
	if !(bytes.Compare(k100, k2) < 0 && bytes.Compare(k2, k1) < 0) {
		t.Fatalf("versioned keys not in newest-first order")
	}
	gotLogical, gotTS := SplitVersionedKey(k100)
	if !bytes.Equal(gotLogical, logical) || gotTS != 100 {
		t.Fatalf("split versioned key failed: ts=%d", gotTS)
	}
}

func TestTupleEncodeDecodeAndProjection(t *testing.T) {
	colTypes := []DataType{TypeInt, TypeText, TypeFloat, TypeBool, TypeBlob, TypeTimestamp, TypeText}
	now := time.Now().UTC()
	row := []Value{
		IntValue(-9876543210),
		TextValue("hello world"),
		FloatValue(3.14159265),
		BoolValue(true),
		BlobValue([]byte{0, 1, 2, 255}),
		TimestampValue(now),
		NullValue(),
	}

	raw := EncodeTuple(nil, row)
	got, err := DecodeTuple(raw, colTypes, nil, nil)
	if err != nil {
		t.Fatalf("DecodeTuple failed: %v", err)
	}
	for i := range row {
		if Compare(row[i], got[i]) != 0 {
			t.Fatalf("col %d mismatch: want %v got %v", i, row[i], got[i])
		}
	}

	// Test projected decode
	proj, err := DecodeTupleProjected(raw, colTypes, nil, []int{6, 2, 0}, nil)
	if err != nil {
		t.Fatalf("DecodeTupleProjected failed: %v", err)
	}
	if !proj[0].IsNull() || Compare(proj[1], row[2]) != 0 || Compare(proj[2], row[0]) != 0 {
		t.Fatalf("projected mismatch: %v", proj)
	}

	// Test wide tuple (>64KB payload)
	bigText := strings.Repeat("A", 70000)
	bigRow := []Value{IntValue(1), TextValue(bigText), IntValue(2)}
	bigTypes := []DataType{TypeInt, TypeText, TypeInt}
	bigRaw := EncodeTuple(nil, bigRow)
	bigGot, err := DecodeTuple(bigRaw, bigTypes, nil, nil)
	if err != nil {
		t.Fatalf("wide DecodeTuple failed: %v", err)
	}
	if bigGot[1].Str != bigText || bigGot[2].Int != 2 {
		t.Fatalf("wide tuple mismatch")
	}

	// Test schema evolution (extra column with default)
	evolvedTypes := append(append([]DataType{}, bigTypes...), TypeText)
	defaults := []Value{NullValue(), NullValue(), NullValue(), TextValue("default_val")}
	evolvedGot, err := DecodeTuple(bigRaw, evolvedTypes, defaults, nil)
	if err != nil {
		t.Fatalf("evolved DecodeTuple failed: %v", err)
	}
	if evolvedGot[3].Str != "default_val" {
		t.Fatalf("expected default_val, got %v", evolvedGot[3])
	}
}

func TestTimestamptzKeyTupleAndTimezone(t *testing.T) {
	// Order-preserving key codec across pre-1970 and post-1970 instants (ASC & DESC)
	times := []time.Time{
		time.Date(1969, 7, 20, 20, 17, 40, 0, time.UTC),
		time.Date(1970, 1, 1, 0, 0, 0, 0, time.UTC),
		time.Date(2026, 1, 15, 18, 0, 0, 0, time.UTC),
		time.Date(2026, 7, 15, 17, 0, 0, 500, time.UTC),
	}
	var prev []byte
	for _, tm := range times {
		v := TimestamptzValue(tm, "")
		k := AppendKeyValue(nil, v, false)
		if prev != nil && bytes.Compare(prev, k) >= 0 {
			t.Fatalf("timestamptz ASC key order broken at %v", tm)
		}
		prev = k
		dec, rem, err := DecodeKeyValue(k, false)
		if err != nil || len(rem) != 0 || dec.Type != TypeTimestamptz || dec.Int != v.Int {
			t.Fatalf("timestamptz ASC roundtrip failed: dec=%v err=%v", dec, err)
		}
	}
	prev = nil
	for i := len(times) - 1; i >= 0; i-- {
		v := TimestamptzValue(times[i], "")
		k := AppendKeyValue(nil, v, true)
		if prev != nil && bytes.Compare(prev, k) >= 0 {
			t.Fatalf("timestamptz DESC key order broken at %v", times[i])
		}
		prev = k
		dec, rem, err := DecodeKeyValue(k, true)
		if err != nil || len(rem) != 0 || dec.Type != TypeTimestamptz || dec.Int != v.Int {
			t.Fatalf("timestamptz DESC roundtrip failed: dec=%v err=%v", dec, err)
		}
	}

	// Tuple encode/decode roundtrip
	row := []Value{IntValue(1), TimestamptzValue(times[3], "America/Chicago")}
	raw := EncodeTuple(nil, row)
	got, err := DecodeTuple(raw, []DataType{TypeInt, TypeTimestamptz}, nil, nil)
	if err != nil || got[1].Type != TypeTimestamptz || got[1].Int != row[1].Int {
		t.Fatalf("timestamptz tuple roundtrip failed: got=%v err=%v", got, err)
	}

	// Cross-type HashValue and Compare consistency between TIMESTAMP and TIMESTAMPTZ
	ts := TimestampValue(times[2])
	tz := TimestamptzValue(times[2], "America/Chicago")
	if Compare(ts, tz) != 0 {
		t.Fatalf("expected TIMESTAMP and TIMESTAMPTZ with same UTC nanos to compare equal")
	}
	if HashValue(FNVOffset64, ts) != HashValue(FNVOffset64, tz) {
		t.Fatalf("expected TIMESTAMP and TIMESTAMPTZ with same UTC nanos to hash identically")
	}

	// Timezone loading & DST semantics
	chi, err := LoadTimezone("America/Chicago")
	if err != nil {
		t.Fatalf("LoadTimezone America/Chicago: %v", err)
	}
	if _, err := LoadTimezone("Not/A_Real_Zone"); err == nil {
		t.Fatalf("expected error for invalid timezone")
	}
	t1, err := ParseTimestampInZone("2026-01-15 12:00:00", chi) // winter CST (-06:00) -> 18:00 UTC
	if err != nil || !t1.Equal(time.Date(2026, 1, 15, 18, 0, 0, 0, time.UTC)) {
		t.Fatalf("winter CST parse mismatch: t1=%v err=%v", t1, err)
	}
	t2, err := ParseTimestampInZone("2026-07-15 12:00:00", chi) // summer CDT (-05:00) -> 17:00 UTC
	if err != nil || !t2.Equal(time.Date(2026, 7, 15, 17, 0, 0, 0, time.UTC)) {
		t.Fatalf("summer CDT parse mismatch: t2=%v err=%v", t2, err)
	}

	// AT TIME ZONE both directions
	wall, err := ApplyAtTimeZone(TimestamptzValue(t2, ""), "America/Chicago", time.UTC)
	if err != nil || wall.Type != TypeTimestamp || wall.AsTime().Hour() != 12 {
		t.Fatalf("TIMESTAMPTZ AT TIME ZONE failed: %v %v", wall, err)
	}
	back, err := ApplyAtTimeZone(wall, "America/Chicago", time.UTC)
	if err != nil || back.Type != TypeTimestamptz || back.Int != t2.UnixNano() {
		t.Fatalf("TIMESTAMP AT TIME ZONE failed: %v %v", back, err)
	}
}
