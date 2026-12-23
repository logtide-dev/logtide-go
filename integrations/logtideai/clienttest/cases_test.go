package clienttest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/anthropics/anthropic-sdk-go"
	aoption "github.com/anthropics/anthropic-sdk-go/option"
	openai1 "github.com/openai/openai-go"
	option1 "github.com/openai/openai-go/option"
	"github.com/openai/openai-go/v3"
	ooption "github.com/openai/openai-go/v3/option"
	"github.com/openai/openai-go/v3/responses"
	"github.com/openai/openai-go/v3/shared"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"

	logtide "github.com/logtide-dev/logtide-sdk-go"
	"github.com/logtide-dev/logtide-sdk-go/integrations/logtideai"
	"github.com/logtide-dev/logtide-sdk-go/integrations/otelexport"
)

// fakeLogTide keeps every byte the SDK sends.
type fakeLogTide struct {
	mu   sync.Mutex
	body bytes.Buffer
}

func (f *fakeLogTide) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.body.WriteString(r.URL.Path + "\n")
	_, _ = io.Copy(&f.body, r.Body)
}

const marker = "XQMARKERQX"

// The whole export is searched for the marker, on every kind of call.
func TestContentOffExportsNoContent(t *testing.T) {
	sink := &fakeLogTide{}
	logTide := serve(t, sink.ServeHTTP)
	dsn := strings.Replace(logTide, "://", "://lp_test@", 1)
	flush := logtide.Init(logtide.ClientOptions{DSN: dsn, Service: "ai-test"})
	tp, err := otelexport.ConfigureTracing(otelexport.TracingOptions{DSN: dsn, Service: "ai-test"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { otel.SetTracerProvider(noop.NewTracerProvider()) })

	m := func(body string) string {
		return strings.NewReplacer("ANSWER", marker, "ARG", marker).Replace(body)
	}
	oerr := `{"error":{"type":"invalid_request_error","code":"bad","message":"` + marker + `"}}`
	o := func(status int, body string) openai.Client {
		return oai(serve(t, reply(status, body)), logtideai.Options{})
	}
	a := func(status int, body string) anthropic.Client {
		return ant(serve(t, reply(status, body)), logtideai.Options{})
	}

	chat := openai.ChatCompletionNewParams{Model: "gpt-4o", Messages: []openai.ChatCompletionMessageParamUnion{
		openai.SystemMessage(marker), openai.UserMessage(marker), openai.ToolMessage(marker, "call_1"),
	}}
	msg := msgParams(marker)
	msg.System = []anthropic.TextBlockParam{{Text: marker}}
	msg.Messages = append(msg.Messages, anthropic.NewUserMessage(anthropic.NewToolResultBlock("tu_1", marker, false)))
	resp := responseParams(marker)
	resp.Instructions = openai.String(marker)

	spans := 0
	c := o(200, m(chatBody))
	_, _ = c.Chat.Completions.New(bg, chat)
	spans++
	c = o(200, m(chatStream))
	st := c.Chat.Completions.NewStreaming(bg, chat)
	for st.Next() {
	}
	spans++
	c = o(400, oerr)
	_, _ = c.Chat.Completions.New(bg, chat)
	spans++
	c = o(200, `data: {"error":{"message":"`+marker+`"}}`+"\n\n")
	st = c.Chat.Completions.NewStreaming(bg, chat)
	for st.Next() {
	}
	spans++
	c = o(200, m(responseBody))
	_, _ = c.Responses.New(bg, resp)
	spans++
	c = o(200, m(responseStream))
	rs := c.Responses.NewStreaming(bg, resp)
	for rs.Next() {
	}
	spans++
	c = o(200, embeddingBody)
	_, _ = c.Embeddings.New(bg, openai.EmbeddingNewParams{Model: "e", Input: openai.EmbeddingNewParamsInputUnion{OfString: openai.String(marker)}})
	spans++
	ac := a(200, m(messageBody))
	_, _ = ac.Messages.New(bg, msg)
	spans++
	ac = a(200, m(messageStream))
	ms := ac.Messages.NewStreaming(bg, msg)
	for ms.Next() {
	}
	spans++
	ac = a(400, `{"type":"error","error":{"type":"invalid_request_error","message":"`+marker+`"}}`)
	_, _ = ac.Messages.New(bg, msg)
	spans++
	_, call := logtideai.StartCall(bg, logtideai.CallInfo{
		Operation: "execute_tool", ToolName: "get_order", ToolArguments: marker,
		InputMessages: []logtideai.Message{{Role: "user", Parts: []logtideai.Part{{Type: "text", Content: marker}}}},
	})
	call.RecordResponse(logtideai.Response{ToolResult: marker})
	call.RecordError(errors.New(marker))
	call.End()
	spans++

	if err := tp.Shutdown(bg); err != nil {
		t.Fatal(err)
	}
	flush()
	sink.mu.Lock()
	defer sink.mu.Unlock()
	export := sink.body.String()
	if !strings.Contains(export, "/v1/otlp/traces") || !strings.Contains(export, "gen_ai.operation.name") {
		t.Fatal("nothing exported")
	}
	if got := strings.Count(export, "gen_ai.operation.name"); got != spans {
		t.Errorf("%d spans exported, want %d", got, spans)
	}
	if i := strings.Index(export, marker); i >= 0 {
		t.Errorf("content exported: %q", export[max(0, i-200):i+40])
	}
}

func TestContentOn(t *testing.T) {
	on := logtideai.Options{CaptureContent: true}
	decode := func(t *testing.T, v any) string {
		t.Helper()
		s, _ := v.(string)
		var x any
		if err := json.Unmarshal([]byte(s), &x); err != nil {
			t.Fatalf("invalid json %q", s)
		}
		out, _ := json.Marshal(x)
		return string(out)
	}
	has := func(t *testing.T, s string, parts ...string) {
		t.Helper()
		for _, p := range parts {
			if !strings.Contains(s, p) {
				t.Errorf("%s missing from %s", p, s)
			}
		}
	}
	hasNot := func(t *testing.T, s string, parts ...string) {
		t.Helper()
		for _, p := range parts {
			if strings.Contains(s, p) {
				t.Errorf("%s present in %s", p, s)
			}
		}
	}

	t.Run("chat", func(t *testing.T) {
		rec := record(t)
		c := oai(serve(t, reply(200, chatBody)), on)
		params := openai.ChatCompletionNewParams{Model: "gpt-4o", Messages: []openai.ChatCompletionMessageParamUnion{
			openai.SystemMessage("be brief"),
			openai.UserMessage([]openai.ChatCompletionContentPartUnionParam{
				openai.TextContentPart("look at https://host.example/TEXT"),
				openai.ImageContentPart(openai.ChatCompletionContentPartImageImageURLParam{URL: "data:image/png;base64,iVBORw0KGgo="}),
				openai.ImageContentPart(openai.ChatCompletionContentPartImageImageURLParam{URL: "https://host.example/LEAK"}),
			}),
			openai.ToolMessage(`{"file_url":"https://host.example/LEAK","photo":"data:image/jpeg;base64,/9j/4AAQ","total":3}`, "call_0"),
		}}
		if _, err := c.Chat.Completions.New(bg, params); err != nil {
			t.Fatal(err)
		}
		a := attrs(one(t, rec))
		in := decode(t, a["gen_ai.input.messages"])
		has(t, in, `"be brief"`, `look at https://host.example/TEXT`, `"mime_type":"image/png"`, `"size":8`, `"type":"uri"`, `tool_call_response`, `total`, `image/jpeg`)
		hasNot(t, in, "LEAK", "iVBOR", "/9j/")
		has(t, decode(t, a["gen_ai.output.messages"]), `"ANSWER"`, `"name":"get_order"`, `"arguments":{"id":"ARG"}`, `"finish_reason":"tool_calls"`)
	})
	t.Run("responses", func(t *testing.T) {
		rec := record(t)
		c := oai(serve(t, reply(200, responseBody)), on)
		params := responses.ResponseNewParams{
			Model: shared.ResponsesModel("gpt-4o"), Instructions: openai.String("be brief"),
			Input: responses.ResponseNewParamsInputUnion{OfInputItemList: responses.ResponseInputParam{
				responses.ResponseInputItemParamOfMessage("question", responses.EasyInputMessageRoleUser),
				responses.ResponseInputItemParamOfFunctionCallOutput("see https://host.example/TEXT"),
				responses.ResponseInputItemParamOfFunctionCallOutput(responses.ResponseFunctionCallOutputItemListParam{
					{OfInputImage: &responses.ResponseInputImageContentParam{ImageURL: openai.String("https://host.example/LEAK")}},
					{OfInputFile: &responses.ResponseInputFileContentParam{FileURL: openai.String("https://host.example/LEAK")}},
				}),
			}},
		}
		if _, err := c.Responses.New(bg, params); err != nil {
			t.Fatal(err)
		}
		a := attrs(one(t, rec))
		has(t, decode(t, a["gen_ai.system_instructions"]), `"be brief"`)
		in := decode(t, a["gen_ai.input.messages"])
		has(t, in, `"question"`, `tool_call_response`, `see https://host.example/TEXT`, `"type":"uri"`)
		hasNot(t, in, "LEAK")
		has(t, decode(t, a["gen_ai.output.messages"]), `"ANSWER"`, `"arguments":{"id":"ARG"}`)
	})
	t.Run("messages with files inside tool results", func(t *testing.T) {
		rec := record(t)
		c := ant(serve(t, reply(200, messageBody)), on)
		params := msgParams("question")
		params.System = []anthropic.TextBlockParam{{Text: "be brief"}}
		params.Messages = append(params.Messages, anthropic.NewUserMessage(anthropic.ContentBlockParamUnion{
			OfToolResult: &anthropic.ToolResultBlockParam{ToolUseID: "tu_0", Content: []anthropic.ToolResultBlockParamContentUnion{
				{OfImage: &anthropic.ImageBlockParam{Source: anthropic.ImageBlockParamSourceUnion{OfBase64: &anthropic.Base64ImageSourceParam{Data: "iVBORw0KGgo=", MediaType: "image/png"}}}},
				{OfImage: &anthropic.ImageBlockParam{Source: anthropic.ImageBlockParamSourceUnion{OfURL: &anthropic.URLImageSourceParam{URL: "https://host.example/LEAK"}}}},
				{OfDocument: &anthropic.DocumentBlockParam{Source: anthropic.DocumentBlockParamSourceUnion{OfURL: &anthropic.URLPDFSourceParam{URL: "https://host.example/LEAK"}}}},
			}},
		}))
		if _, err := c.Messages.New(bg, params); err != nil {
			t.Fatal(err)
		}
		a := attrs(one(t, rec))
		has(t, decode(t, a["gen_ai.system_instructions"]), `"be brief"`)
		in := decode(t, a["gen_ai.input.messages"])
		has(t, in, `"question"`, `"mime_type":"image/png"`, `"size":8`, `"modality":"document"`)
		hasNot(t, in, "LEAK", "iVBOR")
		has(t, decode(t, a["gen_ai.output.messages"]), `"ANSWER"`, `"arguments":{"id":"ARG"}`)
	})
}

// echo answers with the model it was asked for.
func echo(w http.ResponseWriter, r *http.Request) {
	var body struct{ Model string }
	_ = json.NewDecoder(r.Body).Decode(&body)
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, strings.Replace(chatBody, "gpt-4o-2024", body.Model, 1))
}

