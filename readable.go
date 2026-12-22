package logtide

// JSON has no errors, no NaN and, for the server, no integers beyond 2^53: the
// values of metadata that would be lost or changed are rewritten.

import (
	"encoding"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"reflect"
)

const (
	// maxSafeInteger is the largest integer a float holds exactly.
	maxSafeInteger = 1 << 53
	maxCauses      = 10
	maxDepth       = 100
)

func readableMetadata(md map[string]any) map[string]any {
	if ex, ok := md["exception"].(error); ok {
		// the shape the server groups errors by
		clone := make(map[string]any, len(md))
		for k, v := range md {
			clone[k] = v
		}
		var chain []Exception
		for ; ex != nil && len(chain) < maxCauses; ex = errors.Unwrap(ex) {
			chain = append(chain, Exception{Type: fmt.Sprintf("%T", ex), Value: errorText(ex)})
		}
		clone["exception"] = toStructuredException(chain)
		md = clone
	}
	out, _ := readable(md, map[uintptr]bool{}, 0)
	m, _ := out.(map[string]any)
	return m
}

func readableCrumbs(crumbs []*Breadcrumb) []*Breadcrumb {
	out := make([]*Breadcrumb, len(crumbs))
	for i, b := range crumbs {
		out[i] = b
		if b == nil {
			continue
		}
		if data, changed := readable(b.Data, map[uintptr]bool{}, 0); changed {
			copied := *b
			copied.Data, _ = data.(map[string]any)
			out[i] = &copied
		}
	}
	return out
}

func errorText(err error) (text string) {
	defer func() {
		// a nil pointer behind the interface, for one
		if recover() != nil {
			text = "[unreadable]"
		}
	}()
	return err.Error()
}

func errorValue(err error, depth int) map[string]any {
	out := map[string]any{"type": fmt.Sprintf("%T", err), "message": errorText(err)}
	var cause error
	func() {
		defer func() { _ = recover() }()
		cause = errors.Unwrap(err)
	}()
	if cause != nil && depth+1 < maxCauses {
		out["cause"] = errorValue(cause, depth+1)
	}
	return out
}

func number(f float64, v any) (any, bool) {
	switch {
	case math.IsNaN(f):
		return "NaN", true
	case math.IsInf(f, 1):
		return "Infinity", true
	case math.IsInf(f, -1):
		return "-Infinity", true
	}
	return v, false
}

// readable returns v, or a rewritten copy and true. Maps and slices are walked;
// structs and types that marshal themselves are left alone.
func readable(v any, open map[uintptr]bool, depth int) (any, bool) {
	switch x := v.(type) {
	case nil, string, bool, []byte:
		return v, false
	case *big.Int:
		if x != nil && x.CmpAbs(big.NewInt(maxSafeInteger)) > 0 {
			return x.String(), true
		}
		return v, false
	case json.Marshaler, encoding.TextMarshaler:
		return v, false
	case error:
		if r := reflect.ValueOf(v); r.Kind() == reflect.Pointer && r.IsNil() {
			return nil, true
		}
		return errorValue(x, 0), true
	}

	r := reflect.ValueOf(v)
	switch r.Kind() {
	case reflect.Int, reflect.Int64:
		if n := r.Int(); n > maxSafeInteger || n < -maxSafeInteger {
			return fmt.Sprint(n), true
		}
	case reflect.Uint, reflect.Uint64, reflect.Uintptr:
		if n := r.Uint(); n > maxSafeInteger {
			return fmt.Sprint(n), true
		}
	case reflect.Float32, reflect.Float64:
		return number(r.Float(), v)
	case reflect.Map, reflect.Slice, reflect.Array:
		if r.Kind() == reflect.Map && r.Type().Key().Kind() != reflect.String || r.Type().Elem().Kind() == reflect.Uint8 {
			return v, false
		}
		if r.Kind() != reflect.Array {
			if r.IsNil() {
				return v, false
			}
			at := r.Pointer()
			if open[at] {
				return "[circular]", true
			}
			open[at] = true
			defer delete(open, at)
		}
		if depth >= maxDepth {
			return "[unreadable]", true
		}
		if r.Kind() == reflect.Map {
			return readableMap(v, r, open, depth)
		}
		return readableList(v, r, open, depth)
	}
	return v, false
}

func readableMap(v any, r reflect.Value, open map[uintptr]bool, depth int) (any, bool) {
	out := make(map[string]any, r.Len())
	changed := false
	for it := r.MapRange(); it.Next(); {
		item, rewritten := readable(it.Value().Interface(), open, depth+1)
		out[it.Key().String()] = item
		changed = changed || rewritten
	}
	if !changed {
		return v, false
	}
	return out, true
}

func readableList(v any, r reflect.Value, open map[uintptr]bool, depth int) (any, bool) {
	out := make([]any, r.Len())
	changed := false
	for i := range out {
		item, rewritten := readable(r.Index(i).Interface(), open, depth+1)
		out[i] = item
		changed = changed || rewritten
	}
	if !changed {
		return v, false
	}
	return out, true
}
