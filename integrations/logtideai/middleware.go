package logtideai

// The middleware sits between the client and its HTTP transport. It reads a
// copy of the request body, and watches the response body while the client
// reads it: every byte is handed on as it arrives and nothing is read that the
// client did not ask for.

import (
	"bytes"
	"container/list"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/logtide-dev/logtide-sdk-go/internal/closing"
)

// Middleware is the request middleware of the official OpenAI and Anthropic
// clients: their option.Middleware is an alias of this same type.
type Middleware = func(*http.Request, func(*http.Request) (*http.Response, error)) (*http.Response, error)

// Options configures a client middleware.
type Options struct {
	// CaptureContent records messages, system instructions and error messages.
	// Default false.
	CaptureContent bool
	// ConversationID is the conversation of every call of the client;
	// WithConversation wins over it.
	ConversationID string
	// Provider replaces gen_ai.provider.name, for OpenAI or Anthropic
	// compatible providers.
	Provider string
	// TracerProvider replaces the global one.
	TracerProvider trace.TracerProvider
}

// endpoint tells how to read the requests and answers of one API.
type endpoint struct {
	operation string
	// request returns the content of a request body.
	request func(body map[string]any) (system []Part, input []Message)
	// response records a response body.
	response func(c *Call, data map[string]any)
	// stream collects events into the shape response reads.
	stream func(capture bool) collector
}

type collector interface {
	add(event map[string]any)
	result() map[string]any
}

// apiErrorType is the type of the error both clients return for an HTTP status.
const apiErrorType = "*apierror.Error"

const (
	// maxBody is how much of a response is kept to be parsed.
	maxBody = 4 << 20
	// tailBody is kept of a longer one, where the usage is.
	tailBody = 8 << 10
	maxLine  = 8 << 20
	// endEvent is kept of each end of a longer stream event.
	endEvent = 64 << 10
)

func init() { closing.Register(EndOpenCalls) }

// EndOpenCalls ends the calls still open, such as a stream left unread, with
// what they received so far and the time of its last byte. Client.Close and the
// Shutdown of the provider made by otelexport.ConfigureTracing do it; with a
// provider of your own call it before shutting that down.
func EndOpenCalls() {
	open.Lock()
	calls := make([]*exchange, 0, open.calls.Len())
	for e := open.calls.Front(); e != nil; e = e.Next() {
		if x, ok := e.Value.(*exchange); ok {
			calls = append(calls, x)
		}
	}
	open.Unlock()
	for _, x := range calls {
		x.abandon()
	}
}

// maxOpen caps the calls not finished yet; the oldest is then dropped without
// being exported.
const maxOpen = 1000

var open = struct {
	sync.Mutex
	calls list.List
}{}

// installed marks a request already being recorded.
type installed struct{}

func middleware(provider string, find func(path string) *endpoint, o Options) Middleware {
	if o.Provider != "" {
		provider = o.Provider
	}
	return func(req *http.Request, next func(*http.Request) (*http.Response, error)) (*http.Response, error) {
		var x *exchange
		guard(func() {
			if req.Method != http.MethodPost || req.Context().Value(installed{}) != nil {
				return
			}
			if e := find(strings.TrimSuffix(req.URL.Path, "/")); e != nil {
				x = begin(req, provider, e, o)
			}
		})
		if x == nil {
			return next(req)
		}
		returned := false
		defer func() {
			if !returned {
				x.finish(errors.New("panic"))
			}
		}()
		res, err := next(req.WithContext(context.WithValue(req.Context(), installed{}, true)))
		returned = true
		guard(func() { x.observe(res, err) })
		return res, err
	}
}

// requestHead is what is read of a request whose content is not captured.
type requestHead struct {
	Model        string `json:"model"`
	Stream       bool   `json:"stream"`
	Conversation any    `json:"conversation"`
}

// copyBody reads the body through GetBody, leaving req.Body to be sent.
func copyBody(req *http.Request) []byte {
	if req.GetBody == nil {
		return nil
	}
	body, err := req.GetBody()
	if err != nil {
		return nil
	}
	data, err := io.ReadAll(body)
	_ = body.Close()
	// some clients rewind one shared reader instead of making a new one
	if again, errAgain := req.GetBody(); errAgain == nil {
		_ = again.Close()
	}
	if err != nil {
		return nil
	}
	return data
}

