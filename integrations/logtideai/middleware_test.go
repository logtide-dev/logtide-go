package logtideai_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"go.opentelemetry.io/otel/codes"

	"github.com/logtide-dev/logtide-sdk-go/integrations/logtideai"
)

// send runs one request through a middleware with a canned answer.
func send(t *testing.T, mw logtideai.Middleware, path, request string, status int, contentType, answer string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, "http://provider.invalid"+path, strings.NewReader(request))
	if err != nil {
		t.Fatal(err)
	}
	res, err := mw(req, func(r *http.Request) (*http.Response, error) {
		sent, _ := io.ReadAll(r.Body)
		if string(sent) != request {
			t.Errorf("request changed: %q", sent)
		}
		return &http.Response{
			StatusCode: status, Header: http.Header{"Content-Type": {contentType}},
			Body: io.NopCloser(strings.NewReader(answer)),
		}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func consume(t *testing.T, res *http.Response, want string) {
	t.Helper()
	got, err := io.ReadAll(res.Body)
	if err != nil || string(got) != want {
		t.Fatalf("body changed: %v %q", err, got)
	}
	_ = res.Body.Close()
}

// Every iteration of usage is billed.
func TestAnthropicIterations(t *testing.T) {
	const usage = `{"input_tokens":1,"output_tokens":2,"cache_read_input_tokens":3,"iterations":[` +
		`{"type":"compaction","input_tokens":10,"output_tokens":20,"cache_read_input_tokens":30,"cache_creation_input_tokens":40},` +
		`{"type":"message","input_tokens":1,"output_tokens":2,"cache_read_input_tokens":3,"cache_creation_input_tokens":0}]}`
	want := map[string]any{
		"gen_ai.usage.input_tokens": 84, "gen_ai.usage.output_tokens": 22,
		"gen_ai.usage.cache_read.input_tokens": 33, "gen_ai.usage.cache_write.input_tokens": 40, "gen_ai.usage.cache_creation.input_tokens": nil,
	}
	answers := map[string]string{
		"application/json": `{"id":"m","model":"c","usage":` + usage + `}`,
		"text/event-stream": "data: {\"type\":\"message_start\",\"message\":{\"id\":\"m\",\"model\":\"c\",\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\n" +
			"data: {\"type\":\"message_delta\",\"delta\":{},\"usage\":" + usage + "}\n\n",
	}
	for contentType, answer := range answers {
		tp, rec := recorder()
		mw := logtideai.Anthropic(logtideai.Options{TracerProvider: tp})
		consume(t, send(t, mw, "/v1/messages", `{"model":"c"}`, 200, contentType, answer), answer)
		s := one(t, rec)
		for key, v := range want {
			wantAttr(t, s, key, v)
		}
	}
}

// Calls nobody reads or closes cannot pile up: the oldest are forgotten.
func TestOpenCallsAreCapped(t *testing.T) {
	tp, rec := recorder()
	mw := logtideai.OpenAI(logtideai.Options{TracerProvider: tp})
	const answer = `{"id":"x"}`
	var open []*http.Response
	for range 1002 {
		open = append(open, send(t, mw, "/v1/chat/completions", `{"model":"m"}`, 200, "application/json", answer))
	}
	for _, res := range open {
		consume(t, res, answer)
	}
	if n := len(rec.Ended()); n != 1000 {
		t.Errorf("%d spans exported, want 1000", n)
	}
}

func TestPathsAndMethods(t *testing.T) {
	tp, rec := recorder()
	o := logtideai.Options{TracerProvider: tp}
	for _, path := range []string{"/v1/messages/count_tokens", "/v1/messages/batches", "/v1/models"} {
		consume(t, send(t, logtideai.Anthropic(o), path, `{}`, 200, "application/json", `{}`), `{}`)
	}
	for _, path := range []string{"/v1/chat/completions/c1", "/v1/responses/r1/cancel", "/v1/responses/input_tokens", "/v1/files"} {
		consume(t, send(t, logtideai.OpenAI(o), path, `{}`, 200, "application/json", `{}`), `{}`)
	}
	if len(rec.Started()) != 0 {
		t.Errorf("recorded %d calls", len(rec.Started()))
	}
	// an Azure deployment path still counts
	consume(t, send(t, logtideai.OpenAI(o), "/openai/deployments/d/chat/completions", `{"model":"d"}`, 200, "application/json", `{}`), `{}`)
	one(t, rec)
}

// The request stays untouched and the span still ends when its body cannot be
// read twice.
func TestRequestWithoutGetBody(t *testing.T) {
	tp, rec := recorder()
	mw := logtideai.OpenAI(logtideai.Options{TracerProvider: tp, CaptureContent: true})
	req, _ := http.NewRequest(http.MethodPost, "http://provider.invalid/v1/chat/completions", io.NopCloser(strings.NewReader(`{"model":"m"}`)))
	res, err := mw(req, func(r *http.Request) (*http.Response, error) {
		sent, _ := io.ReadAll(r.Body)
		if string(sent) != `{"model":"m"}` {
			t.Errorf("request consumed: %q", sent)
		}
		return &http.Response{StatusCode: 204, Body: http.NoBody}, nil
	})
	if err != nil || res.Body != http.NoBody {
		t.Fatal(err)
	}
	if one(t, rec).Name() != "chat" {
		t.Error(rec.Ended()[0].Name())
	}
}

// read reads exactly the bytes of the answer and then walks away: no EOF, no
// Close.
func readAndLeave(t *testing.T, res *http.Response, n int) {
	t.Helper()
	if _, err := io.ReadFull(res.Body, make([]byte, n)); err != nil {
		t.Fatal(err)
	}
}

// The last event of a stream ends the span, closed or not.
func TestStreamEndsWithItsLastEvent(t *testing.T) {
	cases := map[string]struct {
		mw           func(logtideai.Options) logtideai.Middleware
		path, stream string
	}{
		"chat":      {logtideai.OpenAI, "/v1/chat/completions", "data: {\"id\":\"a\",\"choices\":[]}\n\ndata: [DONE]\n\n"},
		"responses": {logtideai.OpenAI, "/v1/responses", "data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\"}}\n\n"},
		"messages":  {logtideai.Anthropic, "/v1/messages", "data: {\"type\":\"message_stop\"}\n\n"},
		"error":     {logtideai.Anthropic, "/v1/messages", "data: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\"}}\n\n"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			tp, rec := recorder()
			res := send(t, tc.mw(logtideai.Options{TracerProvider: tp}), tc.path, `{"stream":true}`, 200, "text/event-stream", tc.stream)
			readAndLeave(t, res, len(tc.stream))
			one(t, rec)
		})
	}
}

// A stream delivered a few bytes at a time, with CRLF line ends and comments, is
// put back together.
func TestStreamSplitAnywhere(t *testing.T) {
	answers := map[string]struct {
		mw           func(logtideai.Options) logtideai.Middleware
		path, stream string
		want         string
	}{
		"chat": {logtideai.OpenAI, "/v1/chat/completions",
			": ping\r\n\r\ndata: {\"choices\":[{\"delta\":{\"content\":\"he\",\"refusal\":\"no\"}}]}\r\n\r\n" +
				"data: {\"choices\":[{\"delta\":{\"content\":\"llo\"},\"finish_reason\":\"stop\"}]}\r\n\r\n",
			`[{"finish_reason":"stop","parts":[{"content":"hello","type":"text"},{"content":"no","type":"text"}],"role":"assistant"}]`},
		"responses": {logtideai.OpenAI, "/v1/responses",
			"data: {\"type\":\"response.created\",\"response\":{}}\n\n" +
				"data: {\"type\":\"response.output_item.added\",\"output_index\":1,\"item\":{\"type\":\"function_call\",\"name\":\"f\",\"call_id\":\"c\"}}\n\n" +
				"data: {\"type\":\"response.function_call_arguments.delta\",\"output_index\":1,\"delta\":\"{\\\"a\\\":1}\"}\n\n" +
				"data: {\"type\":\"response.refusal.delta\",\"output_index\":0,\"content_index\":0,\"delta\":\"no\"}\n\n",
			`[{"parts":[{"content":"no","type":"text"},{"arguments":{"a":1},"id":"c","name":"f","type":"tool_call"}],"role":"assistant"}]`},
		"messages": {logtideai.Anthropic, "/v1/messages",
			"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"\"}}\n\n" +
				"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"hm\"}}\n\n",
			`[{"parts":[{"content":"hm","type":"reasoning"}],"role":"assistant"}]`},
	}
	for name, tc := range answers {
		t.Run(name, func(t *testing.T) {
			tp, rec := recorder()
			res := send(t, tc.mw(logtideai.Options{TracerProvider: tp, CaptureContent: true}), tc.path, `{"stream":true}`, 200, "text/event-stream", tc.stream)
			var got strings.Builder
			buf := make([]byte, 3)
			for {
				n, err := res.Body.Read(buf)
				got.Write(buf[:n])
				if err != nil {
					break
				}
			}
			if got.String() != tc.stream {
				t.Errorf("stream changed: %q", got.String())
			}
			wantAttr(t, one(t, rec), "gen_ai.output.messages", tc.want)
		})
	}
}

// Every content shape of both request formats.
func TestRequestContentShapes(t *testing.T) {
	cases := map[string]struct {
		mw            func(logtideai.Options) logtideai.Middleware
		path, request string
		want          []string
	}{
		"chat": {logtideai.OpenAI, "/v1/chat/completions", `{"model":"m","messages":[
			{"role":"user","content":[{"type":"input_audio","input_audio":{"format":"wav","data":"QUJD"}},
				{"type":"file","file":{"file_data":"QUJD"}},{"type":"file","file":{"file_data":"data:text/plain;base64,QUJD"}},
				{"type":"file","file":{"file_id":"f1"}},{"type":"new_thing","url":"https://x.invalid/LEAK"}]},
			{"role":"assistant","refusal":"no","audio":{"data":"QUJD","transcript":"said"},"function_call":{"name":"f","arguments":"{}"},
				"tool_calls":[{"id":"c","type":"custom","custom":{"name":"g","input":"raw"}}]},
			{"role":"assistant","audio":{"id":"a1"}},
			{"role":"function","name":"f","content":"ok"}]}`,
			[]string{`"audio/wav"`, `"text/plain"`, `"new_thing"`, `"said"`, `"raw"`, `"modality":"audio"`, `"id":"f"`}},
		"responses": {logtideai.OpenAI, "/v1/responses", `{"model":"m","input":[
			{"role":"user","content":[{"type":"input_image","file_id":"f1"},{"type":"input_image","image_url":"https://x.invalid/LEAK"},
				{"type":"input_file","file_url":"https://x.invalid/LEAK"},{"type":"input_file","file_data":"QUJD"}]},
			{"type":"function_call","call_id":"c","name":"f","arguments":"{\"a\":1}"},
			{"type":"custom_tool_call","call_id":"d","name":"g","input":"raw"},
			{"type":"function_call_output","call_id":"c","output":[{"type":"input_image","image_url":"data:image/png;base64,QUJD"}]},
			{"type":"reasoning","summary":[{"type":"summary_text","text":"thought"}]},
			{"type":"web_search_call","action":{"url":"https://x.invalid/LEAK"}}]}`,
			[]string{`"modality":"image"`, `"raw"`, `"image/png"`, `"thought"`, `"web_search_call"`, `"arguments":{"a":1}`}},
		"messages": {logtideai.Anthropic, "/v1/messages", `{"model":"m","system":"sys","messages":[
			{"role":"assistant","content":[{"type":"thinking","thinking":"hm"},{"type":"redacted_thinking","data":"QUJD"},
				{"type":"server_tool_use","id":"s","name":"web_search","input":{"url":"https://x.invalid/QUERY"}},
				{"type":"web_search_tool_result","content":[{"url":"https://x.invalid/LEAK"}]}]},
			{"role":"user","content":[{"type":"document","source":{"type":"text","media_type":"text/plain","data":"abc"}},
				{"type":"image","source":{"type":"file","file_id":"f1"}},{"type":"document","source":{"type":"content","content":"x"}},
				{"type":"tool_result","tool_use_id":"s","content":"see https://x.invalid/TEXT"}]}]}`,
			[]string{`"hm"`, `"redacted_thinking"`, `"web_search"`, `"url":"https://x.invalid/QUERY"`, `"text/plain"`, `"size":3`, `"modality":"image"`, `see https://x.invalid/TEXT`}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			tp, rec := recorder()
			consume(t, send(t, tc.mw(logtideai.Options{TracerProvider: tp, CaptureContent: true}), tc.path, tc.request, 200, "application/json", `{}`), `{}`)
			got, _ := attrs(one(t, rec))["gen_ai.input.messages"].(string)
			for _, want := range tc.want {
				if !strings.Contains(got, want) {
					t.Errorf("%s missing from %s", want, got)
				}
			}
			for _, leak := range []string{"LEAK", "QUJD"} {
				if strings.Contains(got, leak) {
					t.Errorf("%s present in %s", leak, got)
				}
			}
		})
	}
}

