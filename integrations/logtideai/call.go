// Package logtideai records calls to language models as OpenTelemetry spans, so
// that LogTide shows them as conversations with their tokens and cost.
//
// The official OpenAI and Anthropic clients are followed through their request
// middleware, without this module depending on either:
//
//	openaiClient := openai.NewClient(
//	    option.WithMiddleware(logtideai.OpenAI(logtideai.Options{})))
//
//	anthropicClient := anthropic.NewClient(
//	    option.WithoutOpenTelemetry(), // the client has spans of its own
//	    option.WithMiddleware(logtideai.Anthropic(logtideai.Options{})))
//
// Any other provider is recorded by hand with StartCall. Spans go to the global
// OpenTelemetry tracer provider (see otelexport.ConfigureTracing); without one
// nothing is recorded and the clients behave as if the middleware was not there.
//
// Prompts, answers, tool arguments and error messages are left out unless
// CaptureContent is set.
package logtideai

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	logtide "github.com/logtide-dev/logtide-sdk-go"
)

const tracerName = "logtide-go"

const (
	opChat       = "chat"
	opEmbeddings = "embeddings"
	opTool       = "execute_tool"
)

type conversationKey struct{}

// WithConversation returns a context whose AI calls carry id as
// gen_ai.conversation.id. Pass it to the client methods, streaming methods and
// tool runners alike.
func WithConversation(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, conversationKey{}, id)
}

func conversation(ctx context.Context) string {
	id, _ := ctx.Value(conversationKey{}).(string)
	return id
}

// CallInfo describes a call recorded by hand.
type CallInfo struct {
	// Operation is chat (default), text_completion, generate_content,
	// embeddings or execute_tool, for a tool run by your code.
	Operation string
	// Provider is for example "mistral", "google" or "cohere".
	Provider string
	Model    string
	// ConversationID wins over WithConversation.
	ConversationID string
	// ToolName is the tool of an execute_tool call.
	ToolName string
	// CaptureContent records messages, system instructions, tool arguments and
	// results and error messages. Default false.
	CaptureContent bool
	// InputMessages, SystemInstructions and ToolArguments are only recorded
	// with CaptureContent. Embedding input is never recorded.
	InputMessages      []Message
	SystemInstructions []Part
	ToolArguments      any
	// TracerProvider replaces the global one.
	TracerProvider trace.TracerProvider
}

// Usage holds token counts. A nil field was not reported and is left out.
type Usage struct {
	// InputTokens counts all input tokens, cached ones included.
	InputTokens           *int64
	OutputTokens          *int64
	CacheReadInputTokens  *int64
	CacheWriteInputTokens *int64
}

// Int returns a pointer to n, for the fields of Usage.
func Int(n int64) *int64 { return &n }

// Response holds what a provider answered.
type Response struct {
	Model         string
	ID            string
	FinishReasons []string
	// OutputMessages and ToolResult are only recorded with CaptureContent.
	OutputMessages []Message
	ToolResult     any
}

// Call is the handle of one recorded call. A nil Call, and one obtained without
// a tracer provider, does nothing. It is safe for concurrent use.
type Call struct {
	mu      sync.Mutex
	span    trace.Span
	capture bool
	failed  bool
	ended   bool
}

// guard runs fn and swallows its panics: recording never breaks the caller.
// Nothing is logged, the message of such a panic could quote content.
func guard(fn func()) {
	defer func() { _ = recover() }()
	fn()
}

// StartCall starts the span of a call made without a wrapped client, or of a
// tool execution. The returned context carries the span, so that what runs under
// it becomes its child. The caller must call End.
func StartCall(ctx context.Context, info CallInfo) (context.Context, *Call) {
	out, call := ctx, &Call{}
	guard(func() {
		spanCtx, c := start(ctx, info)
		if c != nil {
			out, call = spanCtx, c
		}
	})
	return out, call
}

// parentContext adds the parent kept on a LogTide scope when ctx has no span.
// The global scope is left out: its trace id would be shared by every call of
// the process.
func parentContext(ctx context.Context) context.Context {
	if trace.SpanContextFromContext(ctx).IsValid() {
		return ctx
	}
	scope := logtide.ScopeFromContext(ctx)
	if scope == nil {
		if hub := logtide.GetHubFromContext(ctx); hub != nil {
			scope = hub.Scope()
		}
	}
	if scope == nil {
		return ctx
	}
	traceID, spanID := scope.TraceContext()
	tid, err1 := trace.TraceIDFromHex(traceID)
	sid, err2 := trace.SpanIDFromHex(spanID)
	if err1 != nil || err2 != nil {
		return ctx
	}
	var flags trace.TraceFlags
	if scope.TraceSampled() {
		flags = trace.FlagsSampled
	}
	return trace.ContextWithRemoteSpanContext(ctx, trace.NewSpanContext(trace.SpanContextConfig{
		TraceID: tid, SpanID: sid, TraceFlags: flags, Remote: true,
	}))
}

