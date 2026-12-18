package nethttp

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"runtime/debug"
	"strings"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"

	logtide "github.com/logtide-dev/logtide-sdk-go"
)

const tracerName = "logtide-go"

func tracer() trace.Tracer {
	return otel.GetTracerProvider().Tracer(tracerName, trace.WithInstrumentationVersion(logtide.Version))
}

// serverSpan is the server span of one request. owned is false when an outer
// instrumentation (otelhttp for example) started it: then it is only enriched,
// never ended.
type serverSpan struct {
	span  trace.Span
	owned bool
}

// extractRemote returns ctx carrying the remote parent described by the
// request headers, if any. A valid W3C traceparent is parsed strictly; other
// formats go through the global propagator.
func extractRemote(ctx context.Context, h http.Header) context.Context {
	if tp := h.Get("Traceparent"); tp != "" {
		traceID, spanID, sampled, err := logtide.ParseTraceparent(tp)
		if err != nil {
			return ctx
		}
		tid, err1 := trace.TraceIDFromHex(traceID)
		sid, err2 := trace.SpanIDFromHex(spanID)
		if err1 != nil || err2 != nil {
			return ctx
		}
		cfg := trace.SpanContextConfig{TraceID: tid, SpanID: sid, Remote: true}
		if sampled {
			cfg.TraceFlags = trace.FlagsSampled
		}
		if ts, err := trace.ParseTraceState(h.Get("Tracestate")); err == nil {
			cfg.TraceState = ts
		}
		return trace.ContextWithRemoteSpanContext(ctx, trace.NewSpanContext(cfg))
	}
	return otel.GetTextMapPropagator().Extract(ctx, propagation.HeaderCarrier(h))
}

// startServerSpan starts the SERVER span for r, or reuses an active one. It
// returns nil when no tracer provider is configured.
func startServerSpan(r *http.Request) (context.Context, *serverSpan) {
	ctx := r.Context()
	if cur := trace.SpanFromContext(ctx); cur.IsRecording() {
		if ro, ok := cur.(sdktrace.ReadOnlySpan); ok && ro.SpanKind() == trace.SpanKindServer {
			setRequestAttributes(cur, r)
			return ctx, &serverSpan{span: cur}
		}
	}

	parentCtx := ctx
	if !trace.SpanContextFromContext(ctx).IsValid() {
		parentCtx = extractRemote(ctx, r.Header)
	}
	parentSC := trace.SpanContextFromContext(parentCtx)

	name := r.Method
	if route := routeFromPattern(r.Pattern); route != "" {
		name = r.Method + " " + route
	}
	spanCtx, span := tracer().Start(parentCtx, name, trace.WithSpanKind(trace.SpanKindServer))
	sc := span.SpanContext()
	// Without a real provider the API hands back the parent (or an invalid
	// span context): nothing was started.
	if !sc.IsValid() || (parentSC.IsValid() && sc.SpanID() == parentSC.SpanID()) {
		return ctx, nil
	}
	setRequestAttributes(span, r)
	return spanCtx, &serverSpan{span: span, owned: true}
}

func setRequestAttributes(span trace.Span, r *http.Request) {
	attrs := []attribute.KeyValue{
		attribute.String("http.method", r.Method),
		attribute.String("http.target", r.URL.Path),
		attribute.String("http.host", r.Host),
	}
	if ua := r.UserAgent(); ua != "" {
		attrs = append(attrs, attribute.String("user_agent.original", ua))
	}
	span.SetAttributes(attrs...)
}

// finish records the response, names the span from the route and ends it.
func (s *serverSpan) finish(r *http.Request, status int, errMsg string) {
	route := routeFromPattern(r.Pattern)
	if route != "" {
		s.span.SetAttributes(attribute.String("http.route", route))
		s.span.SetName(r.Method + " " + route)
	}
	s.span.SetAttributes(attribute.Int("http.status_code", status))
	if errMsg == "" && status >= 500 {
		errMsg = http.StatusText(status)
	}
	if errMsg != "" {
		s.span.SetStatus(codes.Error, errMsg)
	}
	if s.owned {
		s.span.End()
	}
}