func TestConversation(t *testing.T) {
	t.Run("concurrent", func(t *testing.T) {
		rec := record(t)
		c := oai(serve(t, echo), logtideai.Options{ConversationID: "from-option"})
		var wg sync.WaitGroup
		for i := range 40 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				params := chatParams("x")
				params.Model = shared.ChatModel(strconv.Itoa(i))
				ctx := bg
				if i%4 != 0 {
					ctx = logtideai.WithConversation(bg, "conv-"+strconv.Itoa(i))
				}
				if _, err := c.Chat.Completions.New(ctx, params); err != nil {
					t.Error(err)
				}
			}()
		}
		wg.Wait()
		for _, s := range ended(t, rec, 40) {
			a := attrs(s)
			i, _ := strconv.Atoi(a["gen_ai.request.model"].(string))
			wanted := "conv-" + strconv.Itoa(i)
			if i%4 == 0 {
				wanted = "from-option"
			}
			if a["gen_ai.conversation.id"] != wanted || a["gen_ai.response.model"] != a["gen_ai.request.model"] {
				t.Errorf("call %d: %v", i, a)
			}
		}
	})
	t.Run("from the request", func(t *testing.T) {
		rec := record(t)
		url := serve(t, reply(200, responseBody))
		c := oai(url, logtideai.Options{})
		params := responseParams("x")
		params.Conversation = responses.ResponseNewParamsConversationUnion{OfString: openai.String("conv_api")}
		_, _ = c.Responses.New(bg, params)
		_, _ = c.Responses.New(logtideai.WithConversation(bg, "mine"), params)
		s := ended(t, rec, 2)
		want(t, s[0], map[string]any{"gen_ai.conversation.id": "conv_api"})
		want(t, s[1], map[string]any{"gen_ai.conversation.id": "mine"})
	})
	t.Run("parent", func(t *testing.T) {
		rec := record(t)
		c := oai(serve(t, reply(200, chatStream)), logtideai.Options{})
		ctx, parent := otel.Tracer("app").Start(bg, "request")
		st := c.Chat.Completions.NewStreaming(ctx, chatParams("x"))
		parent.End()
		for st.Next() {
		}
		for _, s := range rec.Ended() {
			if s.Name() == "chat gpt-4o" && s.Parent().SpanID() != parent.SpanContext().SpanID() {
				t.Error("parent lost")
			}
		}
		if len(rec.Ended()) != 2 {
			t.Error(len(rec.Ended()))
		}
	})
}

