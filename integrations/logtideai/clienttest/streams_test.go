package clienttest

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go"
	ooption "github.com/openai/openai-go/v3/option"

	"github.com/logtide-dev/logtide-sdk-go/integrations/logtideai"
)

// A02. The server sends the last events only once the client has seen the first
// one, so a helper that buffered would hang here.
func gated(t *testing.T, body string, first int) (string, chan struct{}) {
	t.Helper()
	gate := make(chan struct{})
	events := strings.SplitAfter(body, "\n\n")
	url := serve(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, strings.Join(events[:first], ""))
		w.(http.Flusher).Flush()
		select {
		case <-gate:
		case <-r.Context().Done():
			return
		case <-time.After(5 * time.Second):
			return
		}
		_, _ = io.WriteString(w, strings.Join(events[first:], ""))
	})
	return url, gate
}

type stream interface {
	Next() bool
	Err() error
	Close() error
}

func drain(t *testing.T, st stream, gate chan struct{}) int {
	t.Helper()
	n := 0
	for st.Next() {
		if n++; n == 1 && gate != nil {
			close(gate)
		}
	}
	if err := st.Err(); err != nil {
		t.Fatal(err)
	}
	_ = st.Close()
	return n
}

func TestStreamsToTheEnd(t *testing.T) {
	cases := []struct {
		name, body string
		events     int
		attrs      map[string]any
		open       func(url string) stream
	}{
		{"chat", chatStream, 4, chatAttrs, func(u string) stream {
			c := oai(u, logtideai.Options{})
			return c.Chat.Completions.NewStreaming(bg, chatParams("hi"))
		}},
		{"responses", responseStream, 4, responseAttrs, func(u string) stream {
			c := oai(u, logtideai.Options{})
			return c.Responses.NewStreaming(bg, responseParams("hi"))
		}},
		{"messages", messageStream, 9, messageAttrs, func(u string) stream {
			c := ant(u, logtideai.Options{})
			return c.Messages.NewStreaming(bg, msgParams("hi"))
		}},
		{"beta messages", messageStream, 9, messageAttrs, func(u string) stream {
			c := ant(u, logtideai.Options{})
			return c.Beta.Messages.NewStreaming(bg, betaParams("hi"))
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := record(t)
			url, gate := gated(t, tc.body, 1)
			if n := drain(t, tc.open(url), gate); n != tc.events {
				t.Errorf("%d events, want %d", n, tc.events)
			}
			s := one(t, rec)
			ok(t, s)
			want(t, s, tc.attrs)
		})
	}
}

// A06, A09 on streams: the pieces are put back together.
func TestStreamContent(t *testing.T) {
	const tool = `{"type":"tool_call","id":"%","name":"get_order","arguments":{"id":"ARG"}}`
	answer := func(id, reason string) string {
		return `[{"role":"assistant","parts":[{"type":"text","content":"ANSWER"},` +
			strings.Replace(tool, "%", id, 1) + `],"finish_reason":"` + reason + `"}]`
	}
	check := func(t *testing.T, got any, wanted string) {
		t.Helper()
		var a, b any
		s, _ := got.(string)
		_ = json.Unmarshal([]byte(s), &a)
		_ = json.Unmarshal([]byte(wanted), &b)
		x, _ := json.Marshal(a)
		y, _ := json.Marshal(b)
		if string(x) != string(y) {
			t.Errorf("got %s\nwant %s", s, wanted)
		}
	}
	on := logtideai.Options{CaptureContent: true}
	t.Run("chat", func(t *testing.T) {
		rec := record(t)
		c := oai(serve(t, reply(200, chatStream)), on)
		drain(t, c.Chat.Completions.NewStreaming(bg, chatParams("hi")), nil)
		check(t, attrs(one(t, rec))["gen_ai.output.messages"], answer("call_1", "tool_calls"))
	})
	t.Run("responses cut short", func(t *testing.T) {
		rec := record(t)
		cut := responseStream[:strings.Index(responseStream, "event: response.completed")]
		c := oai(serve(t, reply(200, cut)), on)
		drain(t, c.Responses.NewStreaming(bg, responseParams("hi")), nil)
		s := one(t, rec)
		check(t, attrs(s)["gen_ai.output.messages"], `[{"role":"assistant","parts":[{"type":"text","content":"ANSWER"}]}]`)
		want(t, s, map[string]any{"gen_ai.usage.output_tokens": nil, "gen_ai.response.finish_reasons": nil})
	})
	t.Run("messages", func(t *testing.T) {
		rec := record(t)
		c := ant(serve(t, reply(200, messageStream)), on)
		st := c.Messages.NewStreaming(bg, msgParams("hi"))
		var message anthropic.Message
		for st.Next() {
			if err := message.Accumulate(st.Current()); err != nil {
				t.Fatal(err)
			}
		}
		if st.Err() != nil || message.Content[0].Text != "ANSWER" {
			t.Fatal(st.Err(), message)
		}
		check(t, attrs(one(t, rec))["gen_ai.output.messages"], answer("tu_1", "tool_use"))
	})
}

