// Package clienttest runs the conformance cases of integrations/logtideai with
// the real client libraries against local fake servers. It is a module of its
// own so that the SDK does not depend on them.
package clienttest

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/anthropics/anthropic-sdk-go"
	aoption "github.com/anthropics/anthropic-sdk-go/option"
	"github.com/openai/openai-go/v3"
	ooption "github.com/openai/openai-go/v3/option"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace/noop"

	"github.com/logtide-dev/logtide-sdk-go/integrations/logtideai"
)

func record(t *testing.T) *tracetest.SpanRecorder {
	t.Helper()
	rec := tracetest.NewSpanRecorder()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec)))
	t.Cleanup(func() { otel.SetTracerProvider(noop.NewTracerProvider()) })
	return rec
}

func serve(t *testing.T, h http.HandlerFunc) string {
	t.Helper()
	s := httptest.NewServer(h)
	t.Cleanup(func() {
		s.CloseClientConnections()
		s.Close()
	})
	return s.URL
}

// reply answers every request with the same status and body.
func reply(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if strings.HasPrefix(body, "event:") || strings.HasPrefix(body, "data:") {
			w.Header().Set("Content-Type", "text/event-stream")
		} else {
			w.Header().Set("Content-Type", "application/json")
		}
		w.Header().Set("retry-after-ms", "1")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

func oai(url string, o logtideai.Options, extra ...ooption.RequestOption) openai.Client {
	return openai.NewClient(append([]ooption.RequestOption{
		ooption.WithBaseURL(url + "/v1/"), ooption.WithAPIKey("sk-test"), ooption.WithMaxRetries(0),
		ooption.WithMiddleware(logtideai.OpenAI(o)),
	}, extra...)...)
}

func ant(url string, o logtideai.Options, extra ...aoption.RequestOption) anthropic.Client {
	return anthropic.NewClient(append([]aoption.RequestOption{
		aoption.WithBaseURL(url), aoption.WithAPIKey("sk-test"), aoption.WithMaxRetries(0),
		aoption.WithoutOpenTelemetry(),
		aoption.WithMiddleware(logtideai.Anthropic(o)),
	}, extra...)...)
}

// sse builds an event stream; an empty name writes a data line only.
func sse(pairs ...string) string {
	var b strings.Builder
	for i := 0; i < len(pairs); i += 2 {
		if pairs[i] != "" {
			b.WriteString("event: " + pairs[i] + "\n")
		}
		b.WriteString("data: " + pairs[i+1] + "\n\n")
	}
	return b.String()
}

func chatParams(prompt string) openai.ChatCompletionNewParams {
	return openai.ChatCompletionNewParams{
		Model:    "gpt-4o",
		Messages: []openai.ChatCompletionMessageParamUnion{openai.UserMessage(prompt)},
	}
}

func msgParams(prompt string) anthropic.MessageNewParams {
	return anthropic.MessageNewParams{
		Model:     "claude-x",
		MaxTokens: 100,
		Messages:  []anthropic.MessageParam{anthropic.NewUserMessage(anthropic.NewTextBlock(prompt))},
	}
}

func betaParams(prompt string) anthropic.BetaMessageNewParams {
	return anthropic.BetaMessageNewParams{
		Model:     "claude-x",
		MaxTokens: 100,
		Messages:  []anthropic.BetaMessageParam{anthropic.NewBetaUserMessage(anthropic.NewBetaTextBlock(prompt))},
	}
}

const chatBody = `{"id":"chatcmpl-1","object":"chat.completion","created":1,"model":"gpt-4o-2024","choices":[{"index":0,"message":{"role":"assistant","content":"ANSWER","tool_calls":[{"id":"call_1","type":"function","function":{"name":"get_order","arguments":"{\"id\":\"ARG\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":100,"completion_tokens":7,"total_tokens":107,"prompt_tokens_details":{"cached_tokens":40}}}`

var chatStream = sse(
	"", `{"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"gpt-4o-2024","choices":[{"index":0,"delta":{"role":"assistant","content":"ANS"}}]}`,
	"", `{"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"gpt-4o-2024","choices":[{"index":0,"delta":{"content":"WER","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"get_order","arguments":"{\"id\":"}}]}}]}`,
	"", `{"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"gpt-4o-2024","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"ARG\"}"}}]},"finish_reason":"tool_calls"}]}`,
	"", `{"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"gpt-4o-2024","choices":[],"usage":{"prompt_tokens":100,"completion_tokens":7,"total_tokens":107,"prompt_tokens_details":{"cached_tokens":40}}}`,
	"", `[DONE]`,
)

const responseBody = `{"id":"resp_1","object":"response","created_at":1,"status":"completed","model":"gpt-4o-2024","output":[{"type":"message","id":"m1","role":"assistant","status":"completed","content":[{"type":"output_text","text":"ANSWER","annotations":[]}]},{"type":"function_call","id":"f1","call_id":"call_1","name":"get_order","arguments":"{\"id\":\"ARG\"}"}],"usage":{"input_tokens":50,"output_tokens":5,"total_tokens":55,"input_tokens_details":{"cached_tokens":20},"output_tokens_details":{"reasoning_tokens":0}}}`

var responseStream = sse(
	"response.created", `{"type":"response.created","sequence_number":0,"response":{"id":"resp_1","object":"response","status":"in_progress","model":"gpt-4o-2024","output":[]}}`,
	"response.output_item.added", `{"type":"response.output_item.added","output_index":0,"sequence_number":1,"item":{"type":"message","id":"m1","role":"assistant","content":[]}}`,
	"response.output_text.delta", `{"type":"response.output_text.delta","output_index":0,"content_index":0,"item_id":"m1","sequence_number":2,"delta":"ANSWER"}`,
	"response.completed", `{"type":"response.completed","sequence_number":3,"response":`+responseBody+`}`,
)

const messageBody = `{"id":"msg_1","type":"message","role":"assistant","model":"claude-x-1","content":[{"type":"text","text":"ANSWER"},{"type":"tool_use","id":"tu_1","name":"get_order","input":{"id":"ARG"}}],"stop_reason":"tool_use","usage":{"input_tokens":10,"cache_read_input_tokens":30,"cache_creation_input_tokens":5,"output_tokens":9}}`

func messageSSE(text, stop string) []string {
	return []string{
		"message_start", `{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-x-1","content":[],"usage":{"input_tokens":10,"cache_read_input_tokens":30,"cache_creation_input_tokens":5,"output_tokens":1}}}`,
		"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"` + text + `"}}`,
		"content_block_stop", `{"type":"content_block_stop","index":0}`,
		"content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"tu_1","name":"get_order","input":{}}}`,
		"content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"id\":\"ARG\"}"}}`,
		"content_block_stop", `{"type":"content_block_stop","index":1}`,
		"message_delta", `{"type":"message_delta","delta":{"stop_reason":"` + stop + `"},"usage":{"output_tokens":9}}`,
		"message_stop", `{"type":"message_stop"}`,
	}
}

var messageStream = sse(messageSSE("ANSWER", "tool_use")...)

const embeddingBody = `{"object":"list","data":[{"object":"embedding","index":0,"embedding":[0.25,0.5]}],"model":"text-embedding-3-small","usage":{"prompt_tokens":8,"total_tokens":8}}`

func ended(t *testing.T, rec *tracetest.SpanRecorder, n int) []sdktrace.ReadOnlySpan {
	t.Helper()
	spans := rec.Ended()
	if len(spans) != n || len(rec.Started()) != n {
		t.Fatalf("got %d ended and %d started spans, want %d", len(spans), len(rec.Started()), n)
	}
	return spans
}

func one(t *testing.T, rec *tracetest.SpanRecorder) sdktrace.ReadOnlySpan {
	t.Helper()
	return ended(t, rec, 1)[0]
}

func attrs(s sdktrace.ReadOnlySpan) map[string]any {
	m := map[string]any{}
	for _, kv := range s.Attributes() {
		m[string(kv.Key)] = kv.Value.AsInterface()
	}
	return m
}

func want(t *testing.T, s sdktrace.ReadOnlySpan, kv map[string]any) {
	t.Helper()
	got := attrs(s)
	for key, w := range kv {
		g, ok := got[key]
		if w == nil {
			if ok {
				t.Errorf("%s: %s = %v, want absent", s.Name(), key, g)
			}
			continue
		}
		gj, _ := json.Marshal(g)
		wj, _ := json.Marshal(w)
		if string(gj) != string(wj) {
			t.Errorf("%s: %s = %s, want %s", s.Name(), key, gj, wj)
		}
	}
}

func ok(t *testing.T, s sdktrace.ReadOnlySpan) {
	t.Helper()
	if s.Status().Code == codes.Error {
		t.Errorf("%s: unexpected error %v %v", s.Name(), s.Status(), attrs(s))
	}
}

func failed(t *testing.T, s sdktrace.ReadOnlySpan, errorType string) {
	t.Helper()
	if s.Status().Code != codes.Error || len(s.Events()) != 1 || s.Events()[0].Name != "exception" {
		t.Errorf("%s: status %v events %v", s.Name(), s.Status(), s.Events())
	}
	if got := attrs(s)["error.type"]; errorType != "" && got != errorType {
		t.Errorf("%s: error.type = %v, want %s", s.Name(), got, errorType)
	}
}

var bg = context.Background()

// dump is everything a span would carry to the server.
func dump(spans ...sdktrace.ReadOnlySpan) string {
	b, _ := json.Marshal(tracetest.SpanStubsFromReadOnlySpans(spans))
	return string(b)
}
