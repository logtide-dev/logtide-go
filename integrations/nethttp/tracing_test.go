package nethttp_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"

	logtide "github.com/logtide-dev/logtide-sdk-go"
	lnethttp "github.com/logtide-dev/logtide-sdk-go/integrations/nethttp"
)

func useProvider(t *testing.T, opts ...sdktrace.TracerProviderOption) *tracetest.InMemoryExporter {
	t.Helper()
	exp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(append([]sdktrace.TracerProviderOption{sdktrace.WithSyncer(exp)}, opts...)...)
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	t.Cleanup(func() { otel.SetTracerProvider(prev); _ = tp.Shutdown(context.Background()) })
	return exp
}

func attrs(s tracetest.SpanStub) map[string]attribute.Value {
	m := map[string]attribute.Value{}
	for _, kv := range s.Attributes {
		m[string(kv.Key)] = kv.Value
	}
	return m
}

func serve(h http.Handler, method, target string, hdr map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, nil)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestServerSpanUsesMuxPatternAsRoute(t *testing.T) {
	exp := useProvider(t)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /users/{id}", func(w http.ResponseWriter, r *http.Request) {
		if !trace.SpanFromContext(r.Context()).SpanContext().IsValid() {
			t.Errorf("handler context has no active span")
		}
		w.WriteHeader(201)
	})
	h := lnethttp.Middleware(mux)

	serve(h, "GET", "/users/42?x=1", nil)
	serve(h, "GET", "/nope/123", nil)

	spans := exp.GetSpans()
	if len(spans) != 2 {
		t.Fatalf("spans = %d", len(spans))
	}
	s := spans[0]
	if s.Name != "GET /users/{id}" || s.SpanKind != trace.SpanKindServer {
		t.Errorf("name/kind = %q %v", s.Name, s.SpanKind)
	}
	a := attrs(s)
	if a["http.route"].AsString() != "/users/{id}" || a["http.method"].AsString() != "GET" || a["http.status_code"].AsInt64() != 201 {
		t.Errorf("attrs = %v", a)
	}
	if s.Parent.IsValid() {
		t.Errorf("root span must have no parent")
	}
	if s.InstrumentationScope.Name != "logtide-go" || s.InstrumentationScope.Version != logtide.Version {
		t.Errorf("scope = %+v", s.InstrumentationScope)
	}
	// no route known: name is just the method, never the raw path
	if spans[1].Name != "GET" {
		t.Errorf("unrouted name = %q", spans[1].Name)
	}
	if _, ok := attrs(spans[1])["http.route"]; ok {
		t.Errorf("unrouted span must not set http.route")
	}
}

func TestServerSpanInboundTraceparent(t *testing.T) {
	exp := useProvider(t, sdktrace.WithSampler(sdktrace.ParentBased(sdktrace.NeverSample())))
	h := lnethttp.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))

	const tid = "4bf92f3577b34da6a3ce929d0e0e4736"
	serve(h, "GET", "/a", map[string]string{"Traceparent": "00-" + tid + "-00f067aa0ba902b7-03", "Tracestate": "vendor=x"})
	serve(h, "GET", "/b", map[string]string{"Traceparent": "00-" + tid + "-00f067aa0ba902b7-00"})
	serve(h, "GET", "/c", map[string]string{"Traceparent": "00-00000000000000000000000000000000-00f067aa0ba902b7-01"})
	serve(h, "GET", "/d", nil)

	spans := exp.GetSpans()
	if len(spans) != 1 {
		t.Fatalf("only the sampled inbound request exports, got %d", len(spans))
	}
	s := spans[0]
	if s.SpanContext.TraceID().String() != tid || s.Parent.SpanID().String() != "00f067aa0ba902b7" || !s.Parent.IsRemote() {
		t.Errorf("parent = %v", s.Parent)
	}
	if s.SpanContext.TraceState().String() != "vendor=x" {
		t.Errorf("tracestate = %q", s.SpanContext.TraceState().String())
	}
}

func TestServerSpanErrorsAndPanics(t *testing.T) {
	exp := useProvider(t)
	h := lnethttp.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/500":
			w.WriteHeader(500)
		case "/404":
			w.WriteHeader(404)
		case "/panic":
			panic("kaboom")
		}
	}))
	serve(h, "GET", "/500", nil)
	serve(h, "GET", "/404", nil)
	func() {
		defer func() {
			if recover() == nil {
				t.Errorf("panic must propagate")
			}
		}()
		serve(h, "GET", "/panic", nil)
	}()

	spans := exp.GetSpans()
	if len(spans) != 3 {
		t.Fatalf("spans = %d", len(spans))
	}
	if spans[0].Status.Code != codes.Error {
		t.Errorf("5xx must be ERROR, got %v", spans[0].Status)
	}
	if spans[1].Status.Code != codes.Unset {
		t.Errorf("4xx status must stay unset, got %v", spans[1].Status)
	}
	p := spans[2]
	if p.Status.Code != codes.Error || p.Status.Description != "kaboom" {
		t.Errorf("panic status = %v", p.Status)
	}
	var ev *tracetest.SpanStub
	_ = ev
	found := false
	for _, e := range p.Events {
		if e.Name == "exception" {
			found = true
			m := map[string]string{}
			for _, kv := range e.Attributes {
				m[string(kv.Key)] = kv.Value.AsString()
			}
			if m["exception.message"] != "kaboom" || m["exception.type"] == "" || !strings.Contains(m["exception.stacktrace"], "goroutine") {
				t.Errorf("exception attrs = %v", m)
			}
		}
	}
	if !found {
		t.Errorf("no exception event")
	}
}