// start returns a nil Call when there is nothing to record.
func start(ctx context.Context, info CallInfo) (context.Context, *Call) {
	provider := info.TracerProvider
	if provider == nil {
		provider = otel.GetTracerProvider()
	}
	operation := info.Operation
	if operation == "" {
		operation = opChat
	}
	name, kind := info.Model, trace.SpanKindClient
	if operation == opTool {
		name, kind = info.ToolName, trace.SpanKindInternal
	}
	if info.ConversationID == "" {
		info.ConversationID = conversation(ctx)
	}

	attrs := []attribute.KeyValue{attribute.String("gen_ai.operation.name", operation)}
	add := func(key, value string) {
		if value != "" {
			attrs = append(attrs, attribute.String(key, value))
		}
	}
	add("gen_ai.provider.name", info.Provider)
	add("gen_ai.request.model", info.Model)
	add("gen_ai.tool.name", info.ToolName)
	add("gen_ai.conversation.id", info.ConversationID)

	spanCtx, span := provider.Tracer(tracerName, trace.WithInstrumentationVersion(logtide.Version)).Start(
		parentContext(ctx), strings.TrimSpace(operation+" "+name),
		trace.WithSpanKind(kind), trace.WithAttributes(attrs...))
	if !span.IsRecording() {
		// no provider, or a trace that is not sampled
		return ctx, nil
	}

	// embedding input is never recorded, so neither is a message that may quote it
	call := &Call{span: span, capture: info.CaptureContent && operation != opEmbeddings}
	if call.capture {
		guard(func() {
			call.set("gen_ai.system_instructions", partsJSON(info.SystemInstructions))
			call.set("gen_ai.input.messages", messagesJSON(info.InputMessages))
			call.set("gen_ai.tool.call.arguments", valueJSON(info.ToolArguments))
		})
	}
	return spanCtx, call
}

// set writes a string attribute unless it is empty.
func (c *Call) set(key, value string) {
	if value != "" {
		c.span.SetAttributes(attribute.String(key, value))
	}
}

// do runs fn on a live call.
func (c *Call) do(fn func()) {
	if c == nil {
		return
	}
	guard(func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.span != nil && !c.ended {
			fn()
		}
	})
}

// RecordUsage records token counts.
func (c *Call) RecordUsage(u Usage) {
	c.do(func() {
		for _, f := range []struct {
			key string
			n   *int64
		}{
			{"gen_ai.usage.input_tokens", u.InputTokens},
			{"gen_ai.usage.output_tokens", u.OutputTokens},
			{"gen_ai.usage.cache_read.input_tokens", u.CacheReadInputTokens},
			{"gen_ai.usage.cache_write.input_tokens", u.CacheWriteInputTokens},
		} {
			if f.n != nil && *f.n >= 0 {
				c.span.SetAttributes(attribute.Int64(f.key, *f.n))
			}
		}
	})
}

// RecordResponse records what the provider answered.
func (c *Call) RecordResponse(r Response) {
	c.do(func() {
		c.set("gen_ai.response.model", r.Model)
		c.set("gen_ai.response.id", r.ID)
		var reasons []string
		for _, reason := range r.FinishReasons {
			if reason != "" {
				reasons = append(reasons, reason)
			}
		}
		if len(reasons) > 0 {
			c.span.SetAttributes(attribute.StringSlice("gen_ai.response.finish_reasons", reasons))
		}
		if c.capture {
			c.set("gen_ai.output.messages", messagesJSON(r.OutputMessages))
			c.set("gen_ai.tool.call.result", valueJSON(r.ToolResult))
		}
	})
}

// RecordError marks the call failed. Without CaptureContent only the type of
// err and its HTTP status are recorded: providers quote prompts in messages.
func (c *Call) RecordError(err error) {
	if err == nil {
		return
	}
	c.do(func() {
		if status := statusCode(err); status != 0 {
			c.span.SetAttributes(attribute.Int("http.response.status_code", status))
		}
		message := ""
		if c.capture {
			guard(func() { message = err.Error() })
		}
		c.fail(fmt.Sprintf("%T", err), message)
	})
}

// fail needs c.mu. message must be empty unless content is captured.
func (c *Call) fail(errorType, message string) {
	if c.failed {
		return
	}
	c.failed = true
	c.span.SetAttributes(attribute.String("error.type", errorType))
	event := []attribute.KeyValue{attribute.String("exception.type", errorType)}
	status := errorType
	if message != "" {
		message = clampText(scrubText(message))
		event = append(event, attribute.String("exception.message", message))
		status = message
	}
	c.span.AddEvent("exception", trace.WithAttributes(event...))
	c.span.SetStatus(codes.Error, status)
}

// End finishes the span. Later calls on the handle do nothing.
func (c *Call) End() { c.endAt(time.Time{}) }

// endAt finishes the span as of at, or now when at is zero.
func (c *Call) endAt(at time.Time) {
	c.do(func() {
		c.ended = true
		if at.IsZero() {
			c.span.End()
		} else {
			c.span.End(trace.WithTimestamp(at))
		}
	})
}

// statusCode reads the StatusCode field the client libraries put on their errors.
func statusCode(err error) (status int) {
	guard(func() {
		// bounded: an error can be its own cause
		for depth := 0; err != nil && depth < 10; depth, err = depth+1, unwrap(err) {
			v := reflect.Indirect(reflect.ValueOf(err))
			if v.Kind() != reflect.Struct {
				continue
			}
			if f := v.FieldByName("StatusCode"); f.IsValid() && f.CanInt() {
				status = int(f.Int())
				return
			}
		}
	})
	return status
}

func unwrap(err error) error {
	if u, ok := err.(interface{ Unwrap() error }); ok {
		return u.Unwrap()
	}
	return nil
}
