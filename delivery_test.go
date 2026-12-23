package logtide_test

import (
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"

	logtide "github.com/logtide-dev/logtide-sdk-go"
	"github.com/logtide-dev/logtide-sdk-go/integrations/otelexport"
)

// ingest is a fake server that can refuse, hang and come back.
type ingest struct {
	mu       sync.Mutex
	answer   func(logs []map[string]any, size int) (status int, retryAfter string)
	logs     []map[string]any
	requests int
	bodies   []int
	compressed int
	paths    []string
	hang     chan struct{}
}

func (s *ingest) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// the log route does not inflate: a compressed batch is refused whole
	if r.Header.Get("Content-Encoding") != "" {
		s.mu.Lock()
		s.requests++
		s.compressed++
		s.mu.Unlock()
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	data, _ := io.ReadAll(r.Body)
	var body struct {
		Logs []map[string]any `json:"logs"`
	}
	_ = json.Unmarshal(data, &body)
	s.mu.Lock()
	s.requests++
	s.bodies = append(s.bodies, len(data))
	s.paths = append(s.paths, r.URL.Path)
	answer, hang := s.answer, s.hang
	s.mu.Unlock()
	if hang != nil {
		select {
		case <-hang:
		case <-r.Context().Done():
		}
		return
	}
	status, retryAfter := 200, ""
	if answer != nil {
		status, retryAfter = answer(body.Logs, len(data))
	}
	if retryAfter != "" {
		w.Header().Set("Retry-After", retryAfter)
	}
	w.WriteHeader(status)
	if status == 200 {
		s.mu.Lock()
		s.logs = append(s.logs, body.Logs...)
		s.mu.Unlock()
	}
}

func (s *ingest) set(f func()) { s.mu.Lock(); defer s.mu.Unlock(); f() }

func (s *ingest) status(code int) {
	s.set(func() { s.answer = func([]map[string]any, int) (int, string) { return code, "" } })
}

func (s *ingest) messages() (out []string) {
	s.set(func() {
		for _, l := range s.logs {
			out = append(out, l["message"].(string))
		}
	})
	return out
}

// connect returns a client with short pauses against a fake server.
func connect(t *testing.T, change func(*logtide.ClientOptions)) (*logtide.Client, *ingest) {
	t.Helper()
	s := &ingest{}
	server := httptest.NewServer(s)
	o := logtide.NewClientOptions()
	o.DSN = strings.Replace(server.URL, "://", "://key@", 1)
	o.Service = "test"
	o.RetryMinBackoff, o.RetryMaxBackoff = 5*time.Millisecond, 20*time.Millisecond
	o.CircuitBreakerTimeout = 20 * time.Millisecond
	o.FlushTimeout = 2 * time.Second
	if change != nil {
		change(&o)
	}
	c, err := logtide.NewClient(o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		c.Close()
		server.CloseClientConnections()
		server.Close()
	})
	return c, s
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for range 600 {
		if ok() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("never: %s", what)
}

var bg = context.Background()

func TestDefaultsOfTheContract(t *testing.T) {
	o := logtide.NewClientOptions()
	if o.BatchSize != 100 || o.FlushInterval != 5*time.Second || o.MaxBufferSize != 20000 ||
		o.MaxBufferBytes != 16<<20 || o.MaxBatchBytes != 5<<20 || o.MaxRetries != 30 ||
		o.RetryMinBackoff != time.Second || o.RetryMaxBackoff != 10*time.Second ||
		o.CircuitBreakerThreshold != 5 || o.CircuitBreakerTimeout != 10*time.Second ||
		o.FlushTimeout != 10*time.Second || o.RequestTimeout != 30*time.Second {
		t.Errorf("%+v", o)
	}
}

func TestServerThatComesBack(t *testing.T) {
	c, s := connect(t, nil)
	s.status(503)
	var want []string
	for i := range 1500 {
		want = append(want, strings.Repeat("x", 1+i%7))
		c.Info(bg, want[i], nil)
	}
	eventually(t, "the breaker opens", func() bool { return c.Metrics().CircuitBreakerTrips > 0 })
	s.set(func() { s.answer = nil })
	eventually(t, "everything arrives", func() bool { return len(s.messages()) == 1500 })
	if got := s.messages(); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Error("order changed")
	}
	m := c.Metrics()
	if m.LogsSent != 1500 || m.LogsDropped != 0 || m.Errors == 0 || m.Retries == 0 {
		t.Errorf("%+v", m)
	}
	c.ResetMetrics()
	if c.Metrics().LogsSent != 0 {
		t.Error("not reset")
	}
}