// begin starts the span of one request, or returns nil. The request is only
// read once the span turns out to be recorded.
func begin(req *http.Request, provider string, e *endpoint, o Options) *exchange {
	ctx := req.Context()
	id := conversation(ctx)
	if id == "" {
		id = o.ConversationID
	}
	_, call := start(ctx, CallInfo{
		Operation: e.operation, Provider: provider, ConversationID: id,
		CaptureContent: o.CaptureContent, TracerProvider: o.TracerProvider,
	})
	if call == nil {
		return nil
	}
	x := &exchange{ctx: ctx, endpoint: e, call: call}
	guard(func() { x.describe(req, id) })
	if oldest := x.track(); oldest != nil {
		oldest.forget()
	}
	return x
}

// exchange follows one request until its answer is known.
type exchange struct {
	mu       sync.Mutex
	ctx      context.Context
	call     *Call
	endpoint *endpoint
	// streaming is what the request asked for.
	streaming bool
	done      bool
	stop      func() bool
	place     *list.Element // in open
	seen      time.Time     // when the last byte of the response came

	// what was read of the response
	events    *eventReader
	collector collector
	body      []byte
	tail      []byte
	overflow  bool
	last      bool // the stream delivered its last event
	failure   bool // an HTTP error status: the body only holds the message
}

// describe records the request.
func (x *exchange) describe(req *http.Request, id string) {
	span := x.call.span
	if n, err := strconv.Atoi(req.Header.Get("X-Stainless-Retry-Count")); err == nil && n > 0 {
		span.SetAttributes(attribute.Int("http.request.resend_count", n))
	}
	data := copyBody(req)
	var head requestHead
	// a field of an unexpected type leaves the others decoded
	_ = json.Unmarshal(data, &head)
	x.streaming = head.Stream
	if head.Model != "" {
		span.SetName(x.endpoint.operation + " " + head.Model)
		span.SetAttributes(attribute.String("gen_ai.request.model", head.Model))
	}
	if id == "" {
		if s, ok := head.Conversation.(string); ok {
			id = s
		} else {
			id = str(object(head.Conversation), "id")
		}
		x.call.set("gen_ai.conversation.id", id)
	}
	if x.call.capture && x.endpoint.request != nil {
		if body, ok := decodeJSON(data); ok {
			system, input := x.endpoint.request(object(body))
			x.call.set("gen_ai.system_instructions", partsJSON(system))
			x.call.set("gen_ai.input.messages", messagesJSON(input))
		}
	}
}

// observe looks at what the transport returned and either ends the span or
// puts a watcher on the response body.
func (x *exchange) observe(res *http.Response, err error) {
	// the call may be ended or dropped from elsewhere meanwhile
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.done {
		return
	}
	if err != nil || res == nil {
		x.finishLocked(err)
		return
	}
	hasBody := res.Body != nil && res.Body != http.NoBody
	if res.StatusCode >= http.StatusBadRequest {
		x.call.do(func() {
			x.call.span.SetAttributes(attribute.Int("http.response.status_code", res.StatusCode))
		})
		x.failure = true
		// the message is only in the body, and only wanted with content on
		if !x.call.capture || !hasBody {
			x.finishLocked(nil)
			return
		}
	} else {
		if !hasBody {
			x.finishLocked(nil)
			return
		}
		media, _, _ := mime.ParseMediaType(res.Header.Get("Content-Type"))
		if media == "text/event-stream" || (x.streaming && !strings.Contains(media, "json")) {
			x.streaming = true
			x.collector = x.endpoint.stream(x.call.capture)
			x.events = &eventReader{handle: x.event, oversized: x.oversized}
		}
	}
	res.Body = &watchedBody{body: res.Body, x: x}
	// a caller may give up without reading or closing
	x.stop = context.AfterFunc(x.ctx, func() { x.finish(x.ctx.Err()) })
}

// track counts x among the open calls and returns the one it pushes out.
func (x *exchange) track() (oldest *exchange) {
	x.mu.Lock()
	defer x.mu.Unlock()
	open.Lock()
	defer open.Unlock()
	x.place = open.calls.PushBack(x)
	if open.calls.Len() > maxOpen {
		oldest, _ = open.calls.Remove(open.calls.Front()).(*exchange)
	}
	return oldest
}

// close marks x done and releases what it holds. It needs x.mu.
func (x *exchange) close() {
	x.done = true
	if x.stop != nil {
		x.stop()
	}
	if x.place != nil {
		open.Lock()
		open.calls.Remove(x.place) // a no-op once pushed out
		open.Unlock()
	}
}

// forget gives up on a call: its span is never ended, so never exported.
func (x *exchange) forget() {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.done {
		return
	}
	x.close()
	x.body, x.tail, x.collector, x.events = nil, nil, nil, nil
}

