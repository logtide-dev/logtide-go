package clienttest

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/anthropics/anthropic-sdk-go"
	aoption "github.com/anthropics/anthropic-sdk-go/option"
	"github.com/openai/openai-go/v3"
	ooption "github.com/openai/openai-go/v3/option"
	"github.com/openai/openai-go/v3/responses"
	"go.opentelemetry.io/otel/trace"

	"github.com/logtide-dev/logtide-sdk-go/integrations/logtideai"
)

func responseParams(prompt string) responses.ResponseNewParams {
	return responses.ResponseNewParams{Model: "gpt-4o", Input: responses.ResponseNewParamsInputUnion{OfString: openai.String(prompt)}}
}

var chatAttrs = map[string]any{
	"gen_ai.operation.name": "chat", "gen_ai.provider.name": "openai",
	"gen_ai.request.model": "gpt-4o", "gen_ai.response.model": "gpt-4o-2024",
	"gen_ai.response.id": "chatcmpl-1", "gen_ai.response.finish_reasons": []string{"tool_calls"},
	"gen_ai.usage.input_tokens": 100, "gen_ai.usage.output_tokens": 7,
	"gen_ai.usage.cache_read.input_tokens": 40, "gen_ai.usage.cache_write.input_tokens": nil, "gen_ai.usage.cache_creation.input_tokens": nil,
	"gen_ai.input.messages": nil, "gen_ai.output.messages": nil, "gen_ai.conversation.id": nil,
}

var responseAttrs = map[string]any{
	"gen_ai.operation.name": "chat", "gen_ai.response.id": "resp_1", "gen_ai.response.model": "gpt-4o-2024",
	"gen_ai.response.finish_reasons": []string{"completed"},
	"gen_ai.usage.input_tokens":      50, "gen_ai.usage.output_tokens": 5, "gen_ai.usage.cache_read.input_tokens": 20,
}

// Anthropic counts cached tokens apart, so 10 + 30 + 5.
var messageAttrs = map[string]any{
	"gen_ai.operation.name": "chat", "gen_ai.provider.name": "anthropic",
	"gen_ai.request.model": "claude-x", "gen_ai.response.model": "claude-x-1",
	"gen_ai.response.id": "msg_1", "gen_ai.response.finish_reasons": []string{"tool_use"},
	"gen_ai.usage.input_tokens": 45, "gen_ai.usage.output_tokens": 9,
	"gen_ai.usage.cache_read.input_tokens": 30, "gen_ai.usage.cache_write.input_tokens": 5, "gen_ai.usage.cache_creation.input_tokens": nil,
}

func TestPlainCalls(t *testing.T) {
	t.Run("chat", func(t *testing.T) {
		rec := record(t)
		c := oai(serve(t, reply(200, chatBody)), logtideai.Options{})
		res, err := c.Chat.Completions.New(bg, chatParams("hi"))
		if err != nil || res.RawJSON() != chatBody {
			t.Fatalf("result changed: %v %s", err, res.RawJSON())
		}
		s := one(t, rec)
		ok(t, s)
		want(t, s, chatAttrs)
		if s.Name() != "chat gpt-4o" || s.SpanKind() != trace.SpanKindClient {
			t.Errorf("name %q kind %v", s.Name(), s.SpanKind())
		}
	})
	t.Run("responses", func(t *testing.T) {
		rec := record(t)
		c := oai(serve(t, reply(200, responseBody)), logtideai.Options{Provider: "groq"})
		if _, err := c.Responses.New(bg, responseParams("hi")); err != nil {
			t.Fatal(err)
		}
		s := one(t, rec)
		want(t, s, responseAttrs)
		want(t, s, map[string]any{"gen_ai.provider.name": "groq"})
	})
	t.Run("messages", func(t *testing.T) {
		rec := record(t)
		c := ant(serve(t, reply(200, messageBody)), logtideai.Options{})
		res, err := c.Messages.New(bg, msgParams("hi"))
		if err != nil || res.RawJSON() != messageBody {
			t.Fatalf("result changed: %v", err)
		}
		s := one(t, rec)
		ok(t, s)
		want(t, s, messageAttrs)
	})
	t.Run("beta messages", func(t *testing.T) {
		rec := record(t)
		c := ant(serve(t, reply(200, messageBody)), logtideai.Options{})
		if _, err := c.Beta.Messages.New(bg, betaParams("hi")); err != nil {
			t.Fatal(err)
		}
		want(t, one(t, rec), messageAttrs)
	})
	t.Run("raw response", func(t *testing.T) {
		rec := record(t)
		c := oai(serve(t, reply(200, chatBody)), logtideai.Options{})
		var raw *http.Response
		if _, err := c.Chat.Completions.New(bg, chatParams("hi"), ooption.WithResponseBodyInto(&raw)); err != nil {
			t.Fatal(err)
		}
		if len(rec.Ended()) != 0 {
			t.Fatal("ended before the caller read the body")
		}
		body, err := io.ReadAll(raw.Body)
		_ = raw.Body.Close()
		if err != nil || string(body) != chatBody {
			t.Fatalf("body changed: %v %s", err, body)
		}
		want(t, one(t, rec), chatAttrs)
	})
	t.Run("other endpoints are left alone", func(t *testing.T) {
		rec := record(t)
		url := serve(t, reply(200, `{"input_tokens":3}`))
		c := ant(url, logtideai.Options{})
		if _, err := c.Messages.CountTokens(bg, anthropic.MessageCountTokensParams{Model: "claude-x", Messages: msgParams("x").Messages}); err != nil {
			t.Fatal(err)
		}
		o := oai(url, logtideai.Options{})
		_, _ = o.Models.List(bg)
		ended(t, rec, 0)
	})
	t.Run("installed twice records once", func(t *testing.T) {
		rec := record(t)
		c := oai(serve(t, reply(200, chatBody)), logtideai.Options{})
		if _, err := c.Chat.Completions.New(bg, chatParams("hi"), ooption.WithMiddleware(logtideai.OpenAI(logtideai.Options{}))); err != nil {
			t.Fatal(err)
		}
		one(t, rec)
	})
}

