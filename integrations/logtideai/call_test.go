package logtideai_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	logtide "github.com/logtide-dev/logtide-sdk-go"
	"github.com/logtide-dev/logtide-sdk-go/integrations/logtideai"
)

func recorder() (*sdktrace.TracerProvider, *tracetest.SpanRecorder) {
	rec := tracetest.NewSpanRecorder()
	return sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec)), rec
}

func one(t *testing.T, rec *tracetest.SpanRecorder) sdktrace.ReadOnlySpan {
	t.Helper()
	spans := rec.Ended()
	if len(spans) != 1 || len(rec.Started()) != 1 {
		t.Fatalf("got %d ended, %d started spans, want 1 and 1", len(spans), len(rec.Started()))
	}
	return spans[0]
}

func attrs(s sdktrace.ReadOnlySpan) map[string]any {
	m := map[string]any{}
	for _, kv := range s.Attributes() {
		m[string(kv.Key)] = kv.Value.AsInterface()
	}
	return m
}

// dump is everything a span would carry to the server.
func dump(spans ...sdktrace.ReadOnlySpan) string {
	b, _ := json.Marshal(tracetest.SpanStubsFromReadOnlySpans(spans))
	return string(b)
}

func wantAttr(t *testing.T, s sdktrace.ReadOnlySpan, key string, want any) {
	t.Helper()
	got, ok := attrs(s)[key]
	if want == nil {
		if ok {
			t.Errorf("%s = %v, want absent", key, got)
		}
		return
	}
	g, _ := json.Marshal(got)
	w, _ := json.Marshal(want)
	if string(g) != string(w) {
		t.Errorf("%s = %s, want %s", key, g, w)
	}
}

func TestManualCall(t *testing.T) {
	tp, rec := recorder()
	ctx := logtideai.WithConversation(context.Background(), "conv-ctx")
	ctx, call := logtideai.StartCall(ctx, logtideai.CallInfo{Provider: "mistral", Model: "m-large", TracerProvider: tp})
	if !trace.SpanContextFromContext(ctx).IsValid() {
		t.Fatal("returned context has no span")
	}
	call.RecordUsage(logtideai.Usage{InputTokens: logtideai.Int(12), OutputTokens: logtideai.Int(0)})
	call.RecordResponse(logtideai.Response{Model: "m-large-2", ID: "r1", FinishReasons: []string{"stop", ""}})
	call.End()
	call.End()
	call.RecordError(errors.New("late"))

	s := one(t, rec)
	if s.Name() != "chat m-large" || s.SpanKind() != trace.SpanKindClient || s.Status().Code == codes.Error {
		t.Errorf("name %q kind %v status %v", s.Name(), s.SpanKind(), s.Status())
	}
	wantAttr(t, s, "gen_ai.operation.name", "chat")
	wantAttr(t, s, "gen_ai.provider.name", "mistral")
	wantAttr(t, s, "gen_ai.request.model", "m-large")
	wantAttr(t, s, "gen_ai.response.model", "m-large-2")
	wantAttr(t, s, "gen_ai.response.id", "r1")
	wantAttr(t, s, "gen_ai.response.finish_reasons", []string{"stop"})
	wantAttr(t, s, "gen_ai.conversation.id", "conv-ctx")
	wantAttr(t, s, "gen_ai.usage.input_tokens", 12)
	wantAttr(t, s, "gen_ai.usage.output_tokens", 0)
	wantAttr(t, s, "gen_ai.usage.cache_read.input_tokens", nil)
}

