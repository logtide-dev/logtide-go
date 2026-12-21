package logtideai

// Message content in the OpenTelemetry GenAI JSON shape, with files replaced by
// their type and size, links removed and each attribute kept under a length
// limit. Nothing here runs unless content capture is on.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"
)

// Message is one message of a conversation.
type Message struct {
	Role         string `json:"role"`
	Parts        []Part `json:"parts"`
	FinishReason string `json:"finish_reason,omitempty"`
}

// Part is one piece of a message. Type is "text", "reasoning", "tool_call",
// "tool_call_response", "blob", "uri" or "file"; fill the fields that apply.
type Part struct {
	Type      string `json:"type"`
	Content   string `json:"content,omitempty"`
	ID        string `json:"id,omitempty"`
	Name      string `json:"name,omitempty"`
	Arguments any    `json:"arguments,omitempty"`
	Response  any    `json:"response,omitempty"`
	Modality  string `json:"modality,omitempty"`
	MIMEType  string `json:"mime_type,omitempty"`
	Size      int    `json:"size,omitempty"`
}

// maxContent is the longest content attribute, in characters.
const maxContent = 10240

var (
	dataURL = regexp.MustCompile(`data:([\w.+-]+/[\w.+-]+)?(?:;[\w.+-]+=[^;,\s"']*)*(;base64)?,([A-Za-z0-9+/=_%.-]*)`)
	link    = regexp.MustCompile(`(?i)\b(?:https?|wss?|ftp|file|s3|gs)://[^\s"'<>\\]+`)
	base64s = regexp.MustCompile(`^[A-Za-z0-9+/_\r\n-]+={0,2}$`)
)

// longBinary is the length over which an unbroken base64 run is taken for a file.
const longBinary = 512

func base64Size(data string) int {
	return len(strings.TrimRight(data, "=")) * 3 / 4
}

// scrubText removes files and links from a string. Text holding JSON (tool
// results often do) is scrubbed value by value.
func scrubText(s string) string {
	if t := strings.TrimSpace(s); len(t) > 1 && (t[0] == '{' || t[0] == '[') {
		if v, ok := decodeJSON([]byte(t)); ok {
			before := encodeJSON(v)
			if after := encodeJSON(scrub(v)); after != before {
				return after
			}
			return s
		}
	}
	if len(s) >= longBinary && base64s.MatchString(s) {
		return fmt.Sprintf("[binary data, %d bytes]", base64Size(s))
	}
	if strings.Contains(s, "data:") {
		s = dataURL.ReplaceAllStringFunc(s, func(m string) string {
			g := dataURL.FindStringSubmatch(m)
			size := len(g[3])
			if g[2] != "" {
				size = base64Size(g[3])
			}
			return fmt.Sprintf("[file %s, %d bytes]", g[1], size)
		})
	}
	if strings.Contains(s, "://") {
		s = link.ReplaceAllString(s, "[url removed]")
	}
	return s
}

// linkKeys name fields that hold a link or a file, whatever the object is.
var linkKeys = map[string]bool{
	"url": true, "uri": true, "href": true, "image_url": true, "file_url": true, "audio_url": true, "video_url": true,
}

// scrub walks a decoded JSON value and drops files and links at any depth.
func scrub(v any) any {
	switch v := v.(type) {
	case string:
		return scrubText(v)
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = scrub(item)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(v))
		_, typed := v["media_type"]
		if !typed {
			_, typed = v["mime_type"]
		}
		binary := typed || v["type"] == "base64" || v["format"] != nil
		for key, item := range v {
			s, isString := item.(string)
			switch {
			case isString && linkKeys[key] && !strings.HasPrefix(s, "data:"):
				continue
			case isString && (key == "file_data" || key == "b64_json" || key == "data" && binary):
				if strings.HasPrefix(s, "data:") {
					out[key] = scrubText(s)
				} else {
					out["size"] = base64Size(s)
				}
			default:
				out[key] = scrub(item)
			}
		}
		return out
	default:
		return v
	}
}