func TestEmbeddings(t *testing.T) {
	rec := record(t)
	c := oai(serve(t, reply(200, embeddingBody)), logtideai.Options{CaptureContent: true})
	res, err := c.Embeddings.New(bg, openai.EmbeddingNewParams{
		Model: "text-embedding-3-small", Input: openai.EmbeddingNewParamsInputUnion{OfString: openai.String("MARKER")},
	})
	if err != nil || len(res.Data) != 1 {
		t.Fatalf("%v %v", err, res)
	}
	s := one(t, rec)
	want(t, s, map[string]any{
		"gen_ai.operation.name": "embeddings", "gen_ai.request.model": "text-embedding-3-small",
		"gen_ai.response.model": "text-embedding-3-small", "gen_ai.usage.input_tokens": 8,
		"gen_ai.usage.output_tokens": nil, "gen_ai.input.messages": nil, "gen_ai.output.messages": nil,
	})
	if s.Name() != "embeddings text-embedding-3-small" || strings.Contains(dump(s), "MARKER") {
		t.Errorf("%s", dump(s))
	}
}

// A huge embeddings answer is not held in memory, usage is still found.
func TestLargeEmbeddings(t *testing.T) {
	rec := record(t)
	body := `{"object":"list","data":[{"object":"embedding","index":0,"embedding":[` +
		strings.Repeat("0.125,", 2_000_000) + `0]}],"model":"text-embedding-3-large","usage":{"prompt_tokens":9,"total_tokens":9}}`
	c := oai(serve(t, reply(200, body)), logtideai.Options{})
	res, err := c.Embeddings.New(bg, openai.EmbeddingNewParams{Model: "text-embedding-3-large"})
	if err != nil || len(res.Data[0].Embedding) != 2_000_001 {
		t.Fatal(err)
	}
	want(t, one(t, rec), map[string]any{"gen_ai.response.model": "text-embedding-3-large", "gen_ai.usage.input_tokens": 9})
}

const badRequest = `{"error":{"type":"invalid_request_error","code":"bad","message":"your prompt MARKER was refused"}}`