// An answer too long to keep still yields its model and usage.
func TestLongAnswer(t *testing.T) {
	tp, rec := recorder()
	answer := `{"object":"list","data":[` + strings.Repeat("1,", 3<<20) + `1],"model":"e","usage":{"prompt_tokens":9}}`
	consume(t, send(t, logtideai.OpenAI(logtideai.Options{TracerProvider: tp}), "/v1/embeddings", `{"model":"e"}`, 200, "application/json", answer), answer)
	s := one(t, rec)
	wantAttr(t, s, "gen_ai.response.model", "e")
	wantAttr(t, s, "gen_ai.usage.input_tokens", 9)
}

// An event too long to keep whole still yields its model, id and tokens, and
// is still recognised as the last one.
func TestOversizedStreamEvent(t *testing.T) {
	long := strings.Repeat("a b ", 9<<18) // over 8 MiB
	cases := map[string]struct {
		mw           func(logtideai.Options) logtideai.Middleware
		path, stream string
		input        int
	}{
		"responses": {logtideai.OpenAI, "/v1/responses",
			`data: {"type":"response.completed","response":{"id":"big_1","status":"completed","model":"m-1","output":[{"type":"message","content":[{"type":"output_text","text":"` +
				long + `"}]}],"usage":{"input_tokens":7,"output_tokens":3}}}` + "\n\n", 7},
		"chat": {logtideai.OpenAI, "/v1/chat/completions",
			`data: {"id":"big_1","model":"m-1","choices":[{"index":0,"delta":{"content":"` + long +
				`"}}],"usage":{"prompt_tokens":7,"completion_tokens":3}}` + "\n\ndata: [DONE]\n\n", 7},
		"messages": {logtideai.Anthropic, "/v1/messages",
			`event: message_start` + "\n" + `data: {"type":"message_start","message":{"id":"big_1","model":"m-1","content":[{"type":"text","text":"` +
				long + `"}],"usage":{"input_tokens":7,"output_tokens":1}}}` + "\n\n" +
				`data: {"type":"message_delta","delta":{},"usage":{"output_tokens":3}}` + "\n\n", 7},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			tp, rec := recorder()
			res := send(t, tc.mw(logtideai.Options{TracerProvider: tp}), tc.path, `{"stream":true}`, 200, "text/event-stream", tc.stream)
			// in pieces, as the network delivers it
			var n int
			buf := make([]byte, 32<<10)
			for {
				read, err := res.Body.Read(buf)
				n += read
				if err != nil {
					break
				}
			}
			_ = res.Body.Close()
			if n != len(tc.stream) {
				t.Errorf("read %d bytes of %d", n, len(tc.stream))
			}
			s := one(t, rec)
			wantAttr(t, s, "gen_ai.response.id", "big_1")
			wantAttr(t, s, "gen_ai.response.model", "m-1")
			wantAttr(t, s, "gen_ai.usage.input_tokens", tc.input)
			wantAttr(t, s, "gen_ai.usage.output_tokens", 3)
		})
	}
}