func TestNotInitialised(t *testing.T) {
	otel.SetTracerProvider(noop.NewTracerProvider())
	c := oai(serve(t, reply(200, chatBody)), logtideai.Options{CaptureContent: true})
	params := chatParams("x")
	before, _ := json.Marshal(params)
	res, err := c.Chat.Completions.New(bg, params)
	after, _ := json.Marshal(params)
	if err != nil || res.RawJSON() != chatBody || string(before) != string(after) {
		t.Fatal(err)
	}
	var raw *http.Response
	req, _ := http.NewRequest(http.MethodPost, "http://x/v1/chat/completions", strings.NewReader("{}"))
	req.GetBody = func() (io.ReadCloser, error) { t.Fatal("request read without an SDK"); return nil, nil }
	body := io.NopCloser(strings.NewReader("{}"))
	raw, _ = logtideai.OpenAI(logtideai.Options{})(req, func(r *http.Request) (*http.Response, error) {
		if r != req {
			t.Error("request replaced")
		}
		return &http.Response{StatusCode: 200, Body: body}, nil
	})
	if raw.Body != body {
		t.Error("response body wrapped")
	}
}

// failing panics where told to.
type failing struct {
	trace.TracerProvider
	where string
}

func (f failing) Tracer(name string, o ...trace.TracerOption) trace.Tracer {
	if f.where == "tracer" {
		panic("boom")
	}
	return failingTracer{f.TracerProvider.Tracer(name, o...), f.where}
}