// abandon ends a call whose answer nobody will read further: with what came, at
// the time it came, and not as an error.
func (x *exchange) abandon() {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.endLocked(nil, x.seen)
}

// event records one event of a stream. It needs x.mu.
func (x *exchange) event(data []byte) {
	if x.last {
		return
	}
	if bytes.HasPrefix(data, []byte("[DONE]")) {
		x.last = true
		return
	}
	v, ok := decodeJSON(data)
	if !ok {
		return
	}
	event := object(v)
	if failure := object(event["error"]); failure != nil {
		x.reported(failure)
		x.last = true
		return
	}
	switch str(event, "type") {
	case "error":
		x.reported(event)
		x.last = true
		return
	case "message_stop", "response.completed", "response.incomplete", "response.failed":
		x.last = true
	}
	x.collector.add(event)
}

// oversized records an event too long to keep from its two ends, in the shape
// the collectors read. It needs x.mu.
func (x *exchange) oversized(head, tail []byte) {
	found := outline(head, tail)
	kind := ""
	if i := bytes.Index(head, []byte(`"type":`)); i >= 0 {
		_ = json.NewDecoder(bytes.NewReader(head[i+len(`"type":`):])).Decode(&kind)
	}
	event := found
	switch {
	case strings.HasPrefix(kind, "response."):
		if status := strings.TrimPrefix(kind, "response."); status == "completed" || status == "incomplete" {
			found["status"] = status
		}
		event = map[string]any{"type": kind, "response": found}
	case kind == "message_start":
		event = map[string]any{"type": kind, "message": found}
	case kind != "":
		found["type"] = kind
	}
	if data, err := json.Marshal(event); err == nil {
		x.event(data)
	}
}

var errorCode = regexp.MustCompile(`^[a-z0-9_]{1,64}$`)

// reported records a failure the provider put inside a successful response.
func (x *exchange) reported(failure map[string]any) {
	errorType := "response_failed"
	for _, key := range []string{"code", "type"} {
		// a short code is safe to record; anything longer could be free text
		if code := str(failure, key); code != "error" && errorCode.MatchString(code) {
			errorType = code
			break
		}
	}
	message := ""
	if x.call.capture {
		message = str(failure, "message")
	}
	x.call.do(func() { x.call.fail(errorType, message) })
}

// data receives what the client just read.
func (x *exchange) data(p []byte) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.done {
		return
	}
	x.seen = time.Now()
	if x.events != nil {
		x.events.feed(p)
		// the caller may well stop here without closing the stream
		if x.last {
			x.finishLocked(nil)
		}
		return
	}
	if room := maxBody - len(x.body); room > 0 {
		n := min(room, len(p))
		x.body = append(x.body, p[:n]...)
		p = p[n:]
	}
	if len(p) == 0 {
		return
	}
	if !x.overflow {
		x.overflow = true
		x.tail = append(x.tail, x.body[len(x.body)-tailBody:]...)
	}
	x.tail = append(x.tail, p...)
	if len(x.tail) > 2*tailBody {
		x.tail = append(x.tail[:0], x.tail[len(x.tail)-tailBody:]...)
	}
}

// finish records what was collected and ends the span; only the first time
// counts. err is what stopped the request or the reading of its answer.
func (x *exchange) finish(err error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.finishLocked(err)
}

func (x *exchange) finishLocked(err error) {
	var at time.Time
	if x.streaming && x.cancelled(err) {
		at = x.seen
	}
	x.endLocked(err, at)
}

// cancelled reports that the caller gave up, whatever cause it gave.
func (x *exchange) cancelled(err error) bool {
	return err != nil && (errors.Is(err, context.Canceled) || errors.Is(x.ctx.Err(), context.Canceled))
}

// endLocked ends the span as of at, or now when at is zero. It needs x.mu.
func (x *exchange) endLocked(err error, at time.Time) {
	if x.done {
		return
	}
	x.close()
	guard(func() { x.collect(err != nil) })
	// a stream the caller gave up on is abandoned, not failed
	if err != nil && (!x.streaming || !x.cancelled(err)) {
		x.call.RecordError(err)
	}
	x.body, x.tail, x.collector, x.events = nil, nil, nil, nil
	x.call.endAt(at)
}

