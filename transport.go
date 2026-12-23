package logtide

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"

	"github.com/logtide-dev/logtide-sdk-go/internal/delivery"
	"github.com/logtide-dev/logtide-sdk-go/internal/httpclient"
)

// drainAndClose drains and closes a response body so the underlying TCP
// connection is returned to the pool and can be reused.
func drainAndClose(body io.ReadCloser) {
	io.Copy(io.Discard, body) //nolint:errcheck
	body.Close()              //nolint:errcheck
}

// Transport dispatches log entries to a backend.
// Implementations must be safe for concurrent use.
type Transport interface {
	// Send enqueues entry for delivery. It must not block the caller.
	Send(entry *LogEntry)

	// Flush blocks until all buffered entries are delivered or ctx is cancelled.
	// Returns true if all entries were flushed before ctx expired.
	Flush(ctx context.Context) bool

	// Close flushes and releases any resources. Safe to call multiple times.
	Close()
}

// NoopTransport discards all log entries. Useful in tests.
type NoopTransport struct{}

func (NoopTransport) Send(*LogEntry)              {}
func (NoopTransport) Flush(context.Context) bool  { return true }
func (NoopTransport) Close()                      {}

// HTTPTransport is the default Transport. It buffers entries and delivers them
// in batches to the LogTide ingest endpoint from one goroutine, keeping them
// while the server is away.
type HTTPTransport struct {
	queue *delivery.Queue[[]byte]
	stats *delivery.Stats
	debug io.Writer
}

const (
	bodyStart = `{"logs":[`
	bodyEnd   = `]}`
)

// newHTTPTransport constructs an HTTPTransport from the resolved DSN and options.
// It is called by NewClient.
func newHTTPTransport(dsn *DSN, opts ClientOptions) *HTTPTransport {
	hc := httpclient.New(dsn.APIKey, httpclient.Options{
		Timeout: opts.RequestTimeout,
		Version: sdkVersion,
		Inner:   opts.HTTPClient, // nil means build a default client
	})
	t := &HTTPTransport{stats: &delivery.Stats{}, debug: opts.DebugWriter}
	ingestURL := dsn.IngestURL()
	// a new client says it again
	delivery.ForgetRefusal(dsn.APIKey)

	send := func(ctx context.Context, entries [][]byte) delivery.Result {
		body := append([]byte(bodyStart), bytes.Join(entries, []byte(","))...)
		body = append(body, bodyEnd...)
		// never compressed: the log route does not inflate a body. MaxBatchBytes
		// keeps it under what the server accepts.
		resp, err := hc.Post(ctx, ingestURL, body)
		if err != nil {
			logDebug(t.debug, "send failed: %v", err)
			return delivery.Result{Outcome: delivery.Retry}
		}
		defer drainAndClose(resp.Body)
		result := delivery.Status(resp.StatusCode, resp.Header)
		switch {
		case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
			if delivery.FirstRefusal(dsn.APIKey) {
				logDebug(t.debug, "the server refused the API key (status %d): what it refuses is dropped", resp.StatusCode)
			}
		case result.Outcome != delivery.Delivered:
			logDebug(t.debug, "ingest error: status %d", resp.StatusCode)
		}
		return result
	}

	t.queue = delivery.New(delivery.Config[[]byte]{
		Send:          send,
		BatchSize:     opts.BatchSize,
		MaxItems:      opts.MaxBufferSize,
		MaxBytes:      opts.MaxBufferBytes,
		MaxBatchBytes: opts.MaxBatchBytes - len(bodyStart) - len(bodyEnd),
		MaxRetries:    opts.MaxRetries,
		Threshold:     opts.CircuitBreakerThreshold,
		RetryDelay:    opts.RetryMinBackoff,
		MaxDelay:      opts.RetryMaxBackoff,
		Reset:         opts.CircuitBreakerTimeout,
		Interval:      opts.FlushInterval,
		Timeout:       opts.RequestTimeout,
		FlushTimeout:  opts.FlushTimeout,
		Stats:         t.stats,
		Logf:          func(format string, args ...any) { logDebug(t.debug, format, args...) },
	})
	return t
}

// Send implements Transport. It serialises the entry and never waits for the
// network.
func (t *HTTPTransport) Send(entry *LogEntry) {
	data, err := encodeEntry(entry)
	if err != nil {
		t.stats.Drop(1)
		logDebug(t.debug, "dropped an entry that cannot be serialised: %v", err)
		return
	}
	// one byte for the comma that joins it to the next
	t.queue.Add(data, len(data)+1)
}

// Flush implements Transport.
func (t *HTTPTransport) Flush(ctx context.Context) bool {
	return t.queue.Flush(ctx)
}

// Close implements Transport.
func (t *HTTPTransport) Close() {
	t.queue.Close(context.Background())
}

func logDebug(w io.Writer, format string, args ...any) {
	if w == nil {
		return
	}
	_, _ = fmt.Fprintf(w, "[logtide] "+format+"\n", args...)
}
