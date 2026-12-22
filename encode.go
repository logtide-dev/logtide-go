package logtide

import (
	"maps"
	"slices"
	"unicode/utf8"

	"github.com/logtide-dev/logtide-sdk-go/internal/jsonsafe"
)

// maxEntryBytes is the size over which an entry has its metadata trimmed.
const maxEntryBytes = 100 << 10

// encodeEntry serialises one entry on its own, so that a value that cannot be
// serialised costs nothing but itself.
func encodeEntry(entry *LogEntry) ([]byte, error) {
	e := *entry
	// before measuring: an error is as long as its message
	e.Metadata = readableMetadata(e.Metadata)
	data, err := jsonsafe.Marshal(e)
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
		data, err = jsonsafe.Marshal(e)
	}
	if err == nil && len(data) > maxEntryBytes {
		data, err = jsonsafe.Marshal(trimEntry(e, len(data)))
	}
	return data, err
}

func cleanMap(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	out, _ := jsonsafe.Clean(m).(map[string]any)
	return out
}

// trimEntry cuts the largest metadata values of e, then breadcrumbs, the
// outermost stack frames and the message, until about size-maxEntryBytes are
// gone.
func trimEntry(e LogEntry, size int) LogEntry {
	const marker = "[truncated]"
	excess := size - maxEntryBytes + 64
	e.Metadata = maps.Clone(e.Metadata)
	if e.Metadata == nil {
		e.Metadata = map[string]any{}
	}
	sizes := map[string]int{}
	for key, value := range e.Metadata {
		data, _ := jsonsafe.Marshal(value)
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
		data, _ := jsonsafe.Marshal(e.Breadcrumbs)
		e.Breadcrumbs, excess = nil, excess-len(data)
	}
	// the innermost frames say where it happened, and go last
	for keep := maxFrames / 2; excess > 0 && len(e.Errors) > 0 && keep >= 10; keep /= 2 {
		before, _ := jsonsafe.Marshal(e.Errors)
		e.Errors = innermost(e.Errors, keep)
		after, _ := jsonsafe.Marshal(e.Errors)
		excess -= len(before) - len(after)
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

// innermost returns a copy of the chain with at most n frames for each error,
// the innermost ones.
func innermost(chain []Exception, n int) []Exception {
	out := slices.Clone(chain)
	for i, ex := range out {
		if ex.Stacktrace != nil && len(ex.Stacktrace.Frames) > n {
			out[i].Stacktrace = &Stacktrace{Frames: ex.Stacktrace.Frames[len(ex.Stacktrace.Frames)-n:]}
		}
	}
	return out
}