type failingTracer struct {
	trace.Tracer
	where string
}

func (f failingTracer) Start(ctx context.Context, name string, o ...trace.SpanStartOption) (context.Context, trace.Span) {
	if f.where == "start" {
		panic("boom")
	}
	ctx, span := f.Tracer.Start(ctx, name, o...)
	return ctx, failingSpan{span, f.where}
}

type failingSpan struct {
	trace.Span
	where string
}

func (f failingSpan) SetAttributes(kv ...attribute.KeyValue) {
	if f.where == "attributes" {
		panic("boom")
	}
	f.Span.SetAttributes(kv...)
}

func (f failingSpan) SetName(n string) {
	if f.where == "attributes" {
		panic("boom")
	}
	f.Span.SetName(n)
}

func (f failingSpan) End(o ...trace.SpanEndOption) {
	if f.where == "end" {
		panic("boom")
	}
	f.Span.End(o...)
}

func TestHelperFailureLeavesTheCallAlone(t *testing.T) {
	for _, where := range []string{"tracer", "start", "attributes", "end"} {
		t.Run(where, func(t *testing.T) {
			o := logtideai.Options{CaptureContent: true, TracerProvider: failing{sdktrace.NewTracerProvider(), where}}
			c := oai(serve(t, reply(200, chatBody)), o)
			res, err := c.Chat.Completions.New(bg, chatParams("x"))
			if err != nil || res.RawJSON() != chatBody {
				t.Fatal(err)
			}
			s := oai(serve(t, reply(200, chatStream)), o)
			st := s.Chat.Completions.NewStreaming(bg, chatParams("x"))
			drain(t, st, nil)
			e := oai(serve(t, reply(400, badRequest)), o)
			var apiErr *openai.Error
			if _, err := e.Chat.Completions.New(bg, chatParams("x")); !errors.As(err, &apiErr) {
				t.Fatal(err)
			}
		})
	}
	t.Run("answer that cannot be read", func(t *testing.T) {
		rec := record(t)
		c := oai(serve(t, reply(200, `{"choices":"nonsense","usage":[1]`)), logtideai.Options{CaptureContent: true})
		if _, err := c.Chat.Completions.New(bg, chatParams("x")); err == nil {
			t.Fatal("the client accepts broken json")
		}
		one(t, rec)
	})
}

