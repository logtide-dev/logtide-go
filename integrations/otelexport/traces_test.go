package otelexport_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	coltrace "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"

	logtide "github.com/logtide-dev/logtide-sdk-go"
	"github.com/logtide-dev/logtide-sdk-go/integrations/otelexport"
)

type capture struct {
	mu       sync.Mutex
	srv      *httptest.Server
	requests []*coltrace.ExportTraceServiceRequest
	apiKeys  []string
	paths    []string
}

func newCapture(t *testing.T) *capture {
	t.Helper()
	c := &capture{}
	c.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		c.mu.Lock()
		c.paths = append(c.paths, r.URL.Path)
		c.apiKeys = append(c.apiKeys, r.Header.Get("X-API-Key"))
		if strings.HasSuffix(r.URL.Path, "/v1/otlp/traces") {
			req := &coltrace.ExportTraceServiceRequest{}
			if err := proto.Unmarshal(body, req); err != nil {
				t.Errorf("unmarshal: %v", err)
			}
			c.requests = append(c.requests, req)
		}
		c.mu.Unlock()
		w.Header().Set("Content-Type", "application/x-protobuf")
		w.WriteHeader(200)
	}))
	t.Cleanup(c.srv.Close)
	return c
}

func (c *capture) dsn() string {
	return strings.Replace(c.srv.URL, "http://", "http://lp_key@", 1)
}

func (c *capture) spans() []spanView {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []spanView
	for _, r := range c.requests {
		for _, rs := range r.ResourceSpans {
			res := map[string]string{}
			for _, kv := range rs.Resource.GetAttributes() {
				res[kv.Key] = kv.Value.GetStringValue()
			}
			for _, ss := range rs.ScopeSpans {
				for _, s := range ss.Spans {
					out = append(out, spanView{res: res, scopeName: ss.Scope.GetName(), scopeVersion: ss.Scope.GetVersion(), span: s})
				}
			}
		}
	}
	return out
}

type spanView struct {
	res                     map[string]string
	scopeName, scopeVersion string
	span                    *tracepb.Span
}

func (c *capture) waitSpans(t *testing.T, n int) []spanView {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if got := c.spans(); len(got) >= n {
			return got
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("expected %d spans, got %d", n, len(c.spans()))
	return nil
}

func contains(xs []string, v string) bool {
	for _, x := range xs {
		if x == v {
			return true
		}
	}
	return false
}

func hex(b []byte) string {
	const d = "0123456789abcdef"
	out := make([]byte, 0, len(b)*2)
	for _, c := range b {
		out = append(out, d[c>>4], d[c&15])
	}
	return string(out)
}

func newClient(t *testing.T, dsn string, integ *otelexport.Integration) *logtide.Client {
	t.Helper()
	c, err := logtide.NewClient(logtide.ClientOptions{
		DSN:         dsn,
		Service:     "svc-a",
		Environment: "staging",
		Release:     "9.9.9",
		Integrations: func(d []logtide.Integration) []logtide.Integration {
			return append(d, integ)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	return c
}

func TestExporterSendsRealTracesNotLogs(t *testing.T) {
	cap := newCapture(t)
	integ := otelexport.New()
	client := newClient(t, cap.dsn(), integ)

	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(integ.Exporter()))
	tracer := tp.Tracer("my-lib", trace.WithInstrumentationVersion("2.3.4"))

	ctx, parent := tracer.Start(context.Background(), "GET /users/{id}", trace.WithSpanKind(trace.SpanKindServer))
	linked := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    trace.TraceID{1, 2, 3},
		SpanID:     trace.SpanID{4, 5, 6},
		TraceFlags: trace.FlagsSampled,
	})
	_, child := tracer.Start(ctx, "db.query",
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(attribute.Int("rows", 3), attribute.Float64("ratio", 0.5)),
		trace.WithLinks(trace.Link{SpanContext: linked, Attributes: []attribute.KeyValue{attribute.String("why", "batch")}}),
	)
	child.AddEvent("cache.miss", trace.WithAttributes(attribute.String("key", "k1")))
	child.RecordError(io.ErrUnexpectedEOF)
	child.SetStatus(codes.Error, "boom")
	child.End()
	parent.End()

	spans := cap.waitSpans(t, 2)
	client.Flush(context.Background())

	cap.mu.Lock()
	for _, p := range cap.paths {
		if strings.Contains(p, "/api/v1/ingest") {
			t.Errorf("spans must not be sent as logs, got request to %s", p)
		}
	}
	for i, k := range cap.apiKeys {
		if k != "lp_key" {
			t.Errorf("request %d X-API-Key = %q", i, k)
		}
	}
	cap.mu.Unlock()

	byName := map[string]spanView{}
	for _, s := range spans {
		byName[s.span.Name] = s
	}
	srv, db := byName["GET /users/{id}"], byName["db.query"]
	if srv.span == nil || db.span == nil {
		t.Fatalf("missing spans: %v", byName)
	}
	if srv.span.Kind != tracepb.Span_SPAN_KIND_SERVER || db.span.Kind != tracepb.Span_SPAN_KIND_CLIENT {
		t.Errorf("kinds = %v / %v", srv.span.Kind, db.span.Kind)
	}
	if len(srv.span.ParentSpanId) != 0 {
		t.Errorf("root must have no parent id")
	}
	if string(db.span.ParentSpanId) != string(srv.span.SpanId) {
		t.Errorf("child parent mismatch")
	}
	if len(db.span.Links) != 1 || db.span.Links[0].Attributes[0].Key != "why" {
		t.Errorf("links = %v", db.span.Links)
	}
	if len(db.span.Events) != 2 || db.span.Events[0].Name != "cache.miss" || db.span.Events[1].Name != "exception" {
		t.Errorf("events = %v", db.span.Events)
	}
	if db.span.Status.Code != tracepb.Status_STATUS_CODE_ERROR || db.span.Status.Message != "boom" {
		t.Errorf("status = %v", db.span.Status)
	}
	if db.scopeName != "my-lib" || db.scopeVersion != "2.3.4" {
		t.Errorf("scope = %s %s", db.scopeName, db.scopeVersion)
	}
	for _, s := range spans {
		if s.res["service.name"] != "svc-a" || s.res["deployment.environment"] != "staging" || s.res["service.version"] != "9.9.9" {
			t.Errorf("resource = %v", s.res)
		}
	}
}

func TestExporterBeforeSetupThenSetupExports(t *testing.T) {
	cap := newCapture(t)
	integ := otelexport.New()
	// Exporter handed to the provider before the client exists, as in the README order mix-up.
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(integ.Exporter()))
	_, sp := tp.Tracer("x").Start(context.Background(), "early")
	sp.End() // dropped: no client yet

	newClient(t, cap.dsn(), integ)
	_, sp = tp.Tracer("x").Start(context.Background(), "late")
	sp.End()
	spans := cap.waitSpans(t, 1)
	if spans[0].span.Name != "late" {
		t.Errorf("got %s", spans[0].span.Name)
	}
}