// fail records a panic that escaped the handler.
func (s *serverSpan) fail(r *http.Request, rec any) {
	typ, msg := "panic", fmt.Sprint(rec)
	if err, ok := rec.(error); ok {
		typ, msg = fmt.Sprintf("%T", err), err.Error()
	}
	recordException(s.span, typ, msg, string(debug.Stack()))
	s.finish(r, http.StatusInternalServerError, msg)
}

func recordException(span trace.Span, typ, msg, stack string) {
	span.AddEvent("exception", trace.WithAttributes(
		attribute.String("exception.type", typ),
		attribute.String("exception.message", msg),
		attribute.String("exception.stacktrace", stack),
	))
}

// routeFromPattern turns a Go 1.22 ServeMux pattern ("GET example.com/users/{id}")
// into the route template ("/users/{id}"). It returns "" when no pattern matched.
func routeFromPattern(pattern string) string {
	if i := strings.IndexByte(pattern, ' '); i >= 0 {
		pattern = pattern[i+1:]
	}
	pattern = strings.TrimSpace(pattern)
	if i := strings.IndexByte(pattern, '/'); i >= 0 {
		return pattern[i:]
	}
	return ""
}

// TracingTransport returns an http.RoundTripper that records a CLIENT span for
// every outgoing request and injects traceparent (and tracestate) from it,
// unless the request already carries a traceparent. The span is a child of the
// active span in the request context and covers the time until the response
// headers arrive. Transport errors are recorded as an exception event; HTTP 5xx
// responses mark the span as an error. A nil base uses http.DefaultTransport.
//
// Without a configured OpenTelemetry tracer provider it behaves like
// logtide.WrapTransport.
//
//	client := &http.Client{Transport: nethttp.TracingTransport(nil)}
func TracingTransport(base http.RoundTripper) http.RoundTripper {
	return &clientTransport{base: logtide.WrapTransport(base)}
}

type clientTransport struct {
	base http.RoundTripper
}

func (t *clientTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	ctx := req.Context()
	parentSC := trace.SpanContextFromContext(ctx)
	ctx2, span := tracer().Start(ctx, req.Method,
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(
			attribute.String("http.method", req.Method),
			attribute.String("http.url", redactedURL(req.URL)),
			attribute.String("server.address", req.URL.Hostname()),
		))
	sc := span.SpanContext()
	if !sc.IsValid() || (parentSC.IsValid() && sc.SpanID() == parentSC.SpanID()) {
		return t.base.RoundTrip(req) // no provider configured
	}
	defer span.End()

	out := req
	if req.Header.Get("Traceparent") == "" {
		// The RoundTripper contract forbids mutating the caller's request.
		out = req.Clone(ctx2)
		propagation.TraceContext{}.Inject(ctx2, propagation.HeaderCarrier(out.Header))
	} else {
		out = req.WithContext(ctx2)
	}

	resp, err := t.base.RoundTrip(out)
	if err != nil {
		recordException(span, fmt.Sprintf("%T", err), err.Error(), string(debug.Stack()))
		span.SetStatus(codes.Error, err.Error())
		return resp, err
	}
	span.SetAttributes(attribute.Int("http.status_code", resp.StatusCode))
	if resp.StatusCode >= 500 {
		span.SetStatus(codes.Error, http.StatusText(resp.StatusCode))
	}
	return resp, nil
}

// redactedURL returns scheme://host/path without credentials, query or fragment.
func redactedURL(u *url.URL) string {
	if u == nil {
		return ""
	}
	c := url.URL{Scheme: u.Scheme, Host: u.Host, Path: u.Path}
	return c.String()
}
