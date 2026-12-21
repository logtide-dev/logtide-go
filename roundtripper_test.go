package logtide_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go.opentelemetry.io/otel/trace"

	logtide "github.com/logtide-dev/logtide-sdk-go"
)

// Outbound traceparent injection (conformance C25, spec 005 §2).

func captureHeader(t *testing.T) (*httptest.Server, *string) {
	t.Helper()
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("traceparent")
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	return srv, &got
}

func TestWrapTransportInjectsFromScope(t *testing.T) {
	srv, got := captureHeader(t)

	scope := logtide.NewScope(10)
	scope.SetTraceContext("4bf92f3577b34da6a3ce929d0e0e4736", "00f067aa0ba902b7")
	ctx := logtide.WithScope(context.Background(), scope)

	client := &http.Client{Transport: logtide.WrapTransport(nil)}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	resp.Body.Close()

	want := "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
	if *got != want {
		t.Fatalf("traceparent = %q, want %q", *got, want)
	}
}

func TestWrapTransportGeneratesSpanIDWhenScopeHasNone(t *testing.T) {
	srv, got := captureHeader(t)

	scope := logtide.NewScope(10)
	scope.SetTraceContext("4bf92f3577b34da6a3ce929d0e0e4736", "")
	ctx := logtide.WithScope(context.Background(), scope)

	client := &http.Client{Transport: logtide.WrapTransport(nil)}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	resp.Body.Close()

	traceID, spanID, sampled, err := logtide.ParseTraceparent(*got)
	if err != nil {
		t.Fatalf("ParseTraceparent(%q): %v", *got, err)
	}
	if traceID != "4bf92f3577b34da6a3ce929d0e0e4736" || !sampled {
		t.Fatalf("traceparent = %q", *got)
	}
	if len(spanID) != 16 || strings.Count(spanID, "0") == 16 {
		t.Fatalf("span id %q not generated", spanID)
	}
}

func TestWrapTransportNoopWithoutTraceContext(t *testing.T) {
	srv, got := captureHeader(t)

	client := &http.Client{Transport: logtide.WrapTransport(nil)}
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL, nil)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	resp.Body.Close()

	if *got != "" {
		t.Fatalf("traceparent should not be set, got %q", *got)
	}
}

func TestWrapTransportDoesNotOverrideExisting(t *testing.T) {
	srv, got := captureHeader(t)

	scope := logtide.NewScope(10)
	scope.SetTraceContext("4bf92f3577b34da6a3ce929d0e0e4736", "00f067aa0ba902b7")
	ctx := logtide.WithScope(context.Background(), scope)

	client := &http.Client{Transport: logtide.WrapTransport(nil)}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
	req.Header.Set("traceparent", "00-"+strings.Repeat("a", 32)+"-"+strings.Repeat("b", 16)+"-01")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	resp.Body.Close()

	if !strings.Contains(*got, strings.Repeat("a", 32)) {
		t.Fatalf("existing traceparent overridden: %q", *got)
	}
}

func TestWrapTransportUsesSampledFlagOfActiveSpan(t *testing.T) {
	srv, got := captureHeader(t)

	tid, _ := trace.TraceIDFromHex("4bf92f3577b34da6a3ce929d0e0e4736")
	sid, _ := trace.SpanIDFromHex("00f067aa0ba902b7")
	for flags, want := range map[trace.TraceFlags]string{
		0:                  "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-00",
		trace.FlagsSampled: "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01",
	} {
		sc := trace.NewSpanContext(trace.SpanContextConfig{TraceID: tid, SpanID: sid, TraceFlags: flags})
		ctx := trace.ContextWithSpanContext(context.Background(), sc)

		client := &http.Client{Transport: logtide.WrapTransport(nil)}
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("Do: %v", err)
		}
		resp.Body.Close()
		if *got != want {
			t.Errorf("flags %v: traceparent = %q, want %q", flags, *got, want)
		}
	}
}

// A scope marked unsampled says so downstream; an active span still wins.
func TestWrapTransportScopeSampledFlag(t *testing.T) {
	const traceID, spanID = "0af7651916cd43dd8448eb211c80319c", "b7ad6b7169203331"
	var got string
	base := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		got = r.Header.Get("Traceparent")
		return &http.Response{StatusCode: 204, Body: http.NoBody}, nil
	})
	send := func(ctx context.Context) string {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://downstream.invalid", nil)
		res, err := logtide.WrapTransport(base).RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		return got
	}

	scope := logtide.NewScope(1)
	scope.SetTraceContextSampled(traceID, spanID, false)
	ctx := logtide.WithScope(context.Background(), scope)
	if h := send(ctx); h != "00-"+traceID+"-"+spanID+"-00" {
		t.Errorf("unsampled scope: %s", h)
	}
	scope.SetTraceContext(traceID, spanID)
	if h := send(ctx); h != "00-"+traceID+"-"+spanID+"-01" {
		t.Errorf("sampled scope: %s", h)
	}

	scope.SetTraceContextSampled(traceID, spanID, false)
	active := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID: trace.TraceID{1}, SpanID: trace.SpanID{2}, TraceFlags: trace.FlagsSampled,
	})
	if h := send(trace.ContextWithSpanContext(ctx, active)); h != "00-"+active.TraceID().String()+"-"+active.SpanID().String()+"-01" {
		t.Errorf("active span: %s", h)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