func TestExporterFillsMissingScopeVersion(t *testing.T) {
	cap := newCapture(t)
	integ := otelexport.New()
	newClient(t, cap.dsn(), integ)
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(integ.Exporter()))
	_, sp := tp.Tracer("").Start(context.Background(), "s")
	sp.End()
	s := cap.waitSpans(t, 1)[0]
	if s.scopeName == "" || s.scopeVersion != logtide.Version {
		t.Errorf("scope = %q %q", s.scopeName, s.scopeVersion)
	}
}

func TestExporterKeepsUserServiceName(t *testing.T) {
	cap := newCapture(t)
	integ := otelexport.New()
	newClient(t, cap.dsn(), integ)
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(integ.Exporter()),
		sdktrace.WithResource(resourceWithService("custom-name")))
	_, sp := tp.Tracer("x").Start(context.Background(), "s")
	sp.End()
	s := cap.waitSpans(t, 1)[0]
	if s.res["service.name"] != "custom-name" {
		t.Errorf("service.name = %q", s.res["service.name"])
	}
}

func TestConfigureTracingPreset(t *testing.T) {
	cap := newCapture(t)
	prevTP, prevProp := otel.GetTracerProvider(), otel.GetTextMapPropagator()
	t.Cleanup(func() { otel.SetTracerProvider(prevTP); otel.SetTextMapPropagator(prevProp) })

	tp, err := otelexport.ConfigureTracing(otelexport.TracingOptions{
		DSN:         cap.dsn(),
		Service:     "preset",
		Environment: "prod",
		Release:     "1.2.3",
	})
	if err != nil {
		t.Fatal(err)
	}
	if otel.GetTracerProvider() != trace.TracerProvider(tp) {
		t.Errorf("provider not registered globally")
	}
	fields := otel.GetTextMapPropagator().Fields()
	if !contains(fields, "traceparent") || !contains(fields, "tracestate") {
		t.Errorf("propagator fields = %v", fields)
	}

	// inbound traceparent flag 00 => not exported; flag 03 => exported with the remote parent
	for _, tc := range []struct {
		flags    string
		exported bool
	}{{"00", false}, {"03", true}} {
		tid, _ := trace.TraceIDFromHex("4bf92f3577b34da6a3ce929d0e0e4736")
		sid, _ := trace.SpanIDFromHex("00f067aa0ba902b7")
		flags := trace.TraceFlags(0)
		if tc.exported {
			flags = trace.FlagsSampled
		}
		ts, _ := trace.ParseTraceState("vendor=x")
		ctx := trace.ContextWithRemoteSpanContext(context.Background(), trace.NewSpanContext(trace.SpanContextConfig{
			TraceID: tid, SpanID: sid, TraceFlags: flags, TraceState: ts, Remote: true,
		}))
		_, sp := otel.Tracer("t").Start(ctx, "in-"+tc.flags)
		if sp.IsRecording() != tc.exported {
			t.Errorf("flags %s recording = %v", tc.flags, sp.IsRecording())
		}
		sp.End()
	}
	_, root := otel.Tracer("t").Start(context.Background(), "root")
	root.End()
	if err := tp.ForceFlush(context.Background()); err != nil {
		t.Fatal(err)
	}
	spans := cap.waitSpans(t, 2)
	names := map[string]spanView{}
	for _, s := range spans {
		names[s.span.Name] = s
	}
	if _, ok := names["in-00"]; ok {
		t.Errorf("unsampled inbound span was exported")
	}
	in := names["in-03"]
	if in.span == nil || in.span.TraceState != "vendor=x" {
		t.Errorf("in-03 = %+v", in.span)
	}
	if hex(in.span.ParentSpanId) != "00f067aa0ba902b7" {
		t.Errorf("parent = %x", in.span.ParentSpanId)
	}
	r := names["root"]
	if r.span == nil || r.res["service.name"] != "preset" || r.res["deployment.environment"] != "prod" || r.res["service.version"] != "1.2.3" {
		t.Errorf("root = %+v", r)
	}
	if r.span.TraceState != "" {
		t.Errorf("rate 1 must not add th, got %q", r.span.TraceState)
	}
	if r.scopeName != "t" {
		t.Errorf("scope %q", r.scopeName)
	}
	_ = tp.Shutdown(context.Background())
}

