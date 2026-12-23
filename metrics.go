package logtide

import (
	"time"

	"github.com/logtide-dev/logtide-sdk-go/internal/delivery"
)

// Metrics counts what happened to the log entries of a client.
type Metrics struct {
	// LogsSent are the entries in requests the server accepted.
	LogsSent int64
	// LogsDropped are the entries lost for any reason: buffer full, refused,
	// retries used up, left at Close, captured after it.
	LogsDropped int64
	// Errors are the requests that failed.
	Errors int64
	// Retries are the batches put back to be sent again.
	Retries int64
	// CircuitBreakerTrips are the times the circuit breaker opened.
	CircuitBreakerTrips int64
	// AvgLatency is a moving average of the time a request takes.
	AvgLatency time.Duration
}

func metricsFrom(c delivery.Counts) Metrics {
	return Metrics{
		LogsSent: c.Sent, LogsDropped: c.Dropped, Errors: c.Errors, Retries: c.Retries,
		CircuitBreakerTrips: c.Trips, AvgLatency: c.Latency,
	}
}

// Metrics returns the delivery counts of the default transport. A custom
// Transport is not counted.
func (c *Client) Metrics() Metrics {
	if t, ok := c.transport.(*HTTPTransport); ok {
		return metricsFrom(t.stats.Snapshot())
	}
	return Metrics{}
}

// ResetMetrics sets the delivery counts to zero.
func (c *Client) ResetMetrics() {
	if t, ok := c.transport.(*HTTPTransport); ok {
		t.stats.Reset()
	}
}

// countDropped counts an entry captured after Close.
func (c *Client) countDropped() {
	if t, ok := c.transport.(*HTTPTransport); ok {
		t.stats.Drop(1)
	}
}
