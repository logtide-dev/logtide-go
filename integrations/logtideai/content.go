package logtideai

// Message content in the OpenTelemetry GenAI JSON shape, with files replaced by
// their type and size, the links of files and images removed and each attribute
// kept under a length limit. Nothing here runs unless content capture is on.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/logtide-dev/logtide-sdk-go/internal/jsonsafe"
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
	dataURL = regexp.MustCompile(`data:([\w.+-]+/[\w.+-]+)?(?:;[\w.+-]+=[^;,\s"']*)*;base64,([A-Za-z0-9+/=_-]+)`)
	base64s = regexp.MustCompile(`^[A-Za-z0-9+/_\r\n-]+={0,2}$`)
)

// longBinary is the length over which an unbroken base64 run is taken for a file.
const longBinary = 512

func base64Size(data string) int {
	return len(strings.TrimRight(data, "=")) * 3 / 4
}

// scrubText removes file bytes from a string. Links written in text stay.
func scrubText(s string) string {
	if len(s) >= longBinary && base64s.MatchString(s) {
		return fmt.Sprintf("[binary data, %d bytes]", base64Size(s))
	}
	if !strings.Contains(s, ";base64,") {
		return s
	}
	return dataURL.ReplaceAllStringFunc(s, func(m string) string {
		g := dataURL.FindStringSubmatch(m)
		return fmt.Sprintf("[file %s, %d bytes]", g[1], base64Size(g[2]))
	})
}

// scrubData scrubs the arguments or the result of a tool, which are often JSON
// in a string: files and links in there are found too.
func scrubData(s string) string {
	if t := strings.TrimSpace(s); len(t) > 1 && (t[0] == '{' || t[0] == '[') {
		if v, ok := decodeJSON([]byte(t)); ok {
			before := encodeJSON(v)
			if after := encodeJSON(scrub(v, false, true)); after != before {
				return after
			}
			return s
		}
	}
	return scrubText(s)
}

var (
	// fileTypes are the types of the parts that hold a file, an image or a link.
	fileTypes = map[string]bool{
		"image": true, "image_url": true, "input_image": true, "document": true, "file": true, "input_file": true,
		"audio": true, "input_audio": true, "video": true, "blob": true, "uri": true, "url": true,
		"link": true, "resource": true, "resource_link": true,
	}
	// fileLinkKeys name the link of a file wherever they are.
	fileLinkKeys = map[string]bool{"image_url": true, "file_url": true, "audio_url": true, "video_url": true}
	// linkKeys name a link only inside a file or link part.
	linkKeys = map[string]bool{"url": true, "uri": true, "href": true}
)

// scrub walks a decoded JSON value and, at any depth, replaces files by their
// size and drops the links of file, image and link parts. inFile says that v is
// inside such a part, inData that it belongs to the arguments or the result of a
// tool.
func scrub(v any, inFile, inData bool) any {
	switch v := v.(type) {
	case string:
		if inData {
			return scrubData(v)
		}
		return scrubText(v)
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = scrub(item, inFile, inData)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(v))
		typed := v["media_type"] != nil || v["mime_type"] != nil || v["mimeType"] != nil
		kind := str(v, "type")
		if kind == "resource" {
			// built here: a part of this type must not be reduced twice
			part := embedded(v)
			out := map[string]any{"type": part.Type}
			if part.MIMEType != "" {
				out["mime_type"] = part.MIMEType
			}
			if part.Size > 0 {
				out["size"] = part.Size
			}
			return out
		}
		binary := typed || kind == "base64" || kind == "input_audio"
		inFile = inFile || typed || fileTypes[kind]
		for key, item := range v {
			s, isString := item.(string)
			switch {
			case isString && (fileLinkKeys[key] || inFile && linkKeys[key]) && !strings.HasPrefix(s, "data:"):
				continue
			case isString && (key == "file_data" || key == "b64_json" || binary && (key == "data" || key == "blob")):
				if strings.HasPrefix(s, "data:") {
					out[key] = scrubText(s)
				} else {
					out["size"] = base64Size(s)
				}
			case key == "input_audio" && object(item) != nil:
				audio := maps.Clone(object(item))
				audio["type"] = "input_audio"
				clean := object(scrub(audio, true, inData))
				delete(clean, "type")
				out[key] = clean
			case isString && kind == "text":
				// a block of text is ordinary text, in a tool result too
				out[key] = scrubText(s)
			default:
				out[key] = scrub(item, inFile, inData || key == "arguments" || key == "response")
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

// usable replaces what in a caller's value cannot be serialised, so that it
// costs only itself, and turns bytes into their size: they are a file.
func usable(v any) any {
	if v == nil {
		return nil
	}
	return jsonsafe.CleanWith(v, func(v any) (any, bool) {
		if b, ok := v.([]byte); ok {
			return map[string]any{"type": "blob", "size": len(b)}, true
		}
		return nil, false
	})
}

// embedded reduces an embedded resource of an MCP tool result to its type and
// size: its address and its contents are a file.
func embedded(block map[string]any) Part {
	p := Part{Type: "resource", MIMEType: str(block, "mime_type")}
	if n, ok := block["size"].(json.Number); ok {
		size, _ := n.Int64()
		p.Size = int(size)
	}
	for _, holder := range []map[string]any{block, object(block["resource"])} {
		if mime := str(holder, "mimeType") + str(holder, "mime_type"); mime != "" {
			p.MIMEType = mime
		}
		if text := str(holder, "text"); text != "" {
			p.Size = len(text)
		}
		if blob := str(holder, "blob"); blob != "" {
			p.Size = base64Size(blob)
		}
	}
	return p
}

// generic turns typed values into plain JSON ones and scrubs them.
func generic(v any) (any, bool) {
	data, err := jsonsafe.Marshal(v)
	if err != nil {
		return nil, false
	}
	out, ok := decodeJSON(data)
	if !ok {
		return nil, false
	}
	return scrub(out, false, false), true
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
		p.Arguments, p.Response = usable(p.Arguments), usable(p.Response)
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
	v, ok := generic(usable(value))
	if !ok {
		return ""
	}
	// a result that is JSON in a string is looked into as well
	if s, isString := v.(string); isString {
		v = scrubData(s)
	}
	if s := encodeJSON(v); length(s) <= maxContent {
		return s
	}
	return shrink(v, `"[truncated]"`)
}
