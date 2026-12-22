package logtide

import (
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"unicode/utf8"
)

// maxEntryBytes is the size over which an entry has its metadata trimmed.
const maxEntryBytes = 100 << 10

// marshalSafe is json.Marshal with the panics of custom marshallers as errors.
func marshalSafe(v any) (data []byte, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("logtide: serialise: %v", r)
		}
	}()
	return json.Marshal(v)
}

// encodeEntry serialises one entry on its own, so that a value that cannot be
// serialised costs nothing but itself.
func encodeEntry(entry *LogEntry) ([]byte, error) {
	e := *entry
	data, err := marshalSafe(e)
	if err != nil {
		e.Metadata = cleanMap(e.Metadata)
		e.Breadcrumbs = slices.Clone(e.Breadcrumbs)
		for i, b := range e.Breadcrumbs {
			if b != nil {
				crumb := *b
				crumb.Data = cleanMap(b.Data)
				e.Breadcrumbs[i] = &crumb
			}
		}
		data, err = marshalSafe(e)
	}
	if err == nil && len(data) > maxEntryBytes {
		data, err = marshalSafe(trimEntry(e, len(data)))
	}
	return data, err
}

func cleanMap(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	out, _ := clean(m, map[uintptr]bool{}, 0).(map[string]any)
	return out
}

// clean replaces what cannot be serialised, however deep in maps and slices.
func clean(v any, open map[uintptr]bool, depth int) any {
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
		if _, err := marshalSafe(v); err != nil {
			return "[unreadable]"
		}
		return v
	}
	if m, ok := v.(map[string]any); ok {
		out := make(map[string]any, len(m))
		for key, value := range m {
			out[key] = clean(value, open, depth+1)
		}
		return out
	}
	list := v.([]any)
	out := make([]any, len(list))
	for i, value := range list {
		out[i] = clean(value, open, depth+1)
	}
	return out
}

// trimEntry cuts the largest metadata values of e, then breadcrumbs and the
// message, until about size-maxEntryBytes are gone.
func trimEntry(e LogEntry, size int) LogEntry {
	const marker = "[truncated]"
	excess := size - maxEntryBytes + 64
	e.Metadata = maps.Clone(e.Metadata)
	if e.Metadata == nil {
		e.Metadata = map[string]any{}
	}
	sizes := map[string]int{}
	for key, value := range e.Metadata {
		data, _ := marshalSafe(value)
		sizes[key] = len(data)
	}
	keys := slices.SortedFunc(maps.Keys(sizes), func(a, b string) int { return sizes[b] - sizes[a] })
	for _, key := range keys {
		if excess <= 0 || sizes[key] <= len(marker)+2 {
			break
		}
		e.Metadata[key] = marker
		excess -= sizes[key] - len(marker) - 2
	}
	if excess > 0 && len(e.Breadcrumbs) > 0 {
		data, _ := marshalSafe(e.Breadcrumbs)
		e.Breadcrumbs, excess = nil, excess-len(data)
	}
	if excess > 0 && len(e.Message) > 1<<10 {
		cut := max(1<<10, len(e.Message)-excess)
		for cut > 0 && !utf8.RuneStart(e.Message[cut]) {
			cut--
		}
		e.Message = e.Message[:cut] + marker
	}
	e.Metadata["_truncated"] = true
	return e
}
