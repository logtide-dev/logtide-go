package logtide

import (
	"encoding/json"
	"slices"
	"strings"
	"time"
)

// The ingest endpoint (POST /api/v1/ingest) validates every log against a
// strict schema accepting only: time, service, level, message, metadata,
// trace_id, span_id, session_id, hostname. Unknown top-level fields are silently
// dropped server-side, so SDK-level fields (event_id, tags, breadcrumbs,
// errors, release, environment, server_name) must travel inside metadata.
// Exceptions use the backend's StructuredException contract
// (metadata.exception) so error grouping and fingerprinting work.

// wireLogEntry is the exact top-level shape accepted by the ingest endpoint.
type wireLogEntry struct {
	Time     string         `json:"time,omitempty"`
	Service  string         `json:"service"`
	Level    Level          `json:"level"`
	Message  string         `json:"message"`
	Metadata map[string]any `json:"metadata,omitempty"`
	TraceID  string         `json:"trace_id,omitempty"`
	SpanID   string         `json:"span_id,omitempty"`
	Hostname string         `json:"hostname,omitempty"`
}

// maxHostname is the longest host name the server accepts.
const maxHostname = 255

// structuredException mirrors the backend's StructuredException type.
type structuredException struct {
	Type       string               `json:"type"`
	Message    string               `json:"message"`
	Language   string               `json:"language"`
	Stacktrace []structuredFrame    `json:"stacktrace,omitempty"`
	Cause      *structuredException `json:"cause,omitempty"`
}

// structuredFrame mirrors the backend's StructuredStackFrame type. The
// frame-level metadata object is preserved verbatim by the backend; we use
// it to round-trip Go-specific frame fields (module, relative filename,
// in_app) that have no dedicated slot in the contract.
type structuredFrame struct {
	File     string         `json:"file,omitempty"`
	Function string         `json:"function,omitempty"`
	Line     int            `json:"line,omitempty"`
	Metadata map[string]any `json:"metadata,omitempty"`
}

// MarshalJSON serialises the entry into the ingest wire format.
func (e LogEntry) MarshalJSON() ([]byte, error) {
	w := wireLogEntry{
		Service: e.Service,
		Level:   e.Level,
		Message: e.Message,
		TraceID: e.TraceID,
		SpanID:  e.SpanID,
	}
	if w.Hostname = e.ServerName; len(w.Hostname) > maxHostname {
		w.Hostname = strings.ToValidUTF8(w.Hostname[:maxHostname], "")
	}
	// A zero timestamp is omitted so the backend defaults to ingestion time.
	if !e.Timestamp.IsZero() {
		w.Time = e.Timestamp.UTC().Format(time.RFC3339Nano)
	}

	md := make(map[string]any, len(e.Metadata)+7)
	for k, v := range e.Metadata {
		md[k] = v
	}
	if e.EventID != "" {
		md["event_id"] = string(e.EventID)
	}
	if e.Release != "" {
		md["release"] = e.Release
	}
	if e.Environment != "" {
		md["environment"] = e.Environment
	}
	if e.ServerName != "" {
		md["server_name"] = e.ServerName
	}
	if len(e.Tags) > 0 {
		md["tags"] = e.Tags
	}
	if len(e.Breadcrumbs) > 0 {
		md["breadcrumbs"] = readableCrumbs(e.Breadcrumbs)
	}
	if len(e.Errors) > 0 {
		// Caller-provided metadata.exception wins over the SDK chain.
		if _, ok := md["exception"]; !ok {
			md["exception"] = toStructuredException(e.Errors)
		}
	}
	// Stamp SDK identity (spec 003 §3); caller-provided value wins.
	if _, ok := md["sdk"]; !ok {
		md["sdk"] = map[string]string{"name": "logtide-go", "version": sdkVersion}
	}
	w.Metadata = readableMetadata(md)

	return json.Marshal(w)
}