// weather is a tool of the Anthropic tool runner.
type weather struct{}

func (weather) Name() string        { return "get_weather" }
func (weather) Description() string { return "weather" }
func (weather) InputSchema() anthropic.BetaToolInputSchemaParam {
	return anthropic.BetaToolInputSchemaParam{Properties: map[string]any{"city": map[string]any{"type": "string"}}}
}
func (weather) Execute(context.Context, json.RawMessage) ([]anthropic.BetaToolResultBlockParamContentUnion, error) {
	return []anthropic.BetaToolResultBlockParamContentUnion{{OfText: &anthropic.BetaTextBlockParam{Text: "sunny"}}}, nil
}

// toolLoop asks for the tool once and then answers, or fails the second time.
func toolLoop(t *testing.T, streaming, fail bool) string {
	n := 0
	return serve(t, func(w http.ResponseWriter, r *http.Request) {
		n++
		body := `{"id":"msg_1","type":"message","role":"assistant","model":"claude-x-1","content":[{"type":"tool_use","id":"tu_1","name":"get_weather","input":{"city":"x"}}],"stop_reason":"tool_use","usage":{"input_tokens":1,"output_tokens":2}}`
		stop := "tool_use"
		if n > 1 {
			if fail {
				reply(500, `{"type":"error","error":{"type":"api_error","message":"no"}}`)(w, r)
				return
			}
			body = `{"id":"msg_2","type":"message","role":"assistant","model":"claude-x-1","content":[{"type":"text","text":"done"}],"stop_reason":"end_turn","usage":{"input_tokens":3,"output_tokens":4}}`
			stop = "end_turn"
		}
		if streaming {
			events := messageSSE("done", stop)
			body = sse(events...)
			body = strings.Replace(body, `"name":"get_order"`, `"name":"get_weather"`, 1)
			if n > 1 {
				body = sse(append(events[:8:8], events[14:]...)...)
			}
		}
		reply(200, body)(w, r)
	})
}

