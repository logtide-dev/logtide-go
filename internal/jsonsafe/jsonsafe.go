// Package jsonsafe serialises values that come from anywhere: what cannot be
// written as JSON costs only itself.
package jsonsafe

import (
	"encoding/json"
	"fmt"
	"reflect"
)

// Marshal is json.Marshal with the panics of custom marshallers as errors.
func Marshal(v any) (data []byte, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("logtide: serialise: %v", r)
		}
	}()
	return json.Marshal(v)
}

// Clean replaces what cannot be serialised, however deep in maps and slices.
func Clean(v any) any { return CleanWith(v, nil) }

// CleanWith is Clean after replace has had its say on every value.
func CleanWith(v any, replace func(any) (any, bool)) any {
	return clean(v, replace, map[uintptr]bool{}, 0)
}

func clean(v any, replace func(any) (any, bool), open map[uintptr]bool, depth int) any {
	if replace != nil {
		if out, ok := replace(v); ok {
			return out
		}
	}
	switch v.(type) {
	case map[string]any, []any:
		at := reflect.ValueOf(v).Pointer()
		if open[at] {
			return "[circular]"
		}
		if depth > 20 {
			return "[unreadable]"
		}
		open[at] = true
		defer delete(open, at)
	default:
		if _, err := Marshal(v); err != nil {
			return "[unreadable]"
		}
		return v
	}
	if m, ok := v.(map[string]any); ok {
		out := make(map[string]any, len(m))
		for key, value := range m {
			out[key] = clean(value, replace, open, depth+1)
		}
		return out
	}
	list := v.([]any)
	out := make([]any, len(list))
	for i, value := range list {
		out[i] = clean(value, replace, open, depth+1)
	}
	return out
}