func TestConfigureTracingValidation(t *testing.T) {
	if _, err := otelexport.ConfigureTracing(otelexport.TracingOptions{Service: "x", SkipGlobal: true}); err == nil {
		t.Errorf("missing dsn/key must fail")
	}
	if _, err := otelexport.ConfigureTracing(otelexport.TracingOptions{DSN: "http://k@localhost:1", SkipGlobal: true}); err == nil {
		t.Errorf("missing service must fail")
	}
	r := 1.5
	if _, err := otelexport.ConfigureTracing(otelexport.TracingOptions{DSN: "http://k@localhost:1", Service: "x", SampleRate: &r, SkipGlobal: true}); err == nil {
		t.Errorf("rate > 1 must fail")
	}
	tp, err := otelexport.ConfigureTracing(otelexport.TracingOptions{APIURL: "http://localhost:1/", APIKey: "k", Service: "x", SkipGlobal: true})
	if err != nil {
		t.Fatal(err)
	}
	_ = tp.Shutdown(context.Background())
}

func TestSamplerRule(t *testing.T) {
	s := otelexport.NewSampler(0.25)
	// T = ceil(0.75 * 2^56) = 0xC0000000000000 => "c"
	mk := func(tail string) trace.TraceID {
		id, _ := trace.TraceIDFromHex("00000000000000000000000000000000"[:32-len(tail)] + tail)
		return id
	}
	keep := mk("c0000000000000")
	drop := mk("bfffffffffffff")
	r := s.ShouldSample(sdktrace.SamplingParameters{TraceID: keep, Name: "x"})
	if r.Decision != sdktrace.RecordAndSample || r.Tracestate.String() != "ot=th:c" {
		t.Errorf("keep: %v %q", r.Decision, r.Tracestate.String())
	}
	if r := s.ShouldSample(sdktrace.SamplingParameters{TraceID: drop}); r.Decision != sdktrace.Drop {
		t.Errorf("drop: %v", r.Decision)
	}
	if r := otelexport.NewSampler(1).ShouldSample(sdktrace.SamplingParameters{TraceID: drop}); r.Decision != sdktrace.RecordAndSample || r.Tracestate.String() != "" {
		t.Errorf("rate 1: %v %q", r.Decision, r.Tracestate.String())
	}
	if r := otelexport.NewSampler(0).ShouldSample(sdktrace.SamplingParameters{TraceID: keep}); r.Decision != sdktrace.Drop {
		t.Errorf("rate 0: %v", r.Decision)
	}
	// 0.5 => T = 2^55 => "8"
	half := otelexport.NewSampler(0.5).ShouldSample(sdktrace.SamplingParameters{TraceID: mk("80000000000000")})
	if half.Tracestate.String() != "ot=th:8" {
		t.Errorf("half: %q", half.Tracestate.String())
	}
	// 0.999 => T = ceil(0.001*2^56), keeps when R >= T
	if r := otelexport.NewSampler(0.999).ShouldSample(sdktrace.SamplingParameters{TraceID: mk("00000000000000")}); r.Decision != sdktrace.Drop {
		t.Errorf("R=0 must drop at 0.999")
	}
}