// hang sends the head of a stream and then nothing.
func hang(t *testing.T, head string) string {
	t.Helper()
	return serve(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if head != "" {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, head)
			w.(http.Flusher).Flush()
		}
		<-r.Context().Done()
	})
}

func head(body string, n int) string {
	return strings.Join(strings.SplitAfter(body, "\n\n")[:n], "")
}

// A03
func TestStreamAbandoned(t *testing.T) {
	t.Run("closed", func(t *testing.T) {
		rec := record(t)
		c := ant(hang(t, head(messageStream, 3)), logtideai.Options{CaptureContent: true})
		st := c.Messages.NewStreaming(bg, msgParams("hi"))
		if !st.Next() || !st.Next() || !st.Next() {
			t.Fatal(st.Err())
		}
		if len(rec.Ended()) != 0 {
			t.Fatal("ended while open")
		}
		_ = st.Close()
		s := one(t, rec)
		ok(t, s)
		// the output tokens of message_start are a placeholder
		want(t, s, map[string]any{
			"gen_ai.usage.input_tokens": 45, "gen_ai.usage.output_tokens": nil, "error.type": nil,
			"gen_ai.output.messages": `[{"parts":[{"content":"ANSWER","type":"text"}],"role":"assistant"}]`,
			"gen_ai.response.model":  "claude-x-1",
		})
	})
	t.Run("context cancelled while reading", func(t *testing.T) {
		rec := record(t)
		c := oai(hang(t, head(chatStream, 1)), logtideai.Options{})
		ctx, cancel := context.WithCancel(bg)
		defer cancel()
		st := c.Chat.Completions.NewStreaming(ctx, chatParams("hi"))
		if !st.Next() {
			t.Fatal(st.Err())
		}
		cancel()
		if st.Next() {
			t.Fatal("more events")
		}
		_ = st.Close()
		s := one(t, rec)
		ok(t, s)
		want(t, s, map[string]any{"gen_ai.response.id": "chatcmpl-1", "error.type": nil})
	})
	t.Run("context cancelled and nothing else done", func(t *testing.T) {
		rec := record(t)
		c := oai(hang(t, head(chatStream, 1)), logtideai.Options{})
		ctx, cancel := context.WithCancel(bg)
		st := c.Chat.Completions.NewStreaming(ctx, chatParams("hi"))
		if !st.Next() {
			t.Fatal(st.Err())
		}
		cancel()
		for range 500 {
			if len(rec.Ended()) == 1 {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		ok(t, one(t, rec))
		_ = st.Close()
	})
	t.Run("aborted before the first byte", func(t *testing.T) {
		rec := record(t)
		c := oai(hang(t, ""), logtideai.Options{})
		ctx, cancel := context.WithCancel(bg)
		time.AfterFunc(50*time.Millisecond, cancel)
		st := c.Chat.Completions.NewStreaming(ctx, chatParams("hi"))
		if st.Next() || !errors.Is(st.Err(), context.Canceled) {
			t.Fatal(st.Err())
		}
		ok(t, one(t, rec))
	})
	t.Run("aborting a call that does not stream is an error", func(t *testing.T) {
		rec := record(t)
		c := oai(hang(t, ""), logtideai.Options{})
		ctx, cancel := context.WithCancel(bg)
		time.AfterFunc(50*time.Millisecond, cancel)
		if _, err := c.Chat.Completions.New(ctx, chatParams("hi")); !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		failed(t, one(t, rec), "")
	})
	t.Run("deadline is an error", func(t *testing.T) {
		rec := record(t)
		c := oai(hang(t, head(chatStream, 1)), logtideai.Options{}, ooption.WithRequestTimeout(100*time.Millisecond))
		st := c.Chat.Completions.NewStreaming(bg, chatParams("hi"))
		for st.Next() {
		}
		if st.Err() == nil {
			t.Fatal("no error")
		}
		_ = st.Close()
		failed(t, one(t, rec), "")
	})
}

// cutOff sends the head of a stream and drops the connection.
func cutOff(t *testing.T, head string) string {
	t.Helper()
	return serve(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, head)
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	})
}

