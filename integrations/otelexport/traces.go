package otelexport

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/instrumentation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"

	logtide "github.com/logtide-dev/logtide-sdk-go"
	"github.com/logtide-dev/logtide-sdk-go/internal/closing"
)

// TracesPath is the OTLP/HTTP traces endpoint of a LogTide instance.
const TracesPath = "/v1/otlp/traces"

// scopeName is the instrumentation scope reported for spans whose tracer has
// no name of its own.
const scopeName = "logtide-go"

// tracesEndpoint returns the OTLP traces URL for a parsed DSN.
func tracesEndpoint(d *logtide.DSN) string {
	return d.Scheme + "://" + d.Host + d.Path + TracesPath
}

// exportSpans sends spans through the lazily built OTLP exporter.
func (e *Exporter) exportSpans(ctx context.Context, spans []sdktrace.ReadOnlySpan) (err error) {
	defer func() {
		// Telemetry never breaks the host application.
		if r := recover(); r != nil {
			err = fmt.Errorf("logtide: otelexport: %v", r)
		}
	}()
	inner, c := e.inner()
	if inner == nil || len(spans) == 0 {
		return nil
	}
	out := make([]sdktrace.ReadOnlySpan, len(spans))
	for i, s := range spans {
		out[i] = &wrappedSpan{ReadOnlySpan: s, exp: e, client: c}
	}
	return inner.ExportSpans(ctx, out)
}

// inner returns the OTLP exporter for the current client, creating it on first
// use. It returns nil when the client has no DSN (custom transport only).
func (e *Exporter) inner() (sdktrace.SpanExporter, *logtide.Client) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.client == nil {
		return nil, nil
	}
	if e.otlp != nil {
		return e.otlp, e.client
	}
	o := e.client.Options()
	if o.DSN == "" {
		return nil, e.client
	}
	d, err := logtide.ParseDSN(o.DSN)
	if err != nil {
		return nil, e.client
	}
	exp, err := newOTLPExporter(tracesEndpoint(d), d.APIKey, o)
	if err != nil {
		return nil, e.client
	}
	e.otlp = exp
	return exp, e.client
}

// scopeFiller wraps an exporter so that spans always carry an instrumentation
// scope name and version.
type scopeFiller struct{ sdktrace.SpanExporter }

func (f scopeFiller) ExportSpans(ctx context.Context, spans []sdktrace.ReadOnlySpan) error {
	out := make([]sdktrace.ReadOnlySpan, len(spans))
	for i, s := range spans {
		out[i] = &scopedSpan{ReadOnlySpan: s}
	}
	return f.SpanExporter.ExportSpans(ctx, out)
}

type scopedSpan struct{ sdktrace.ReadOnlySpan }

func (w *scopedSpan) InstrumentationScope() instrumentation.Scope {
	return fillScope(w.ReadOnlySpan.InstrumentationScope())
}

// InstrumentationLibrary is part of sdktrace.ReadOnlySpan.
func (w *scopedSpan) InstrumentationLibrary() instrumentation.Library { //nolint:staticcheck // required by the interface
	return w.InstrumentationScope()
}

func fillScope(sc instrumentation.Scope) instrumentation.Scope {
	if sc.Name == "" {
		sc.Name = scopeName
	}
	if sc.Version == "" {
		sc.Version = logtide.Version
	}
	return sc
}

// wrappedSpan overrides the resource and scope of a span so that it always
// carries the service identity configured on the client and a scope name and
// version.
type wrappedSpan struct {
	sdktrace.ReadOnlySpan
	exp    *Exporter
	client *logtide.Client
}

func (w *wrappedSpan) Resource() *resource.Resource {
	return w.exp.mergeResource(w.ReadOnlySpan.Resource(), w.client.Options())
}

func (w *wrappedSpan) InstrumentationScope() instrumentation.Scope {
	return fillScope(w.ReadOnlySpan.InstrumentationScope())
}

// InstrumentationLibrary is part of sdktrace.ReadOnlySpan.
func (w *wrappedSpan) InstrumentationLibrary() instrumentation.Library { //nolint:staticcheck // required by the interface
	return w.InstrumentationScope()
}

// mergeResource fills service.name (when absent or the SDK default
// "unknown_service"), deployment.environment and service.version from the
// client options. Attributes the application set explicitly are kept.
func (e *Exporter) mergeResource(in *resource.Resource, o logtide.ClientOptions) *resource.Resource {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.lastIn == in && e.lastOut != nil {
		return e.lastOut
	}
	var attrs []attribute.KeyValue
	have := map[attribute.Key]bool{}
	if in != nil {
		for _, kv := range in.Attributes() {
			if kv.Key == "service.name" && strings.HasPrefix(kv.Value.AsString(), "unknown_service") {
				continue
			}
			have[kv.Key] = true
			attrs = append(attrs, kv)
		}
	}
	add := func(k, v string) {
		if v != "" && !have[attribute.Key(k)] {
			attrs = append(attrs, attribute.String(k, v))
		}
	}
	add("service.name", o.Service)
	add("service.version", o.Release)
	add("deployment.environment", o.Environment)
	add("host.name", hostName(o))
	schema := ""
	if in != nil {
		schema = in.SchemaURL()
	}
	out := resource.NewWithAttributes(schema, attrs...)
	e.lastIn, e.lastOut = in, out
	return out
}

// closer finishes what the SDK still has open when the provider shuts down.
type closer struct{}

func (closer) OnStart(context.Context, sdktrace.ReadWriteSpan) {}
func (closer) OnEnd(sdktrace.ReadOnlySpan)                     {}
func (closer) ForceFlush(context.Context) error                { return nil }
func (closer) Shutdown(context.Context) error {
	closing.Run()
	return nil
}