// Providers quote the input in their messages, and embedding input is never
// recorded.
func TestEmbeddingErrorsQuoteNothing(t *testing.T) {
	const failure = `{"error":{"code":"bad","message":"cannot embed SECRET"}}`
	for name, status := range map[string]int{"http error": 400, "inside a success": 200} {
		t.Run(name, func(t *testing.T) {
			tp, rec := recorder()
			o := logtideai.Options{TracerProvider: tp, CaptureContent: true}
			consume(t, send(t, logtideai.OpenAI(o), "/v1/embeddings", `{"model":"e","input":"SECRET"}`, status, "application/json", failure), failure)
			s := one(t, rec)
			if s.Status().Code != codes.Error || strings.Contains(dump(s), "SECRET") {
				t.Errorf("%v %s", s.Status(), dump(s))
			}
		})
	}
	t.Run("manual", func(t *testing.T) {
		tp, rec := recorder()
		_, call := logtideai.StartCall(context.Background(), logtideai.CallInfo{Operation: "embeddings", Model: "e", TracerProvider: tp, CaptureContent: true})
		call.RecordError(errors.New("cannot embed SECRET"))
		call.End()
		if s := one(t, rec); strings.Contains(dump(s), "SECRET") {
			t.Error(dump(s))
		}
	})
}

// Cancelling with a cause is still the caller giving up on the stream.
func TestStreamCancelledWithCause(t *testing.T) {
	for _, streaming := range []bool{true, false} {
		tp, rec := recorder()
		ctx, cancel := context.WithCancelCause(context.Background())
		cause := errors.New("user left")
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "http://provider.invalid/v1/chat/completions",
			strings.NewReader(`{"model":"m","stream":`+strconv.FormatBool(streaming)+`}`))
		_, err := logtideai.OpenAI(logtideai.Options{TracerProvider: tp})(req, func(*http.Request) (*http.Response, error) {
			cancel(cause)
			return nil, context.Cause(ctx)
		})
		if err != cause {
			t.Fatalf("error changed: %v", err)
		}
		if got := one(t, rec).Status().Code == codes.Error; got == streaming {
			t.Errorf("streaming=%v: recorded as error=%v", streaming, got)
		}
	}
}