func TestOneRefusedEntry(t *testing.T) {
	for _, status := range []int{400, 413} {
		c, s := connect(t, func(o *logtide.ClientOptions) { o.BatchSize = 1000; o.FlushInterval = time.Hour })
		s.set(func() {
			s.answer = func(logs []map[string]any, _ int) (int, string) {
				for _, l := range logs {
					if l["message"] == "bad" {
						return status, ""
					}
				}
				return 200, ""
			}
		})
		for i := range 999 {
			c.Info(bg, "ok", map[string]any{"i": i})
			if i == 500 {
				c.Info(bg, "bad", nil)
			}
		}
		eventually(t, "the rest arrives", func() bool { return len(s.messages()) == 999 })
		if s.set(func() {}); s.requests >= 30 || c.Metrics().LogsDropped != 1 {
			t.Errorf("%d: %d requests, %+v", status, s.requests, c.Metrics())
		}
	}
}

func TestUnauthorisedIsNotRetried(t *testing.T) {
	var debug safeBuffer
	c, s := connect(t, func(o *logtide.ClientOptions) { o.DebugWriter = &debug })
	s.status(401)
	for range 3 {
		c.Info(bg, "x", nil)
		c.Flush(bg)
	}
	if s.set(func() {}); s.requests != 3 || c.Metrics().LogsDropped != 3 {
		t.Errorf("%d requests, %+v", s.requests, c.Metrics())
	}
	if n := strings.Count(debug.String(), "API key"); n != 1 {
		t.Errorf("%d warnings: %s", n, debug.String())
	}
}

type safeBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *safeBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *safeBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func TestRetryAfterHeader(t *testing.T) {
	for _, header := range []string{"40", time.Now().Add(time.Minute).UTC().Format(http.TimeFormat)} {
		c, s := connect(t, func(o *logtide.ClientOptions) { o.BatchSize = 1 })
		s.set(func() { s.answer = func([]map[string]any, int) (int, string) { return 429, header } })
		c.Info(bg, "x", nil)
		time.Sleep(200 * time.Millisecond)
		if s.set(func() {}); s.requests != 1 {
			t.Errorf("Retry-After %q: %d requests", header, s.requests)
		}
		s.set(func() { s.answer = nil })
		// an explicit flush may try earlier
		if !c.Flush(bg) || len(s.messages()) != 1 {
			t.Errorf("Retry-After %q: not flushed", header)
		}
	}
}

func TestServerThatNeverAnswers(t *testing.T) {
	c, s := connect(t, func(o *logtide.ClientOptions) { o.BatchSize = 1; o.RequestTimeout = 100 * time.Millisecond })
	s.set(func() { s.hang = make(chan struct{}) })
	c.Info(bg, "x", nil)
	eventually(t, "the request is given up", func() bool { return c.Metrics().Errors > 0 })
	s.set(func() { s.hang = nil })
	eventually(t, "it arrives later", func() bool { return len(s.messages()) == 1 })
}

// The timeout applies to a client of the caller's that has none.
func TestOwnHTTPClientGetsATimeout(t *testing.T) {
	c, s := connect(t, func(o *logtide.ClientOptions) {
		o.BatchSize, o.RequestTimeout, o.HTTPClient = 1, 100*time.Millisecond, &http.Client{}
	})
	s.set(func() { s.hang = make(chan struct{}) })
	c.Info(bg, "x", nil)
	eventually(t, "the request is given up", func() bool { return c.Metrics().Errors > 0 })
}

func TestCaptureNeverWaits(t *testing.T) {
	c, s := connect(t, func(o *logtide.ClientOptions) { o.BatchSize = 1 })
	s.set(func() { s.hang = make(chan struct{}) })
	c.Info(bg, "x", nil)
	flushed := make(chan bool)
	go func() { flushed <- c.Flush(bg) }()
	closed := make(chan struct{})
	time.Sleep(20 * time.Millisecond)
	go func() { c.Close(); close(closed) }()
	time.Sleep(20 * time.Millisecond)
	start := time.Now()
	c.Info(bg, "y", nil)
	if time.Since(start) > 200*time.Millisecond {
		t.Errorf("capture waited %v", time.Since(start))
	}
	for _, done := range []<-chan struct{}{closed} {
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("close did not return")
		}
	}
	<-flushed
}

func TestCaptureAfterCloseIsCounted(t *testing.T) {
	c, s := connect(t, nil)
	c.Close()
	c.Close()
	c.Info(bg, "x", nil)
	c.CaptureError(bg, io.EOF, nil)
	c.CaptureEntry(bg, &logtide.LogEntry{Message: "y"})
	if m := c.Metrics(); m.LogsDropped != 3 || s.requests != 0 {
		t.Errorf("%+v, %d requests", m, s.requests)
	}
}

type panics struct{}

func (panics) MarshalJSON() ([]byte, error) { panic("boom") }