// A04
func TestStreamFailsMidway(t *testing.T) {
	read := func(t *testing.T, st stream) error {
		t.Helper()
		for st.Next() {
		}
		_ = st.Close()
		if st.Err() == nil {
			t.Fatal("no error")
		}
		return st.Err()
	}
	t.Run("connection lost", func(t *testing.T) {
		rec := record(t)
		c := oai(cutOff(t, head(chatStream, 1)), logtideai.Options{})
		read(t, c.Chat.Completions.NewStreaming(bg, chatParams("hi")))
		s := one(t, rec)
		failed(t, s, "")
		want(t, s, map[string]any{"gen_ai.response.id": "chatcmpl-1"})
	})
	t.Run("openai error event", func(t *testing.T) {
		rec := record(t)
		c := oai(serve(t, reply(200, head(chatStream, 1)+sse("", `{"error":{"type":"server_error","message":"MARKER"}}`))), logtideai.Options{})
		read(t, c.Chat.Completions.NewStreaming(bg, chatParams("hi")))
		s := one(t, rec)
		failed(t, s, "server_error")
		if strings.Contains(dump(s), "MARKER") {
			t.Error(dump(s))
		}
	})
	t.Run("anthropic error event", func(t *testing.T) {
		rec := record(t)
		body := head(messageStream, 3) + sse("error", `{"type":"error","error":{"type":"overloaded_error","message":"MARKER"}}`)
		c := ant(serve(t, reply(200, body)), logtideai.Options{})
		read(t, c.Messages.NewStreaming(bg, msgParams("hi")))
		s := one(t, rec)
		failed(t, s, "overloaded_error")
		if strings.Contains(dump(s), "MARKER") {
			t.Error(dump(s))
		}
	})
	t.Run("responses error event", func(t *testing.T) {
		rec := record(t)
		body := head(responseStream, 2) + sse("error", `{"type":"error","code":"rate_limit_exceeded","message":"MARKER","sequence_number":2}`)
		c := oai(serve(t, reply(200, body)), logtideai.Options{CaptureContent: true})
		st := c.Responses.NewStreaming(bg, responseParams("hi"))
		for st.Next() {
		}
		_ = st.Close()
		s := one(t, rec)
		failed(t, s, "rate_limit_exceeded")
		if s.Status().Description != "MARKER" {
			t.Error(s.Status())
		}
	})
	t.Run("responses failed", func(t *testing.T) {
		rec := record(t)
		body := head(responseStream, 2) + sse("response.failed", `{"type":"response.failed","response":{"id":"resp_1","status":"failed","error":{"code":"server_error","message":"MARKER"}}}`)
		c := oai(serve(t, reply(200, body)), logtideai.Options{})
		st := c.Responses.NewStreaming(bg, responseParams("hi"))
		for st.Next() {
		}
		_ = st.Close()
		s := one(t, rec)
		failed(t, s, "server_error")
		if strings.Contains(dump(s), "MARKER") {
			t.Error(dump(s))
		}
	})
}