func TestManualToolSpanAndConversationPrecedence(t *testing.T) {
	tp, rec := recorder()
	ctx := logtideai.WithConversation(context.Background(), "from-ctx")
	_, call := logtideai.StartCall(ctx, logtideai.CallInfo{
		Operation: "execute_tool", ToolName: "get_order", ConversationID: "given",
		ToolArguments: map[string]any{"q": "SECRET"}, TracerProvider: tp,
	})
	call.RecordResponse(logtideai.Response{ToolResult: "SECRET"})
	call.End()
	s := one(t, rec)
	if s.Name() != "execute_tool get_order" || s.SpanKind() != trace.SpanKindInternal {
		t.Errorf("name %q kind %v", s.Name(), s.SpanKind())
	}
	wantAttr(t, s, "gen_ai.tool.name", "get_order")
	wantAttr(t, s, "gen_ai.conversation.id", "given")
	if strings.Contains(dump(s), "SECRET") {
		t.Errorf("content exported with capture off: %s", dump(s))
	}
}

type statusError struct{ StatusCode int }

func (statusError) Error() string { return "quoting SECRET prompt" }

func TestManualError(t *testing.T) {
	for _, capture := range []bool{false, true} {
		tp, rec := recorder()
		_, call := logtideai.StartCall(context.Background(), logtideai.CallInfo{
			Model: "m", TracerProvider: tp, CaptureContent: capture,
			SystemInstructions: []logtideai.Part{{Type: "text", Content: "SECRET"}},
		})
		call.RecordError(&statusError{StatusCode: 429})
		call.End()
		s := one(t, rec)
		wantAttr(t, s, "error.type", "*logtideai_test.statusError")
		wantAttr(t, s, "http.response.status_code", 429)
		if s.Status().Code != codes.Error || len(s.Events()) != 1 || s.Events()[0].Name != "exception" {
			t.Errorf("status %v events %v", s.Status(), s.Events())
		}
		if got := strings.Contains(dump(s), "SECRET"); got != capture {
			t.Errorf("capture=%v, content present=%v: %s", capture, got, dump(s))
		}
	}
}

func TestContentFilesAndURLsAtAnyDepth(t *testing.T) {
	tp, rec := recorder()
	blob := strings.Repeat("QUJD", 400)
	_, call := logtideai.StartCall(context.Background(), logtideai.CallInfo{
		Model: "m", TracerProvider: tp, CaptureContent: true,
		InputMessages: []logtideai.Message{{Role: "tool", Parts: []logtideai.Part{
			{Type: "tool_call_response", ID: "c1", Response: map[string]any{
				"nested": []any{
					map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/png", "data": "iVBORw0KGgo="}},
					map[string]any{"type": "resource_link", "uri": "https://host.example/LEAK1", "note": "see https://host.example/TEXT1?sig=x now"},
					map[string]any{"type": "image_url", "image_url": map[string]any{"url": "https://host.example/LEAK2"}},
					map[string]any{"type": "resource", "resource": map[string]any{"uri": "https://host.example/LEAK4", "mimeType": "audio/ogg", "blob": "T2dnUw=="}},
					map[string]any{"url": "https://host.example/TEXT2"},
					"open https://host.example/TEXT3",
					map[string]any{"type": "text", "text": `{"file_url":"https://host.example/TEXT5"}`},
					"data:application/pdf;base64,JVBERi0xLjQ=",
					blob,
					`{"file_url":"https://host.example/LEAK3","keep":"yes","page":"https://host.example/TEXT4"}`,
				},
			}},
			{Type: "blob", Modality: "image", Content: "iVBORw0KGgo="},
		}}},
	})
	call.End()
	got := attrs(one(t, rec))["gen_ai.input.messages"].(string)
	for _, leak := range []string{"LEAK", "iVBOR", "JVBER", "QUJDQUJD"} {
		if strings.Contains(got, leak) {
			t.Errorf("%q still present in %s", leak, got)
		}
	}
	for _, keep := range []string{"image/png", "application/pdf", "audio/ogg", "keep", "yes", "see https://host.example/TEXT1?sig=x now", "TEXT2", "TEXT3", "TEXT4", "TEXT5", `"size":8`} {
		if !strings.Contains(got, keep) {
			t.Errorf("%q missing from %s", keep, got)
		}
	}
}