// Every lazy helper records one ended span for each request it sends, with
// the conversation and the parent of the context it was run with.
func TestToolRunners(t *testing.T) {
	params := anthropic.BetaToolRunnerParams{BetaMessageNewParams: betaParams("x")}
	tools := []anthropic.BetaTool{weather{}}
	type run func(ctx context.Context, c anthropic.Client) error
	runners := map[string]struct {
		streaming bool
		run       run
	}{
		"RunToCompletion": {false, func(ctx context.Context, c anthropic.Client) error {
			_, err := c.Beta.Messages.NewToolRunner(tools, params).RunToCompletion(ctx)
			return err
		}},
		"NextMessage": {false, func(ctx context.Context, c anthropic.Client) error {
			r := c.Beta.Messages.NewToolRunner(tools, params)
			for {
				m, err := r.NextMessage(ctx)
				if m == nil || err != nil {
					return err
				}
			}
		}},
		"All": {false, func(ctx context.Context, c anthropic.Client) error {
			for _, err := range c.Beta.Messages.NewToolRunner(tools, params).All(ctx) {
				if err != nil {
					return err
				}
			}
			return nil
		}},
		"NextStreaming": {true, func(ctx context.Context, c anthropic.Client) error {
			r := c.Beta.Messages.NewToolRunnerStreaming(tools, params)
			for !r.IsCompleted() {
				for _, err := range r.NextStreaming(ctx) {
					if err != nil {
						return err
					}
				}
			}
			return r.Err()
		}},
		"AllStreaming": {true, func(ctx context.Context, c anthropic.Client) error {
			for events, err := range c.Beta.Messages.NewToolRunnerStreaming(tools, params).AllStreaming(ctx) {
				if err != nil {
					return err
				}
				for _, err := range events {
					if err != nil {
						return err
					}
				}
			}
			return nil
		}},
	}
	for name, tc := range runners {
		for _, fail := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/fail=%v", name, fail), func(t *testing.T) {
				rec := record(t)
				c := ant(toolLoop(t, tc.streaming, fail), logtideai.Options{})
				ctx, parent := otel.Tracer("app").Start(logtideai.WithConversation(bg, "loop"), "request")
				if err := tc.run(ctx, c); (err != nil) != fail {
					t.Fatalf("error %v", err)
				}
				parent.End()
				spans := ended(t, rec, 3)[:2]
				for _, s := range spans {
					want(t, s, map[string]any{"gen_ai.conversation.id": "loop"})
					if s.Parent().SpanID() != parent.SpanContext().SpanID() {
						t.Errorf("%s: parent lost", s.Name())
					}
				}
				ok(t, spans[0])
				if fail {
					failed(t, spans[1], "*apierror.Error")
				} else {
					ok(t, spans[1])
					want(t, spans[1], map[string]any{"gen_ai.response.finish_reasons": []string{"end_turn"}})
				}
			})
		}
	}
}

// The client's own spans are on by default and would count every call twice:
// this is why the README turns them off.
func TestAnthropicOwnSpans(t *testing.T) {
	rec := record(t)
	url := serve(t, reply(200, messageBody))
	c := anthropic.NewClient(aoption.WithBaseURL(url), aoption.WithAPIKey("k"),
		aoption.WithMiddleware(logtideai.Anthropic(logtideai.Options{})))
	if _, err := c.Messages.New(bg, msgParams("x")); err != nil {
		t.Fatal(err)
	}
	if n := len(rec.Ended()); n != 2 {
		t.Errorf("%d spans: the advice about option.WithoutOpenTelemetry needs a new look", n)
	}
}

// The same middleware fits the first major version of the OpenAI client.
func TestOpenAIV1(t *testing.T) {
	rec := record(t)
	url := serve(t, reply(200, chatBody))
	c := openai1.NewClient(option1.WithBaseURL(url+"/v1/"), option1.WithAPIKey("k"),
		option1.WithMiddleware(logtideai.OpenAI(logtideai.Options{})))
	if _, err := c.Chat.Completions.New(bg, openai1.ChatCompletionNewParams{
		Model: "gpt-4o", Messages: []openai1.ChatCompletionMessageParamUnion{openai1.UserMessage("x")},
	}); err != nil {
		t.Fatal(err)
	}
	want(t, one(t, rec), chatAttrs)
}

