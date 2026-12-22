package planner

import (
	"fmt"
	"reflect"
	"sort"
	"strings"

	"sandb/internal/catalog"
)

// exprKey returns a string that is equal for two expressions only if they are structurally
// identical, including the plans of any subqueries. Unlike String, which is for display and
// abbreviates, it is safe for matching GROUP BY expressions and sharing aggregates.
func exprKey(e BoundExpr) string {
	var sb strings.Builder
	writeKey(&sb, reflect.ValueOf(e))
	return sb.String()
}

func writeKey(sb *strings.Builder, v reflect.Value) {
	switch v.Kind() {
	case reflect.Invalid:
		sb.WriteString("nil")
	case reflect.Interface:
		writeKey(sb, v.Elem())
	case reflect.Pointer:
		if v.IsNil() {
			sb.WriteString("nil")
			return
		}
		switch v.Type() {
		case reflect.TypeFor[*catalog.TableDef](), reflect.TypeFor[*catalog.IndexDef](), reflect.TypeFor[*catalog.FunctionDef]():
			fmt.Fprintf(sb, "%x", v.Pointer())
		default:
			writeKey(sb, v.Elem())
		}
	case reflect.Struct:
		t := v.Type()
		isColRef := t == reflect.TypeFor[BoundColRef]()
		sb.WriteString(t.Name())
		sb.WriteByte('{')
		for i := range v.NumField() {
			// SubID is unique per binding, and a column is identified by its slot.
			if name := t.Field(i).Name; name == "SubID" || (isColRef && name == "Name") {
				continue
			}
			writeKey(sb, v.Field(i))
			sb.WriteByte(',')
		}
		sb.WriteByte('}')
	case reflect.Slice, reflect.Array:
		sb.WriteByte('[')
		for i := range v.Len() {
			writeKey(sb, v.Index(i))
			sb.WriteByte(',')
		}
		sb.WriteByte(']')
	case reflect.Map:
		entries := make([]string, 0, v.Len())
		for it := v.MapRange(); it.Next(); {
			var entry strings.Builder
			writeKey(&entry, it.Key())
			entry.WriteByte(':')
			writeKey(&entry, it.Value())
			entries = append(entries, entry.String())
		}
		sort.Strings(entries)
		fmt.Fprintf(sb, "map%q", entries)
	case reflect.String:
		fmt.Fprintf(sb, "%q", v.String())
	default:
		fmt.Fprint(sb, v)
	}
}