func decodeJSON(data []byte) (any, bool) {
	var v any
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	if d.Decode(&v) != nil || d.More() {
		return nil, false
	}
	return v, true
}

func encodeJSON(v any) string {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	if e.Encode(v) != nil {
		return ""
	}
	return strings.TrimSuffix(b.String(), "\n")
}

// generic turns typed values into plain JSON ones and scrubs them.
func generic(v any) (any, bool) {
	data, err := json.Marshal(v)
	if err != nil {
		return nil, false
	}
	out, ok := decodeJSON(data)
	if !ok {
		return nil, false
	}
	return scrub(out), true
}

func length(s string) int { return utf8.RuneCountInString(s) }

const cut = "…[truncated]"

// clamp shortens every string of a decoded JSON value to max characters.
func clamp(v any, max int) any {
	switch v := v.(type) {
	case string:
		n := 0
		for i := range v {
			if n == max {
				return v[:i] + cut
			}
			n++
		}
		return v
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = clamp(item, max)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(v))
		for key, item := range v {
			out[key] = clamp(item, max)
		}
		return out
	default:
		return v
	}
}

func clampText(s string) string { return clamp(s, maxContent-length(cut)).(string) }

// shrink shortens strings until the JSON of v fits; the result stays valid.
func shrink(v any, fallback string) string {
	for max := maxContent / 2; max >= 32; max /= 2 {
		if s := encodeJSON(clamp(v, max)); length(s) <= maxContent {
			return s
		}
	}
	return fallback
}

// blobs applies to the parts written by hand: file bytes and links never stay.
func blobs(parts []Part) []Part {
	out := make([]Part, len(parts))
	for i, p := range parts {
		switch p.Type {
		case "blob":
			if p.Content != "" {
				p.Size, p.Content = base64Size(p.Content), ""
			}
		case "uri":
			p.Content = ""
		}
		out[i] = p
	}
	return out
}

func partsJSON(parts []Part) string {
	if len(parts) == 0 {
		return ""
	}
	v, ok := generic(blobs(parts))
	if !ok {
		return ""
	}
	if s := encodeJSON(v); length(s) <= maxContent {
		return s
	}
	return shrink(v, `[{"type":"text","content":"[truncated]"}]`)
}

// messagesJSON encodes messages: the oldest go first, then long strings are
// shortened.
func messagesJSON(messages []Message) string {
	if len(messages) == 0 {
		return ""
	}
	list := make([]any, 0, len(messages))
	total := 1
	var sizes []int
	for _, m := range messages {
		m.Parts = blobs(m.Parts)
		v, ok := generic(m)
		if !ok {
			return ""
		}
		list = append(list, v)
		sizes = append(sizes, length(encodeJSON(v))+1)
		total += sizes[len(sizes)-1]
	}
	if total <= maxContent {
		return encodeJSON(list)
	}
	dropped := 0
	// room for the note that replaces the dropped messages
	for dropped < len(list)-1 && total+128 > maxContent {
		total -= sizes[dropped]
		dropped++
	}
	kept := list[dropped:]
	if dropped > 0 {
		note := map[string]any{"role": "system", "parts": []any{map[string]any{
			"type": "text", "content": fmt.Sprintf("[%d earlier messages omitted]", dropped),
		}}}
		kept = append([]any{note}, kept...)
	}
	if s := encodeJSON(kept); length(s) <= maxContent {
		return s
	}
	return shrink(kept, `[{"role":"system","parts":[{"type":"text","content":"[truncated]"}]}]`)
}

// valueJSON encodes the arguments or the result of a tool.
func valueJSON(value any) string {
	if value == nil {
		return ""
	}
	v, ok := generic(value)
	if !ok {
		return ""
	}
	if s := encodeJSON(v); length(s) <= maxContent {
		return s
	}
	return shrink(v, `"[truncated]"`)
}