func TestEntriesThatCannotBeSerialised(t *testing.T) {
	c, s := connect(t, nil)
	cycle := map[string]any{"name": "a"}
	cycle["self"] = cycle
	list := []any{nil}
	list[0] = list
	c.Info(bg, "before", nil)
	c.Info(bg, "bad", map[string]any{
		"cycle": cycle, "list": list, "channel": make(chan int), "func": func() {},
		"nan": math.NaN(), "panics": panics{}, "kept": "yes",
	})
	c.AddEventProcessor(func(e *logtide.LogEntry, _ *logtide.EventHint) *logtide.LogEntry { return e })
	c.Info(bg, "after", nil)
	if !c.Flush(bg) {
		t.Fatal("not flushed")
	}
	if got := strings.Join(s.messages(), ","); got != "before,bad,after" {
		t.Fatalf("received %s", got)
	}
	data, _ := json.Marshal(s.logs[1]["metadata"])
	for _, want := range []string{`"kept":"yes"`, "[circular]", "[unreadable]", `"name":"a"`} {
		if !strings.Contains(string(data), want) {
			t.Errorf("%s missing from %s", want, data)
		}
	}
}

// What the caller does with a map after logging it changes nothing.
func TestEntriesAreSerialisedAtCapture(t *testing.T) {
	c, s := connect(t, nil)
	m := map[string]any{"v": "first"}
	c.Info(bg, "x", m)
	m["v"] = "second"
	c.Flush(bg)
	if got := s.logs[0]["metadata"].(map[string]any)["v"]; got != "first" {
		t.Errorf("sent %v", got)
	}
}

func TestHugeEntryIsTrimmed(t *testing.T) {
	c, s := connect(t, nil)
	c.Info(bg, "x", map[string]any{"blob": strings.Repeat("a", 300<<10), "kept": 1})
	c.Flush(bg)
	md := s.logs[0]["metadata"].(map[string]any)
	if s.bodies[0] > 100<<10 || md["_truncated"] != true || md["kept"] != 1.0 {
		t.Errorf("%d bytes, %v", s.bodies[0], md["_truncated"])
	}
}

// Batches over 1 MiB go as they are, and one over maxBatchBytes is split.
func TestRequestSizes(t *testing.T) {
	c, s := connect(t, func(o *logtide.ClientOptions) { o.BatchSize = 1000; o.FlushInterval = time.Hour })
	for range 2500 {
		c.Info(bg, strings.Repeat("m", 3000), nil)
	}
	for range 100 {
		c.Info(bg, strings.Repeat("M", 90<<10), nil)
	}
	if !c.Flush(bg) || len(s.messages()) != 2600 {
		t.Fatalf("received %d, %+v", len(s.messages()), c.Metrics())
	}
	over := 0
	s.set(func() {
		for _, size := range s.bodies {
			if size > 5<<20 {
				t.Errorf("body of %d bytes", size)
			}
			if size > 1<<20 {
				over++
			}
		}
	})
	if over == 0 || s.compressed != 0 || c.Metrics().LogsDropped != 0 {
		t.Errorf("%d bodies over 1 MiB, %d compressed, %+v", over, s.compressed, c.Metrics())
	}
}

func TestDSNThatAlreadyEndsInTheEndpoint(t *testing.T) {
	c, s := connect(t, func(o *logtide.ClientOptions) { o.DSN += "/api/v1/ingest" })
	c.Info(bg, "x", nil)
	c.Flush(bg)
	if len(s.paths) != 1 || s.paths[0] != "/api/v1/ingest" {
		t.Errorf("%v", s.paths)
	}
}

// A refused key is warned about once for logs and spans together.
func TestUnauthorisedWarnedOncePerClient(t *testing.T) {
	for range 2 {
		var debug safeBuffer
		s := &ingest{}
		server := httptest.NewServer(s)
		s.status(401)
		spans := otelexport.New()
		client, err := logtide.NewClient(logtide.ClientOptions{
			DSN: strings.Replace(server.URL, "://", "://key@", 1), Service: "s", DebugWriter: &debug,
			Integrations: func(d []logtide.Integration) []logtide.Integration { return append(d, spans) },
		})
		if err != nil {
			t.Fatal(err)
		}
		tp := sdktrace.NewTracerProvider(sdktrace.WithBatcher(spans.Exporter()))
		client.Info(bg, "x", nil)
		client.Flush(bg)
		_, span := tp.Tracer("t").Start(bg, "op")
		span.End()
		_ = tp.Shutdown(bg)
		client.Close()
		server.Close()
		if n := strings.Count(debug.String(), "API key"); n != 1 {
			t.Errorf("%d warnings: %s", n, debug.String())
		}
	}
}
