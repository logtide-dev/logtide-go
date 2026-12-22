package otelexport

// Spans are buffered and sent like logs: kept while the server is away, in
// order, with the limits of the client. The OpenTelemetry exporter underneath
// makes one attempt per request.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"

	logtide "github.com/logtide-dev/logtide-sdk-go"
	"github.com/logtide-dev/logtide-sdk-go/internal/delivery"
)

const (
	// spanBatch is the number of spans of one request.
	spanBatch = 512
	// exportWait is how long an export waits for a slow server before leaving
	// the spans to the buffer, so that the batch processor keeps draining.
	exportWait = 5 * time.Second
)

var spanStats = &delivery.Stats{}

var errBuffered = errors.New("logtide: otelexport: spans not delivered yet, or refused")

// SpanMetrics counts what happened to the spans of every exporter of the
// process.
type SpanMetrics struct {
	SpansSent int64
	// SpansDropped are the spans lost for any reason: buffer full, refused,
	// retries used up, left at Shutdown, exported after it.
	SpansDropped        int64
	Errors              int64
	Retries             int64
	CircuitBreakerTrips int64
	AvgLatency          time.Duration
}

// Metrics returns the delivery counts of the spans.
func Metrics() SpanMetrics {
	c := spanStats.Snapshot()
	return SpanMetrics{
		SpansSent: c.Sent, SpansDropped: c.Dropped, Errors: c.Errors, Retries: c.Retries,
		CircuitBreakerTrips: c.Trips, AvgLatency: c.Latency,
	}
}

// ResetMetrics sets the delivery counts of the spans to zero.
func ResetMetrics() { spanStats.Reset() }

type answerKey struct{}

// answer is what one request got back, which the OpenTelemetry exporter does
// not tell.
type answer struct {
	sent   bool
	status int
	header http.Header
}

type recorder struct{ base http.RoundTripper }

func (r recorder) RoundTrip(req *http.Request) (*http.Response, error) {
	a, _ := req.Context().Value(answerKey{}).(*answer)
	if a != nil {
		a.sent = true
	}
	res, err := r.base.RoundTrip(req)
	if a != nil && res != nil {
		a.status, a.header = res.StatusCode, res.Header.Clone()
	}
	return res, err
}

// bufferedExporter implements sdktrace.SpanExporter.
type bufferedExporter struct {
	inner sdktrace.SpanExporter
	queue *delivery.Queue[sdktrace.ReadOnlySpan]
}

// newOTLPExporter builds the official OTLP/HTTP trace exporter pointed at a
// LogTide instance, behind the buffer. limits are the options of a client.
func newOTLPExporter(endpoint, apiKey string, limits logtide.ClientOptions) (sdktrace.SpanExporter, error) {
	client := &http.Client{}
	if limits.HTTPClient != nil {
		copied := *limits.HTTPClient
		client = &copied
	}
	base := client.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	client.Transport = recorder{base}

	inner, err := otlptracehttp.New(context.Background(),
		otlptracehttp.WithEndpointURL(endpoint),
		otlptracehttp.WithHeaders(map[string]string{"X-API-Key": apiKey}),
		otlptracehttp.WithHTTPClient(client),
		otlptracehttp.WithRetry(otlptracehttp.RetryConfig{Enabled: false}),
	)
	if err != nil {
		return nil, err
	}

	logf := func(format string, args ...any) {
		if limits.DebugWriter != nil {
			writeDebug(limits.DebugWriter, format, args...)
		}
	}
	warned := false
	send := func(ctx context.Context, spans []sdktrace.ReadOnlySpan) delivery.Result {
		a := &answer{}
		err := inner.ExportSpans(context.WithValue(ctx, answerKey{}, a), spans)
		switch {
		case a.status != 0:
			result := delivery.Status(a.status, a.header)
			if (a.status == http.StatusUnauthorized || a.status == http.StatusForbidden) && !warned {
				// send is only ever called by one goroutine
				warned = true
				logf("the server refused the API key (status %d): spans are dropped", a.status)
			}
			return result
		case err == nil:
			return delivery.Result{}
		case !a.sent && ctx.Err() == nil:
			// it could not even be encoded: find the span at fault
			return delivery.Result{Outcome: delivery.Refused}
		default:
			logf("span export failed: %v", err)
			return delivery.Result{Outcome: delivery.Retry}
		}
	}

	return &bufferedExporter{inner: inner, queue: delivery.New(delivery.Config[sdktrace.ReadOnlySpan]{
		Send:          send,
		BatchSize:     spanBatch,
		MaxItems:      limits.MaxBufferSize,
		MaxBytes:      limits.MaxBufferBytes,
		MaxBatchBytes: limits.MaxBatchBytes,
		MaxRetries:    limits.MaxRetries,
		Threshold:     limits.CircuitBreakerThreshold,
		RetryDelay:    limits.RetryMinBackoff,
		MaxDelay:      limits.RetryMaxBackoff,
		Reset:         limits.CircuitBreakerTimeout,
		Interval:      limits.FlushInterval,
		Timeout:       limits.RequestTimeout,
		FlushTimeout:  limits.FlushTimeout,
		Stats:         spanStats,
		Logf:          logf,
	})}, nil
}

func writeDebug(w io.Writer, format string, args ...any) {
	_, _ = fmt.Fprintf(w, "[logtide] "+format+"\n", args...)
}

// ExportSpans buffers the spans and waits for them while the server answers.
func (b *bufferedExporter) ExportSpans(ctx context.Context, spans []sdktrace.ReadOnlySpan) error {
	if len(spans) == 0 {
		return nil
	}
	for _, s := range spans {
		b.queue.Add(s, spanSize(s))
	}
	ctx, cancel := context.WithTimeout(ctx, exportWait)
	defer cancel()
	if !b.queue.Deliver(ctx) {
		return errBuffered
	}
	return nil
}

// Shutdown sends what is buffered, within ctx, and counts what is left.
func (b *bufferedExporter) Shutdown(ctx context.Context) error {
	sent := b.queue.Close(ctx)
	err := b.inner.Shutdown(ctx)
	if !sent && err == nil {
		err = errBuffered
	}
	return err
}

// spanSize estimates the bytes a span takes in a request.
func spanSize(s sdktrace.ReadOnlySpan) int {
	size := 120 + len(s.Name()) + len(s.Status().Description)
	for _, kv := range s.Attributes() {
		size += 8 + len(kv.Key) + len(kv.Value.String())
	}
	for _, e := range s.Events() {
		size += 24 + len(e.Name)
		for _, kv := range e.Attributes {
			size += 8 + len(kv.Key) + len(kv.Value.String())
		}
	}
	for _, l := range s.Links() {
		size += 40
		for _, kv := range l.Attributes {
			size += 8 + len(kv.Key) + len(kv.Value.String())
		}
	}
	return size
}