func TestProviderError(t *testing.T) {
	t.Run("openai", func(t *testing.T) {
		rec := record(t)
		url := serve(t, reply(400, badRequest))
		plain := openai.NewClient(ooption.WithBaseURL(url+"/v1/"), ooption.WithAPIKey("k"))
		_, without := plain.Chat.Completions.New(bg, chatParams("x"))
		c := oai(url, logtideai.Options{})
		_, err := c.Chat.Completions.New(bg, chatParams("x"))
		var apiErr *openai.Error
		if !errors.As(err, &apiErr) || apiErr.StatusCode != 400 || err.Error() != without.Error() {
			t.Fatalf("error changed: %v", err)
		}
		s := one(t, rec)
		failed(t, s, "*apierror.Error")
		want(t, s, map[string]any{"http.response.status_code": 400, "gen_ai.request.model": "gpt-4o"})
	})
	t.Run("anthropic", func(t *testing.T) {
		rec := record(t)
		c := ant(serve(t, reply(529, `{"type":"error","error":{"type":"overloaded_error","message":"MARKER"}}`)), logtideai.Options{})
		_, err := c.Messages.New(bg, msgParams("x"))
		var apiErr *anthropic.Error
		if !errors.As(err, &apiErr) || apiErr.StatusCode != 529 || !strings.Contains(err.Error(), "MARKER") {
			t.Fatalf("error changed: %v", err)
		}
		s := one(t, rec)
		failed(t, s, "*apierror.Error")
		want(t, s, map[string]any{"http.response.status_code": 529})
		if strings.Contains(dump(s), "MARKER") {
			t.Error(dump(s))
		}
	})
	t.Run("message with content on", func(t *testing.T) {
		rec := record(t)
		c := oai(serve(t, reply(400, badRequest)), logtideai.Options{CaptureContent: true})
		_, err := c.Chat.Completions.New(bg, chatParams("x"))
		var apiErr *openai.Error
		if !errors.As(err, &apiErr) || !strings.Contains(apiErr.Message, "MARKER") {
			t.Fatalf("error changed: %v", err)
		}
		s := one(t, rec)
		failed(t, s, "*apierror.Error")
		if s.Status().Description != "your prompt MARKER was refused" {
			t.Errorf("status %v", s.Status())
		}
	})
	t.Run("streaming", func(t *testing.T) {
		rec := record(t)
		c := oai(serve(t, reply(400, badRequest)), logtideai.Options{})
		st := c.Chat.Completions.NewStreaming(bg, chatParams("x"))
		for st.Next() {
		}
		var apiErr *openai.Error
		if !errors.As(st.Err(), &apiErr) {
			t.Fatal(st.Err())
		}
		failed(t, one(t, rec), "*apierror.Error")
	})
	t.Run("connection refused", func(t *testing.T) {
		rec := record(t)
		c := oai("http://127.0.0.1:1", logtideai.Options{})
		if _, err := c.Chat.Completions.New(bg, chatParams("x")); err == nil {
			t.Fatal("no error")
		}
		failed(t, one(t, rec), "")
	})
	t.Run("failure inside a successful response", func(t *testing.T) {
		rec := record(t)
		c := oai(serve(t, reply(200, `{"id":"resp_1","status":"failed","error":{"code":"server_error","message":"MARKER"},"output":[]}`)), logtideai.Options{})
		if _, err := c.Responses.New(bg, responseParams("x")); err != nil {
			t.Fatal(err)
		}
		s := one(t, rec)
		failed(t, s, "server_error")
		if strings.Contains(dump(s), "MARKER") {
			t.Error(dump(s))
		}
	})
}

// One span for each request the client really sends.
func TestRetries(t *testing.T) {
	flaky := func(failures int) http.HandlerFunc {
		n := 0
		return func(w http.ResponseWriter, r *http.Request) {
			if n++; n <= failures {
				reply(429, badRequest)(w, r)
				return
			}
			reply(200, chatBody)(w, r)
		}
	}
	for _, capture := range []bool{false, true} {
		rec := record(t)
		c := oai(serve(t, flaky(1)), logtideai.Options{CaptureContent: capture}, ooption.WithMaxRetries(2))
		res, err := c.Chat.Completions.New(bg, chatParams("x"))
		if err != nil || res.RawJSON() != chatBody {
			t.Fatal(err)
		}
		s := ended(t, rec, 2)
		failed(t, s[0], "*apierror.Error")
		want(t, s[0], map[string]any{"http.response.status_code": 429, "http.request.resend_count": nil, "gen_ai.usage.input_tokens": nil})
		ok(t, s[1])
		want(t, s[1], chatAttrs2(capture))
		want(t, s[1], map[string]any{"http.request.resend_count": 1})
	}

	rec := record(t)
	a := ant(serve(t, reply(500, badRequest)), logtideai.Options{}, aoption.WithMaxRetries(2))
	if _, err := a.Messages.New(bg, msgParams("x")); err == nil {
		t.Fatal("no error")
	}
	for _, s := range ended(t, rec, 3) {
		failed(t, s, "*apierror.Error")
	}
}

func chatAttrs2(capture bool) map[string]any {
	m := map[string]any{"gen_ai.usage.input_tokens": 100, "gen_ai.response.id": "chatcmpl-1"}
	if !capture {
		m["gen_ai.output.messages"] = nil
	}
	return m
}