// The same for the stream helpers, including the beta responses of the OpenAI client.
func TestStreamHelpers(t *testing.T) {
	ctx := logtideai.WithConversation(bg, "lazy")
	helpers := map[string]struct {
		body string
		open func(ctx context.Context, url string) stream
	}{
		"chat": {chatStream, func(ctx context.Context, u string) stream {
			c := oai(u, logtideai.Options{})
			return c.Chat.Completions.NewStreaming(ctx, chatParams("x"))
		}},
		"responses": {responseStream, func(ctx context.Context, u string) stream {
			c := oai(u, logtideai.Options{})
			return c.Responses.NewStreaming(ctx, responseParams("x"))
		}},
		"beta responses": {responseStream, func(ctx context.Context, u string) stream {
			c := oai(u, logtideai.Options{})
			return c.Beta.Responses.NewStreaming(ctx, openai.BetaResponseNewParams{Model: "gpt-4o"})
		}},
		"messages": {messageStream, func(ctx context.Context, u string) stream {
			c := ant(u, logtideai.Options{})
			return c.Messages.NewStreaming(ctx, msgParams("x"))
		}},
		"beta messages": {messageStream, func(ctx context.Context, u string) stream {
			c := ant(u, logtideai.Options{})
			return c.Beta.Messages.NewStreaming(ctx, betaParams("x"))
		}},
	}
	for name, h := range helpers {
		t.Run(name, func(t *testing.T) {
			rec := record(t)
			st := h.open(ctx, serve(t, reply(200, h.body)))
			drain(t, st, nil)
			s := one(t, rec)
			ok(t, s)
			want(t, s, map[string]any{"gen_ai.conversation.id": "lazy"})
		})
		t.Run(name+" refused", func(t *testing.T) {
			rec := record(t)
			st := h.open(ctx, serve(t, reply(400, badRequest)))
			for st.Next() {
			}
			if st.Err() == nil {
				t.Fatal("no error")
			}
			s := one(t, rec)
			failed(t, s, "*apierror.Error")
			want(t, s, map[string]any{"gen_ai.conversation.id": "lazy"})
		})
	}
}

// A whole answer followed by a dropped connection makes the Anthropic client try
// again: the attempt that failed must not be billed.
func TestFailedAttemptHasNoTokens(t *testing.T) {
	n := 0
	url := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if n++; n > 1 {
			reply(200, messageBody)(w, r)
			return
		}
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("retry-after-ms", "1")
		_, _ = io.WriteString(w, messageBody)
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	})
	rec := record(t)
	c := ant(url, logtideai.Options{CaptureContent: true}, aoption.WithMaxRetries(2))
	if _, err := c.Messages.New(bg, msgParams("x")); err != nil {
		t.Fatal(err)
	}
	s := ended(t, rec, 2)
	failed(t, s[0], "")
	want(t, s[0], map[string]any{
		"gen_ai.usage.input_tokens": nil, "gen_ai.usage.output_tokens": nil,
		"gen_ai.usage.cache_read.input_tokens": nil, "gen_ai.usage.cache_write.input_tokens": nil,
		"gen_ai.output.messages": nil,
	})
	want(t, s[1], messageAttrs)
	want(t, s[1], map[string]any{"http.request.resend_count": 1})
}

// The third attempt says it is the second resend.
func TestResendCount(t *testing.T) {
	rec := record(t)
	c := oai(serve(t, reply(503, badRequest)), logtideai.Options{}, ooption.WithMaxRetries(2))
	_, _ = c.Chat.Completions.New(bg, chatParams("x"))
	for i, s := range ended(t, rec, 3) {
		var count any
		if i > 0 {
			count = i
		}
		want(t, s, map[string]any{"http.request.resend_count": count, "gen_ai.usage.input_tokens": nil, "gen_ai.usage.output_tokens": nil})
	}
}