func TestContentLimit(t *testing.T) {
	tp, rec := recorder()
	long := strings.Repeat("é ", 4000)
	var msgs []logtideai.Message
	for _, r := range []string{"first", "second", "third", "last"} {
		msgs = append(msgs, logtideai.Message{Role: r, Parts: []logtideai.Part{{Type: "text", Content: long}}})
	}
	_, call := logtideai.StartCall(context.Background(), logtideai.CallInfo{
		Model: "m", TracerProvider: tp, CaptureContent: true,
		InputMessages:      msgs,
		SystemInstructions: []logtideai.Part{{Type: "text", Content: long + long}},
	})
	call.End()
	a := attrs(one(t, rec))
	for _, key := range []string{"gen_ai.input.messages", "gen_ai.system_instructions"} {
		v := a[key].(string)
		if n := utf8.RuneCountInString(v); n > 10240 || !json.Valid([]byte(v)) || !utf8.ValidString(v) {
			t.Errorf("%s: %d characters, valid json %v", key, n, json.Valid([]byte(v)))
		}
	}
	in := a["gen_ai.input.messages"].(string)
	if strings.Contains(in, `"first"`) || !strings.Contains(in, `"last"`) || !strings.Contains(in, "omitted") {
		t.Errorf("oldest messages should go first and leave a note: %.300s", in)
	}
}

func TestParents(t *testing.T) {
	tp, rec := recorder()
	ctx, parent := tp.Tracer("t").Start(context.Background(), "parent")
	_, call := logtideai.StartCall(ctx, logtideai.CallInfo{Model: "m", TracerProvider: tp})
	call.End()

	scope := logtide.NewScope(1)
	scope.SetTraceContext("0af7651916cd43dd8448eb211c80319c", "b7ad6b7169203331")
	_, call = logtideai.StartCall(logtide.WithScope(context.Background(), scope), logtideai.CallInfo{Model: "m", TracerProvider: tp})
	call.End()

	hub := logtide.NewHub(nil, scope)
	_, call = logtideai.StartCall(logtide.SetHubOnContext(context.Background(), hub), logtideai.CallInfo{Model: "m", TracerProvider: tp})
	call.End()

	// a scope without a span must not lend its trace id to every call
	bare := logtide.NewScope(1)
	bare.SetTraceContext("0af7651916cd43dd8448eb211c80319c", "")
	_, call = logtideai.StartCall(logtide.WithScope(context.Background(), bare), logtideai.CallInfo{Model: "m", TracerProvider: tp})
	call.End()

	s := rec.Ended()
	if s[0].Parent().SpanID() != parent.SpanContext().SpanID() {
		t.Error("not a child of the active span")
	}
	for _, i := range []int{1, 2} {
		if s[i].Parent().SpanID().String() != "b7ad6b7169203331" || s[i].SpanContext().TraceID().String() != "0af7651916cd43dd8448eb211c80319c" {
			t.Errorf("span %d: scope parent not used: %v", i, s[i].Parent())
		}
	}
	if s[3].Parent().IsValid() || s[3].SpanContext().TraceID() == s[1].SpanContext().TraceID() {
		t.Error("want a new trace")
	}
}

type panicProvider struct{ trace.TracerProvider }

func (panicProvider) Tracer(string, ...trace.TracerOption) trace.Tracer { panic("boom") }

func TestManualNeverPanics(t *testing.T) {
	// no provider configured
	ctx := context.Background()
	got, call := logtideai.StartCall(ctx, logtideai.CallInfo{Model: "m"})
	if got != ctx {
		t.Error("context changed without a provider")
	}
	call.RecordUsage(logtideai.Usage{})
	call.RecordResponse(logtideai.Response{})
	call.RecordError(errors.New("x"))
	call.End()

	_, call = logtideai.StartCall(ctx, logtideai.CallInfo{Model: "m", TracerProvider: panicProvider{}})
	call.End()

	var none *logtideai.Call
	none.RecordError(nil)
	none.End()
	_ = attribute.String
}