// UnmarshalJSON reverses MarshalJSON: well-known SDK keys are lifted out of
// metadata back into their struct fields; everything else stays in Metadata.
func (e *LogEntry) UnmarshalJSON(data []byte) error {
	var w struct {
		Time     string                     `json:"time"`
		Service  string                     `json:"service"`
		Level    Level                      `json:"level"`
		Message  string                     `json:"message"`
		Metadata map[string]json.RawMessage `json:"metadata"`
		TraceID  string                     `json:"trace_id"`
		SpanID   string                     `json:"span_id"`
		Hostname string                     `json:"hostname"`
	}
	if err := json.Unmarshal(data, &w); err != nil {
		return err
	}

	*e = LogEntry{
		Service: w.Service,
		Level:   w.Level,
		Message: w.Message,
		TraceID: w.TraceID,
		SpanID:  w.SpanID,

		ServerName: w.Hostname,
	}
	if w.Time != "" {
		if t, err := time.Parse(time.RFC3339Nano, w.Time); err == nil {
			e.Timestamp = t
		}
	}

	lift := func(key string, dst any) bool {
		raw, ok := w.Metadata[key]
		if !ok {
			return false
		}
		if err := json.Unmarshal(raw, dst); err != nil {
			return false // malformed: leave it in plain metadata
		}
		delete(w.Metadata, key)
		return true
	}

	var eventID string
	if lift("event_id", &eventID) {
		e.EventID = EventID(eventID)
	}
	lift("release", &e.Release)
	lift("environment", &e.Environment)
	lift("server_name", &e.ServerName)
	lift("tags", &e.Tags)
	lift("breadcrumbs", &e.Breadcrumbs)
	var se structuredException
	if lift("exception", &se) {
		e.Errors = fromStructuredException(&se)
	}
	// The sdk stamp is SDK-managed: discard it on unmarshal (re-added on marshal).
	delete(w.Metadata, "sdk")

	if len(w.Metadata) > 0 {
		e.Metadata = make(map[string]any, len(w.Metadata))
		for k, raw := range w.Metadata {
			var v any
			if err := json.Unmarshal(raw, &v); err != nil {
				continue
			}
			e.Metadata[k] = v
		}
	}

	return nil
}

// toStructuredException converts an error chain (the outermost error first, as
// built by extractExceptions) into the backend's nested cause representation.
// The frames are sent innermost first, the reverse of Stacktrace.Frames, and no
// more than the innermost maxFrames: the server groups errors by the first ones.
func toStructuredException(chain []Exception) *structuredException {
	var root *structuredException
	for i := len(chain) - 1; i >= 0; i-- {
		ex := chain[i]
		node := &structuredException{
			Type:     ex.Type,
			Message:  ex.Value,
			Language: "go",
			Cause:    root,
		}
		if ex.Stacktrace != nil {
			frames := ex.Stacktrace.Frames
			node.Stacktrace = make([]structuredFrame, 0, min(len(frames), maxFrames))
			for j := len(frames) - 1; j >= 0 && len(node.Stacktrace) < maxFrames; j-- {
				node.Stacktrace = append(node.Stacktrace, toStructuredFrame(frames[j]))
			}
		}
		root = node
	}
	return root
}

func toStructuredFrame(f Frame) structuredFrame {
	sf := structuredFrame{
		Function: f.Function,
		Line:     f.Lineno,
	}
	// the runtime's names are qualified already; one built by hand may not be
	short := f.Module != "" && !strings.HasPrefix(f.Function, f.Module+".")
	if short {
		sf.Function = f.Module + "." + f.Function
	}
	if f.AbsPath != "" {
		sf.File = f.AbsPath
	} else {
		sf.File = f.Filename
	}

	md := make(map[string]any, 4)
	if short {
		md["function"] = f.Function
	}
	if f.Module != "" {
		md["module"] = f.Module
	}
	if f.AbsPath != "" && f.Filename != "" && f.Filename != f.AbsPath {
		md["filename"] = f.Filename
	}
	md["in_app"] = f.InApp
	sf.Metadata = md
	return sf
}

// fromStructuredException flattens the nested cause chain back into the slice
// used by the SDK, with the frames in the order of Stacktrace again.
func fromStructuredException(se *structuredException) []Exception {
	var out []Exception
	for cur := se; cur != nil; cur = cur.Cause {
		ex := Exception{Type: cur.Type, Value: cur.Message}
		if len(cur.Stacktrace) > 0 {
			frames := make([]Frame, 0, len(cur.Stacktrace))
			for _, sf := range cur.Stacktrace {
				frames = append(frames, fromStructuredFrame(sf))
			}
			slices.Reverse(frames)
			ex.Stacktrace = &Stacktrace{Frames: frames}
		}
		out = append(out, ex)
	}
	return out
}

func fromStructuredFrame(sf structuredFrame) Frame {
	f := Frame{Lineno: sf.Line, Function: sf.Function}
	if m, ok := sf.Metadata["module"].(string); ok && m != "" {
		f.Module = m
	}
	if short, ok := sf.Metadata["function"].(string); ok && short != "" {
		f.Function = short
	}
	if fn, ok := sf.Metadata["filename"].(string); ok && fn != "" {
		f.Filename = fn
		f.AbsPath = sf.File
	} else {
		f.Filename = sf.File
	}
	if ia, ok := sf.Metadata["in_app"].(bool); ok {
		f.InApp = ia
	}
	return f
}