func resourceWithService(name string) *resource.Resource {
	return resource.NewSchemaless(attribute.String("service.name", name))
}

func TestPresetFillsScopeVersion(t *testing.T) {
	cap := newCapture(t)
	tp, err := otelexport.ConfigureTracing(otelexport.TracingOptions{DSN: cap.dsn(), Service: "s", SkipGlobal: true})
	if err != nil {
		t.Fatal(err)
	}
	_, sp := tp.Tracer("no-version").Start(context.Background(), "x")
	sp.End()
	_ = tp.Shutdown(context.Background())
	s := cap.waitSpans(t, 1)[0]
	if s.scopeName != "no-version" || s.scopeVersion != logtide.Version {
		t.Errorf("scope = %q %q", s.scopeName, s.scopeVersion)
	}
}

// Spans carry the host name of the client, on the resource.
func TestSpansCarryTheHostName(t *testing.T) {
	host, _ := os.Hostname()
	for _, name := range []string{"", "web-9"} {
		want := name
		if want == "" {
			want = host
		}
		c := newCapture(t)
		integration := otelexport.New()
		client, err := logtide.NewClient(logtide.ClientOptions{
			DSN: c.dsn(), Service: "s", ServerName: name,
			Integrations: func(d []logtide.Integration) []logtide.Integration { return append(d, integration) },
		})
		if err != nil {
			t.Fatal(err)
		}
		tp := sdktrace.NewTracerProvider(sdktrace.WithBatcher(integration.Exporter()))
		_, span := tp.Tracer("t").Start(context.Background(), "integration")
		span.End()
		_ = tp.Shutdown(context.Background())
		client.Close()

		preset, err := otelexport.ConfigureTracing(otelexport.TracingOptions{DSN: c.dsn(), Service: "s", SkipGlobal: true})
		if err != nil {
			t.Fatal(err)
		}
		_, span = preset.Tracer("t").Start(context.Background(), "preset")
		span.End()
		_ = preset.Shutdown(context.Background())

		spans := c.spans()
		if len(spans) != 2 || spans[0].res["host.name"] != want {
			t.Fatalf("integration: %v", spans)
		}
		// without a client of Init, the preset knows only the system's name
		if spans[1].res["host.name"] != host {
			t.Errorf("preset: host.name %q, want %q", spans[1].res["host.name"], host)
		}
		for _, kv := range spans[0].span.Attributes {
			if kv.Key == "host.name" {
				t.Error("host.name is a span attribute")
			}
		}
	}
}

func TestSpansFollowTheHostnameOption(t *testing.T) {
	for _, want := range []string{"new-name", ""} {
		c := newCapture(t)
		integration := otelexport.New()
		client, err := logtide.NewClient(logtide.ClientOptions{
			DSN: c.dsn(), Service: "s", Hostname: logtide.String(want), ServerName: "old",
			Integrations: func(d []logtide.Integration) []logtide.Integration { return append(d, integration) },
		})
		if err != nil {
			t.Fatal(err)
		}
		tp := sdktrace.NewTracerProvider(sdktrace.WithBatcher(integration.Exporter()))
		_, span := tp.Tracer("t").Start(context.Background(), "op")
		span.End()
		_ = tp.Shutdown(context.Background())
		client.Close()
		spans := c.spans()
		if len(spans) != 1 {
			t.Fatalf("%d spans", len(spans))
		}
		if got, present := spans[0].res["host.name"]; got != want || present != (want != "") {
			t.Errorf("Hostname %q: host.name %q (present %v)", want, got, present)
		}
	}
}

// The preset takes it from the client of Init.
func TestPresetFollowsTheHostnameOption(t *testing.T) {
	c := newCapture(t)
	logtide.Init(logtide.ClientOptions{DSN: c.dsn(), Service: "s", Hostname: logtide.String("")})
	t.Cleanup(func() { logtide.Init(logtide.ClientOptions{Service: "s", Transport: logtide.NoopTransport{}}) })
	tp, err := otelexport.ConfigureTracing(otelexport.TracingOptions{SkipGlobal: true})
	if err != nil {
		t.Fatal(err)
	}
	_, span := tp.Tracer("t").Start(context.Background(), "op")
	span.End()
	_ = tp.Shutdown(context.Background())
	if spans := c.spans(); len(spans) != 1 || spans[0].res["host.name"] != "" {
		t.Errorf("%v", spans)
	}
}