// hostName is the host.name of the spans, by the rules of the client's Hostname
// and ServerName options; empty means none.
func hostName(o logtide.ClientOptions) string {
	if o.Hostname != nil {
		return *o.Hostname
	}
	if o.ServerName != "" {
		return o.ServerName
	}
	name, err := os.Hostname()
	if err != nil {
		return ""
	}
	return name
}

// TracingOptions configures ConfigureTracing.
type TracingOptions struct {
	// DSN is the LogTide DSN (https://{api_key}@{host}). Alternatively set
	// APIURL and APIKey. When all three are empty the options of the client
	// created by logtide.Init are used.
	DSN string
	// APIURL is the LogTide base URL, for example https://api.logtide.dev.
	APIURL string
	// APIKey is the project API key sent as X-API-Key.
	APIKey string

	// Service is the service.name resource attribute. Defaults to the service
	// of the client created by logtide.Init.
	Service string
	// Environment sets deployment.environment when not empty.
	Environment string
	// Release sets service.version when not empty.
	Release string

	// SampleRate is the fraction of new traces to keep, in [0, 1]. nil keeps
	// every trace. Use SampleRate(0.1) style helpers: see Rate.
	SampleRate *float64

	// HTTPClient overrides the http.Client used to reach LogTide.
	HTTPClient *http.Client

	// SkipGlobal leaves the global tracer provider and propagator untouched.
	SkipGlobal bool
}

// Rate returns a pointer to v, for TracingOptions.SampleRate.
func Rate(v float64) *float64 { return &v }

// ConfigureTracing builds an OpenTelemetry TracerProvider that exports spans to
// LogTide in one call:
//
//	tp, err := otelexport.ConfigureTracing(otelexport.TracingOptions{
//	    DSN:         "https://lp_abc@api.logtide.dev",
//	    Service:     "checkout",
//	    Environment: "production",
//	    Release:     "1.4.0",
//	    SampleRate:  otelexport.Rate(0.2),
//	})
//	if err != nil { ... }
//	defer tp.Shutdown(ctx)
//
// The provider batches spans to POST {base}/v1/otlp/traces with the X-API-Key
// header, carries service.name, service.version and deployment.environment on
// its resource, and samples with NewSampler. Unless SkipGlobal is set it is
// registered as the global provider together with a W3C trace context and
// baggage propagator, which is what integrations/nethttp and WrapTransport use.
// Logs captured in a span context carry its trace_id and span_id.
func ConfigureTracing(opts TracingOptions) (*sdktrace.TracerProvider, error) {
	if c := logtide.CurrentHub().Client(); c != nil {
		co := c.Options()
		if opts.DSN == "" && opts.APIURL == "" && opts.APIKey == "" {
			opts.DSN = co.DSN
		}
		if opts.Service == "" {
			opts.Service = co.Service
		}
		if opts.Environment == "" {
			opts.Environment = co.Environment
		}
		if opts.Release == "" {
			opts.Release = co.Release
		}
		if opts.HTTPClient == nil {
			opts.HTTPClient = co.HTTPClient
		}
	}

	// the buffer takes its limits from the client of logtide.Init, if any
	limits := logtide.NewClientOptions()
	if c := logtide.CurrentHub().Client(); c != nil {
		limits = c.Options()
	}
	limits.HTTPClient = opts.HTTPClient

	var endpoint, key string
	switch {
	case opts.DSN != "":
		d, err := logtide.ParseDSN(opts.DSN)
		if err != nil {
			return nil, err
		}
		endpoint, key = tracesEndpoint(d), d.APIKey
	case opts.APIURL != "" && opts.APIKey != "":
		endpoint, key = strings.TrimRight(opts.APIURL, "/")+TracesPath, opts.APIKey
	default:
		return nil, errors.New("logtide: otelexport: either DSN or APIURL and APIKey must be set")
	}
	if opts.Service == "" {
		return nil, errors.New("logtide: otelexport: Service is required")
	}
	rate := 1.0
	if opts.SampleRate != nil {
		rate = *opts.SampleRate
		if rate < 0 || rate > 1 {
			return nil, errors.New("logtide: otelexport: SampleRate must be between 0 and 1")
		}
	}

	exp, err := newOTLPExporter(endpoint, key, limits)
	if err != nil {
		return nil, err
	}

	attrs := []attribute.KeyValue{attribute.String("service.name", opts.Service)}
	if opts.Release != "" {
		attrs = append(attrs, attribute.String("service.version", opts.Release))
	}
	if opts.Environment != "" {
		attrs = append(attrs, attribute.String("deployment.environment", opts.Environment))
	}
	var client logtide.ClientOptions
	if c := logtide.CurrentHub().Client(); c != nil {
		client = c.Options()
	}
	// a host.name the environment already gives the resource is kept
	if _, set := resource.Default().Set().Value("host.name"); !set {
		if host := hostName(client); host != "" {
			attrs = append(attrs, attribute.String("host.name", host))
		}
	}
	res, err := resource.Merge(resource.Default(), resource.NewSchemaless(attrs...))
	if err != nil {
		res = resource.NewSchemaless(attrs...)
	}

	tp := sdktrace.NewTracerProvider(
		sdktrace.WithResource(res),
		sdktrace.WithSampler(NewSampler(rate)),
		// before the batcher: what it ends on shutdown is still exported
		sdktrace.WithSpanProcessor(closer{}),
		sdktrace.WithBatcher(scopeFiller{exp}),
	)
	if !opts.SkipGlobal {
		otel.SetTracerProvider(tp)
		otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(
			propagation.TraceContext{}, propagation.Baggage{},
		))
	}
	return tp, nil
}
