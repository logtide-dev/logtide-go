package logtideai

// Helpers to read decoded JSON without caring whether a field is there.

import (
	"encoding/json"
	"slices"
	"strings"
)

func object(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func str(m map[string]any, key string) string {
	s, _ := m[key].(string)
	return s
}

// objects returns the objects of a list, skipping anything else.
func objects(v any) []map[string]any {
	list, _ := v.([]any)
	out := make([]map[string]any, 0, len(list))
	for _, item := range list {
		if m := object(item); m != nil {
			out = append(out, m)
		}
	}
	return out
}

// count returns a token count, nil when the provider did not send one.
func count(m map[string]any, key string) *int64 {
	n, ok := m[key].(json.Number)
	if !ok {
		return nil
	}
	i, err := n.Int64()
	if err != nil {
		return nil
	}
	return &i
}

func index(m map[string]any, key string) int {
	if n := count(m, key); n != nil {
		return int(*n)
	}
	return 0
}

// maxBlock bounds what is kept of one streamed block, well over what is exported.
const maxBlock = 32 << 10

func grow(b *strings.Builder, s string) {
	if b.Len() < maxBlock {
		b.WriteString(s)
	}
}

// ordered returns the values of a map in the order of its keys.
func ordered[V any](m map[int]V) []V {
	keys := make([]int, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	out := make([]V, len(keys))
	for i, k := range keys {
		out[i] = m[k]
	}
	return out
}

func textParts(v any) []Part {
	if s, ok := v.(string); ok && s != "" {
		return []Part{{Type: "text", Content: s}}
	}
	return nil
}

// arguments arrive as JSON text from some providers; they are stored as JSON.
func arguments(v any) any {
	if s, ok := v.(string); ok {
		if decoded, ok := decodeJSON([]byte(s)); ok {
			return decoded
		}
	}
	return v
}

// blobPart is a file sent inline: its type and size, never its bytes.
func blobPart(modality, mimeType, data string) Part {
	return Part{Type: "blob", Modality: modality, MIMEType: mimeType, Size: base64Size(data)}
}

// urlPart turns a data URL into a blob; of any other URL only the kind stays.
func urlPart(modality, url string) Part {
	rest, ok := strings.CutPrefix(url, "data:")
	if !ok {
		return Part{Type: "uri", Modality: modality}
	}
	header, data, _ := strings.Cut(rest, ",")
	mimeType, _, _ := strings.Cut(header, ";")
	p := blobPart(modality, mimeType, data)
	if !strings.HasSuffix(header, ";base64") {
		p.Size = len(data)
	}
	return p
}