// A link written in ordinary text is part of the conversation.
func TestURLsInTextStay(t *testing.T) {
	tp, rec := recorder()
	const text = `read https://host.example/doc?a=1 and {"file_url":"https://host.example/x"}`
	_, call := logtideai.StartCall(context.Background(), logtideai.CallInfo{
		Model: "m", TracerProvider: tp, CaptureContent: true,
		InputMessages:      []logtideai.Message{{Role: "user", Parts: []logtideai.Part{{Type: "text", Content: text}}}},
		SystemInstructions: []logtideai.Part{{Type: "text", Content: text}},
	})
	call.RecordResponse(logtideai.Response{OutputMessages: []logtideai.Message{{Role: "assistant", Parts: []logtideai.Part{{Type: "text", Content: text}}}}})
	call.RecordError(errors.New(text))
	call.End()
	s := one(t, rec)
	for _, key := range []string{"gen_ai.input.messages", "gen_ai.output.messages", "gen_ai.system_instructions"} {
		var v []any
		raw, _ := attrs(s)[key].(string)
		if err := json.Unmarshal([]byte(raw), &v); err != nil || !strings.Contains(raw, "https://host.example/doc?a=1") || !strings.Contains(raw, "https://host.example/x") {
			t.Errorf("%s: %s", key, raw)
		}
	}
	if s.Status().Description != text {
		t.Errorf("message changed: %q", s.Status().Description)
	}
}

// Only the format of an audio input marks data as a file.
func TestFormatIsOrdinaryData(t *testing.T) {
	tp, rec := recorder()
	_, call := logtideai.StartCall(context.Background(), logtideai.CallInfo{
		Operation: "execute_tool", ToolName: "export", TracerProvider: tp, CaptureContent: true,
		ToolArguments: map[string]any{"format": "csv", "data": "a,b,c"},
	})
	call.RecordResponse(logtideai.Response{ToolResult: []any{
		map[string]any{"type": "input_audio", "input_audio": map[string]any{"format": "wav", "data": "QUJD"}},
		map[string]any{"type": "input_audio", "format": "wav", "data": "REVG"},
	}})
	call.End()
	s := one(t, rec)
	wantAttr(t, s, "gen_ai.tool.call.arguments", `{"data":"a,b,c","format":"csv"}`)
	got, _ := attrs(s)["gen_ai.tool.call.result"].(string)
	if strings.Contains(got, "QUJD") || strings.Contains(got, "REVG") || !strings.Contains(got, `"size":3`) {
		t.Errorf("audio kept: %s", got)
	}
}

// A trace the caller did not sample stays unsampled when the parent comes from
// the scope.
func TestUnsampledScopeParent(t *testing.T) {
	tp, rec := recorder()
	scope := logtide.NewScope(1)
	scope.SetTraceContextSampled("0af7651916cd43dd8448eb211c80319c", "b7ad6b7169203331", false)
	for _, ctx := range []context.Context{
		logtide.WithScope(context.Background(), scope),
		logtide.WithScope(context.Background(), scope.Clone()),
	} {
		_, call := logtideai.StartCall(ctx, logtideai.CallInfo{Model: "m", TracerProvider: tp})
		call.End()
	}
	if n := len(rec.Started()); n != 0 {
		t.Errorf("%d spans recorded on an unsampled trace", n)
	}
	// setting a context without a flag means sampled, as before
	scope.SetTraceContext("0af7651916cd43dd8448eb211c80319c", "b7ad6b7169203331")
	_, call := logtideai.StartCall(logtide.WithScope(context.Background(), scope), logtideai.CallInfo{Model: "m", TracerProvider: tp})
	call.End()
	one(t, rec)
}
