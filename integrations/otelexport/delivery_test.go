package otelexport_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	coltrace "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/protobuf/proto"

	logtide "github.com/logtide-dev/logtide-sdk-go"
	"github.com/logtide-dev/logtide-sdk-go/integrations/otelexport"
)

// otlp is a fake trace endpoint that can fail and come back.
type otlp struct {
	mu       sync.Mutex
	status   func(names []string) int
	names    []string
	sizes    []int
	requests int
}

func (s *otlp) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	req := &coltrace.ExportTraceServiceRequest{}
	_ = proto.Unmarshal(body, req)
	var names []string
	for _, rs := range req.ResourceSpans {
		for _, ss := range rs.ScopeSpans {
			for _, span := range ss.Spans {
				names = append(names, span.Name)
			}
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests++
	s.sizes = append(s.sizes, len(names))
	code := 200
	if s.status != nil {
		code = s.status(names)
	}
	if code == 200 {
		s.names = append(s.names, names...)
	}
	w.WriteHeader(code)
}

func (s *otlp) set(status func([]string) int) { s.mu.Lock(); s.status = status; s.mu.Unlock() }

func (s *otlp) got() (int, int, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	largest := 0
	for _, n := range s.sizes {
		largest = max(largest, n)
	}
	return len(s.names), s.requests, largest
}

func code(c int) func([]string) int { return func([]string) int { return c } }

// traced returns a provider whose spans go to a fake server, with short pauses.
func traced(t *testing.T) (*sdktrace.TracerProvider, *otlp, *logtide.Client) {
	t.Helper()
	s := &otlp{}
	server := httptest.NewServer(s)
	integration := otelexport.New()
	o := logtide.NewClientOptions()
	o.DSN = strings.Replace(server.URL, "://", "://key@", 1)
	o.Service = "test"
	o.RetryMinBackoff, o.RetryMaxBackoff = 5*time.Millisecond, 20*time.Millisecond
	o.CircuitBreakerTimeout = 20 * time.Millisecond
	o.MaxRetries = 10000 // the pauses are a thousandth of the real ones
	o.FlushTimeout = 2 * time.Second
	o.Integrations = func(d []logtide.Integration) []logtide.Integration { return append(d, integration) }
	client, err := logtide.NewClient(o)
	if err != nil {
		t.Fatal(err)
	}
	tp := sdktrace.NewTracerProvider(sdktrace.WithBatcher(integration.Exporter(), sdktrace.WithBatchTimeout(5*time.Millisecond)))
	t.Cleanup(func() {
		_ = tp.Shutdown(context.Background())
		client.Close()
		server.Close()
	})
	otelexport.ResetMetrics()
	return tp, s, client
}

func spans(tp *sdktrace.TracerProvider, name string, n int) {
	for range n {
		_, span := tp.Tracer("t").Start(context.Background(), name)
		span.End()
	}
}

func within(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for range 1000 {
		if ok() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("never: %s", what)
}

func TestSpansSurviveAnOutage(t *testing.T) {
	tp, s, _ := traced(t)
	s.set(code(503))
	// more than the queue of the batch processor holds, in waves
	for range 10 {
		spans(tp, "op", 500)
		time.Sleep(100 * time.Millisecond)
	}
	started := time.Now()
	_ = tp.ForceFlush(context.Background())
	if time.Since(started) > 3*time.Second {
		t.Errorf("flush took %v", time.Since(started))
	}
	s.set(nil)
	within(t, "everything arrives", func() bool { n, _, _ := s.got(); return n == 5000 })
	if _, _, largest := s.got(); largest > 1000 {
		t.Errorf("request of %d spans", largest)
	}
	if m := otelexport.Metrics(); m.SpansSent != 5000 || m.SpansDropped != 0 || m.Errors == 0 {
		t.Errorf("%+v", m)
	}
}

func TestOneRefusedSpan(t *testing.T) {
	tp, s, _ := traced(t)
	s.set(func(names []string) int {
		for _, n := range names {
			if n == "bad" {
				return 400
			}
		}
		return 200
	})
	spans(tp, "op", 200)
	spans(tp, "bad", 1)
	spans(tp, "op", 200)
	_ = tp.ForceFlush(context.Background())
	within(t, "the rest arrives", func() bool { n, _, _ := s.got(); return n == 400 })
	if m := otelexport.Metrics(); m.SpansDropped != 1 {
		t.Errorf("%+v", m)
	}
}

func TestSpanThatCannotBeSerialised(t *testing.T) {
	tp, s, _ := traced(t)
	spans(tp, "op", 5)
	_, span := tp.Tracer("t").Start(context.Background(), "broken")
	span.SetAttributes(attribute.String("k", "\xff\xfe"))
	span.End()
	spans(tp, "op", 5)
	_ = tp.ForceFlush(context.Background())
	within(t, "the rest arrives", func() bool { n, _, _ := s.got(); return n == 10 })
	if m := otelexport.Metrics(); m.SpansDropped != 1 {
		t.Errorf("%+v", m)
	}
}

func TestRefusedKeyDropsSpans(t *testing.T) {
	tp, s, _ := traced(t)
	s.set(code(401))
	spans(tp, "op", 10)
	_ = tp.ForceFlush(context.Background())
	time.Sleep(100 * time.Millisecond)
	if _, requests, _ := s.got(); requests != 1 {
		t.Errorf("%d requests", requests)
	}
	if m := otelexport.Metrics(); m.SpansDropped != 10 {
		t.Errorf("%+v", m)
	}
}

func TestShutdownWhileDownAndAfter(t *testing.T) {
	tp, s, _ := traced(t)
	s.set(code(503))
	spans(tp, "op", 10)
	started := time.Now()
	_ = tp.Shutdown(context.Background())
	if time.Since(started) > 4*time.Second {
		t.Errorf("shutdown took %v", time.Since(started))
	}
	if m := otelexport.Metrics(); m.SpansDropped != 10 {
		t.Errorf("%+v", m)
	}
}

func TestShutdownDeliversWithTheServerBack(t *testing.T) {
	tp, s, _ := traced(t)
	s.set(code(503))
	spans(tp, "op", 10)
	_ = tp.ForceFlush(context.Background())
	s.set(nil)
	_ = tp.Shutdown(context.Background())
	if n, _, _ := s.got(); n != 10 {
		t.Errorf("%d spans", n)
	}
}