// collect records the response. It needs x.mu. A plain answer whose reading
// failed is left out: the client may ask again, and only the attempt that
// succeeds carries tokens. A stream keeps what was received.
func (x *exchange) collect(broken bool) {
	switch {
	case x.failure:
		message := ""
		if v, ok := decodeJSON(x.body); ok {
			message = str(object(object(v)["error"]), "message")
		}
		x.call.do(func() { x.call.fail(apiErrorType, message) })
	case x.collector != nil:
		x.apply(x.collector.result())
	case !broken && len(x.body) > 0:
		if x.overflow {
			x.apply(outline(x.body, x.tail))
		} else if v, ok := decodeJSON(x.body); ok {
			x.apply(object(v))
		}
	}
}

func (x *exchange) apply(data map[string]any) {
	if data == nil {
		return
	}
	x.endpoint.response(x.call, data)
	if failure := object(data["error"]); failure != nil {
		x.reported(failure)
	} else if str(data, "status") == "failed" {
		x.reported(nil)
	}
}

// outline picks the model, the id and the usage out of the two ends of a
// response or event too long to keep, such as a large batch of embeddings.
func outline(head, tail []byte) map[string]any {
	out := map[string]any{}
	for _, key := range []string{"model", "usage"} {
		for _, part := range [][]byte{tail, head} {
			i := bytes.LastIndex(part, []byte(`"`+key+`":`))
			if i < 0 {
				continue
			}
			var v any
			d := json.NewDecoder(bytes.NewReader(part[i+len(key)+3:]))
			d.UseNumber()
			if d.Decode(&v) == nil {
				out[key] = v
				break
			}
		}
	}
	// the first id is the one of the answer: later ones belong to what it holds
	if i := bytes.Index(head, []byte(`"id":`)); i >= 0 {
		var id string
		if json.NewDecoder(bytes.NewReader(head[i+len(`"id":`):])).Decode(&id) == nil {
			out["id"] = id
		}
	}
	return out
}

// watchedBody hands the response body to the client unchanged.
type watchedBody struct {
	body io.ReadCloser
	x    *exchange
}

func (w *watchedBody) Read(p []byte) (int, error) {
	n, err := w.body.Read(p)
	guard(func() {
		if n > 0 {
			w.x.data(p[:n])
		}
		switch {
		case err == io.EOF:
			w.x.finish(nil)
		case err != nil:
			if cause := w.x.ctx.Err(); cause != nil {
				w.x.finish(cause)
			} else {
				w.x.finish(err)
			}
		}
	})
	return n, err
}

func (w *watchedBody) Close() error {
	err := w.body.Close()
	// closed before the end: what was read is all there is
	guard(w.x.abandon)
	return err
}

// eventReader splits a server-sent event stream as it goes by.
type eventReader struct {
	line, event []byte
	// long says that line outgrew maxLine: it then holds its start, and tail
	// its end
	long bool
	tail []byte
	// the two ends of the data of an event too long to keep
	bigHead, bigTail []byte
	handle           func(data []byte)
	oversized        func(head, tail []byte)
}

func (r *eventReader) feed(p []byte) {
	for {
		i := bytes.IndexByte(p, '\n')
		if i < 0 {
			r.extend(p)
			return
		}
		r.extend(p[:i])
		r.endLine()
		p = p[i+1:]
	}
}

// extend adds to the current line.
func (r *eventReader) extend(p []byte) {
	switch {
	case r.long:
		r.tail = append(r.tail, p...)
		if len(r.tail) > 2*endEvent {
			r.tail = append(r.tail[:0], r.tail[len(r.tail)-endEvent:]...)
		}
	case len(r.line)+len(p) <= maxLine:
		r.line = append(r.line, p...)
	default:
		r.long = true
		r.line = append(r.line, p...)
		r.tail = bytes.Clone(r.line[len(r.line)-endEvent:])
		r.line = bytes.Clone(r.line[:endEvent]) // lets the long buffer go
	}
}

func (r *eventReader) endLine() {
	line := bytes.TrimSuffix(r.line, []byte("\r"))
	data, isData := bytes.CutPrefix(line, []byte("data:"))
	data = bytes.TrimPrefix(data, []byte(" "))
	switch {
	case r.long:
		if isData {
			r.bigHead = bytes.Clone(data)
			r.bigTail = bytes.Clone(bytes.TrimSuffix(r.tail[max(0, len(r.tail)-endEvent):], []byte("\r")))
		}
		r.long, r.tail = false, nil
	case len(line) == 0:
		if r.bigHead != nil {
			r.oversized(r.bigHead, r.bigTail)
		} else if len(r.event) > 0 {
			r.handle(r.event)
		}
		r.bigHead, r.bigTail, r.event = nil, nil, r.event[:0]
	case isData && len(r.event)+len(data) <= maxLine:
		r.event = append(append(r.event, data...), '\n')
	}
	r.line = r.line[:0]
}
