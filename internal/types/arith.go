package types

import (
	"errors"
	"fmt"
	"math"
	"math/bits"
	"strconv"
	"strings"
)

// Arithmetic errors, worded like PostgreSQL's.
var (
	ErrIntegerOutOfRange   = errors.New("integer out of range")
	ErrTimestampOutOfRange = errors.New("timestamp out of range")
	ErrDivisionByZero      = errors.New("division by zero")
	ErrModuloByZero        = errors.New("modulo by zero")
)

// ArithOp identifies a binary arithmetic operator.
type ArithOp byte

const (
	OpAdd ArithOp = '+'
	OpSub ArithOp = '-'
	OpMul ArithOp = '*'
	OpDiv ArithOp = '/'
	OpMod ArithOp = '%'
)

// ToNumeric returns v as INTEGER or FLOAT. TEXT is parsed; other types are not numbers.
func ToNumeric(v Value) (Value, error) {
	switch v.Type {
	case TypeInt, TypeFloat, TypeNull:
		return v, nil
	case TypeText:
		s := strings.TrimSpace(v.Str)
		if i, err := strconv.ParseInt(s, 10, 64); err == nil {
			return IntValue(i), nil
		}
		if f, err := strconv.ParseFloat(s, 64); err == nil {
			return FloatValue(f), nil
		}
		return NullValue(), fmt.Errorf("invalid number %q", v.Str)
	default:
		return NullValue(), fmt.Errorf("cannot use %s as a number", v.Type)
	}
}

// AddInt returns a+b, or ErrIntegerOutOfRange if it does not fit in 64 bits.
func AddInt(a, b int64) (int64, error) {
	c := a + b
	if (c > a) != (b > 0) && b != 0 {
		return 0, ErrIntegerOutOfRange
	}
	return c, nil
}

// NegInt returns -a, or ErrIntegerOutOfRange for the smallest integer.
func NegInt(a int64) (int64, error) {
	if a == math.MinInt64 {
		return 0, ErrIntegerOutOfRange
	}
	return -a, nil
}

func mulInt(a, b int64) (int64, error) {
	abs := func(x int64) uint64 {
		if x < 0 {
			return -uint64(x)
		}
		return uint64(x)
	}
	hi, lo := bits.Mul64(abs(a), abs(b))
	limit := uint64(math.MaxInt64)
	if (a < 0) != (b < 0) {
		limit++
	}
	if hi != 0 || lo > limit {
		return 0, ErrIntegerOutOfRange
	}
	return a * b, nil
}

// Arith evaluates a op b with 64-bit overflow checking. NULL operands yield NULL.
func Arith(op ArithOp, a, b Value) (Value, error) {
	a, err := ToNumeric(a)
	if err != nil {
		return NullValue(), err
	}
	b, err = ToNumeric(b)
	if err != nil {
		return NullValue(), err
	}
	if a.IsNull() || b.IsNull() {
		return NullValue(), nil
	}

	if a.Type == TypeInt && b.Type == TypeInt {
		var r int64
		switch op {
		case OpAdd:
			r, err = AddInt(a.Int, b.Int)
		case OpSub:
			r = a.Int - b.Int
			if (r < a.Int) != (b.Int > 0) && b.Int != 0 {
				err = ErrIntegerOutOfRange
			}
		case OpMul:
			r, err = mulInt(a.Int, b.Int)
		case OpDiv:
			if b.Int == 0 {
				return NullValue(), ErrDivisionByZero
			}
			if b.Int == -1 {
				r, err = NegInt(a.Int)
			} else {
				r = a.Int / b.Int
			}
		case OpMod:
			if b.Int == 0 {
				return NullValue(), ErrModuloByZero
			}
			r = a.Int % b.Int
		}
		if err != nil {
			return NullValue(), err
		}
		return IntValue(r), nil
	}

	x, y := a.AsFloat(), b.AsFloat()
	switch op {
	case OpAdd:
		return FloatValue(x + y), nil
	case OpSub:
		return FloatValue(x - y), nil
	case OpMul:
		return FloatValue(x * y), nil
	case OpDiv:
		if y == 0 {
			return NullValue(), ErrDivisionByZero
		}
		return FloatValue(x / y), nil
	default:
		if y == 0 {
			return NullValue(), ErrModuloByZero
		}
		return FloatValue(math.Mod(x, y)), nil
	}
}

// floatToInt truncates f toward zero, rejecting NaN and values outside the int64 range.
func floatToInt(f float64) (Value, error) {
	if !(f >= math.MinInt64 && f < math.MaxInt64) {
		return NullValue(), ErrIntegerOutOfRange
	}
	return IntValue(int64(f)), nil
}
