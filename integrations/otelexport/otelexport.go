// Package otelexport exports OpenTelemetry spans to LogTide as OTLP traces.
//
// For a new setup, ConfigureTracing builds the whole TracerProvider in one
// call. To keep an existing provider, register the integration's Exporter.
//
// Usage:
//
//	integration := otelexport.New()
//	flush := logtide.Init(logtide.ClientOptions{
//	    DSN:     "https://lp_abc@api.logtide.dev",
//	    Service: "my-service",
//	    Integrations: func(defaults []logtide.Integration) []logtide.Integration {
//	        return append(defaults, integration)
//	    },
//	})
//	defer flush()
//
//	// Register the span exporter with your TracerProvider:
//	tp := sdktrace.NewTracerProvider(
//	    sdktrace.WithBatcher(integration.Exporter()),
//	)
package otelexport

import (
	"context"
	"sync"

	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"

	logtide "github.com/logtide-dev/logtide-sdk-go"
)

// Exporter implements sdktrace.SpanExporter.
//
// Completed spans are sent as real OTLP traces to {base}/v1/otlp/traces with
// the X-API-Key header, using the official OTLP/HTTP exporter. Links, events,
// status, kind and instrumentation scope are preserved, and the resource gets
// the service name, environment and release of the client. The exporter is
// created on first use, so it can be handed to a TracerProvider before or
// after Init.
type Exporter struct {
	mu      sync.Mutex
	client  *logtide.Client
	otlp    sdktrace.SpanExporter
	lastIn  *resource.Resource
	lastOut *resource.Resource
}

// ExportSpans implements sdktrace.SpanExporter.
func (e *Exporter) ExportSpans(ctx context.Context, spans []sdktrace.ReadOnlySpan) error {
	return e.exportSpans(ctx, spans)
}

// Shutdown implements sdktrace.SpanExporter. It sends the buffered spans within
// ctx; spans exported afterwards are dropped and counted.
func (e *Exporter) Shutdown(ctx context.Context) error {
	e.mu.Lock()
	// the exporter is kept: closed, it counts what comes late
	c, inner := e.client, e.otlp
	e.mu.Unlock()
	var err error
	if inner != nil {
		err = inner.Shutdown(ctx)
	}
	if c != nil {
		c.Flush(ctx)
	}
	return err
}

// Integration implements logtide.Integration and holds the Exporter reference.
// Call Exporter() after Setup has been called to obtain the configured exporter.
type Integration struct {
	exporter *Exporter
}

// New creates an Integration. Register it in ClientOptions.Integrations, then
// call Exporter() after Init to obtain the configured sdktrace.SpanExporter.
func New() *Integration {
	return &Integration{exporter: &Exporter{}}
}

// Name implements logtide.Integration.
func (i *Integration) Name() string { return "OTelSpanExport" }

// Setup implements logtide.Integration. Stores the client reference in the Exporter.
func (i *Integration) Setup(client *logtide.Client) {
	i.exporter.mu.Lock()
	i.exporter.client = client
	i.exporter.otlp = nil
	i.exporter.mu.Unlock()
}

// Exporter returns the sdktrace.SpanExporter backed by this integration's Client.
// Register it with sdktrace.NewTracerProvider(sdktrace.WithBatcher(integration.Exporter())).
func (i *Integration) Exporter() *Exporter {
	return i.exporter
}