func TestServerSpanReusesActiveServerSpan(t *testing.T) {
	exp := useProvider(t)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /orders/{id}", func(w http.ResponseWriter, r *http.Request) {})
	h := lnethttp.Middleware(mux)

	// an outer instrumentation (otelhttp style) already started the server span
	outer := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, span := otel.Tracer("otelhttp").Start(r.Context(), "GET", trace.WithSpanKind(trace.SpanKindServer))
		defer span.End()
		h.ServeHTTP(w, r.WithContext(ctx))
	})
	serve(outer, "GET", "/orders/7", nil)

	spans := exp.GetSpans()
	if len(spans) != 1 {
		t.Fatalf("expected one server span, got %d", len(spans))
	}
	if spans[0].Name != "GET /orders/{id}" {
		t.Errorf("name = %q", spans[0].Name)
	}
	if attrs(spans[0])["http.route"].AsString() != "/orders/{id}" {
		t.Errorf("route attr = %v", attrs(spans[0]))
	}
}

func TestMiddlewareWithoutProviderStillWorks(t *testing.T) {
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(noop.NewTracerProvider())
	t.Cleanup(func() { otel.SetTracerProvider(prev) })

	client := newTestClient(t)
	hub := logtide.NewHub(client, nil)
	var scope *logtide.Scope
	h := lnethttp.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		scope = logtide.GetHubFromContext(r.Context()).Scope()
	}))
	req := httptest.NewRequest("GET", "/x", nil)
	req.Header.Set("Traceparent", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
	req = req.WithContext(logtide.SetHubOnContext(req.Context(), hub))
	h.ServeHTTP(httptest.NewRecorder(), req)
	if tid, sid := scope.TraceContext(); tid != "4bf92f3577b34da6a3ce929d0e0e4736" || sid != "00f067aa0ba902b7" {
		t.Errorf("legacy scope trace = %s/%s", tid, sid)
	}
}

func TestResponseWriterFlushAndUnwrap(t *testing.T) {
	useProvider(t)
	h := lnethttp.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, ok := w.(http.Flusher); !ok {
			t.Errorf("wrapped writer lost http.Flusher")
		}
		if err := http.NewResponseController(w).Flush(); err != nil {
			t.Errorf("ResponseController.Flush: %v", err)
		}
		if u, ok := w.(interface{ Unwrap() http.ResponseWriter }); !ok || u.Unwrap() == nil {
			t.Errorf("missing Unwrap")
		}
	}))
	serve(h, "GET", "/", nil)
}

func TestTracingTransportCreatesClientSpanAndInjects(t *testing.T) {
	exp := useProvider(t)
	var got http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		if r.URL.Path == "/boom" {
			w.WriteHeader(502)
		}
	}))
	defer srv.Close()
	c := &http.Client{Transport: lnethttp.TracingTransport(nil)}

	ctx, parent := otel.Tracer("t").Start(context.Background(), "parent")
	req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL+"/users/9?token=secret", nil)
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	parent.End()

	spans := exp.GetSpans()
	var cs tracetest.SpanStub
	for _, s := range spans {
		if s.SpanKind == trace.SpanKindClient {
			cs = s
		}
	}
	if cs.Name != "GET" {
		t.Fatalf("client span = %+v", spans)
	}
	if cs.Parent.SpanID() != parent.SpanContext().SpanID() {
		t.Errorf("client span not a child of the active span")
	}
	a := attrs(cs)
	if a["http.status_code"].AsInt64() != 200 || a["http.method"].AsString() != "GET" {
		t.Errorf("attrs = %v", a)
	}
	if strings.Contains(a["http.url"].AsString(), "secret") {
		t.Errorf("query must not be recorded: %v", a["http.url"])
	}
	want := "00-" + cs.SpanContext.TraceID().String() + "-" + cs.SpanContext.SpanID().String() + "-01"
	if got.Get("Traceparent") != want {
		t.Errorf("traceparent = %q want %q", got.Get("Traceparent"), want)
	}

	// an existing traceparent is kept
	req, _ = http.NewRequestWithContext(ctx, "GET", srv.URL+"/boom", nil)
	req.Header.Set("traceparent", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
	resp, _ = c.Do(req)
	resp.Body.Close()
	if got.Get("Traceparent") != "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01" {
		t.Errorf("existing traceparent overwritten: %q", got.Get("Traceparent"))
	}
	last := exp.GetSpans()[len(exp.GetSpans())-1]
	if last.Status.Code != codes.Error {
		t.Errorf("502 must be ERROR, got %v", last.Status)
	}
}

func TestTracingTransportErrorEndsSpan(t *testing.T) {
	exp := useProvider(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	url := srv.URL
	srv.Close()
	c := &http.Client{Transport: lnethttp.TracingTransport(nil)}
	if _, err := c.Get(url); err == nil {
		t.Fatal("expected error")
	}
	spans := exp.GetSpans()
	if len(spans) != 1 || spans[0].Status.Code != codes.Error {
		t.Fatalf("spans = %+v", spans)
	}
	if len(spans[0].Events) == 0 || spans[0].Events[0].Name != "exception" {
		t.Errorf("no exception event")
	}
}
