# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.0.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [1.2.0] - 2026-12-23

### Fixed: delivery after a server outage

A 20 second outage at 200 logs per second lost 3 477 entries, a 60 second one
13 901. Both now lose none.

- the backlog was sent in one request, and entries were dropped while the circuit breaker was open or after three retries. They are now kept in a bounded buffer, sent in order and in requests of at most 1000 entries and 5 MiB
- a `400` or `413` dropped the whole batch and counted against the circuit breaker. The batch is now split, and only the entry at fault is dropped. A server that refuses everything costs one request per batch after the first two
- a custom HTTP transport that ignores cancellation could stop delivery for good: a request is now given up on 5 seconds past its timeout
- one entry that could not be serialised lost the batch, and a panicking `MarshalJSON` crashed the process
- `Client.Flush` held a lock that could make capture wait behind `Close`
- spans were lost when an outage outlasted the queue or the retries of the OpenTelemetry exporter
- entries are serialised when they are captured, so changing a map afterwards cannot race with the send
- a DSN that already ends in `/api/v1/ingest` no longer gets it twice

### Fixed: what reaches the server

- an `error` in metadata was sent as `{}`: it now has its type, message and causes
- integers beyond 2^53 lost precision and are now strings, `NaN` and infinities are strings instead of `[unreadable]`
- the client of `Init` ignored the global scope (user, tags, breadcrumbs) when logging through its own methods or the `slog` handler
- standard library frames of a stack trace were marked as part of the application
- the host name was only sent as `metadata.server_name`: it is now the `hostname` field of the log and `host.name` on spans
- the README showed `logtide.ConfigureScope` and `logtide.PushScope`, which do not exist

### Changed

- errors are grouped by where they happened: stack frames are now sent innermost first, with each function named once (it was `pkg.pkg.Func`), so existing error groups are made anew once after the upgrade. `Stacktrace.Frames`, as event processors see it, keeps its order
- at most 100 frames, the innermost, and 10 causes are recorded. An error that was its own cause made `CaptureError` loop for ever
- new defaults: `MaxRetries` 30 (was 3), `RetryMaxBackoff` 10 s (was 60 s), `CircuitBreakerTimeout` 10 s (was 30 s), `RequestTimeout` 30 s (was `FlushTimeout`)
- a negative `CircuitBreakerThreshold` or `MaxRetries` disables it (zero still means the default)
- `ErrCircuitOpen` is no longer returned: nothing is dropped because the breaker is open

### Added

- `ClientOptions.Hostname` and `logtide.String`: the host name of logs and spans, where an empty string sends none. `ServerName` remains as its older name
- `ClientOptions.MaxBufferSize`, `MaxBufferBytes`, `MaxBatchBytes` and `RequestTimeout`
- `Client.Metrics()`, `Client.ResetMetrics()`, `otelexport.Metrics()` and `otelexport.ResetMetrics()`

- `integrations/logtideai`: records calls to language models as OpenTelemetry spans with the `gen_ai.*` attributes, so LogTide shows them as conversations with tokens and cost
- `logtideai.OpenAI(options)` and `logtideai.Anthropic(options)`: request middleware for the official `openai-go` and `anthropic-sdk-go` clients, streaming and tool runners included. The SDK does not depend on either client
- `logtideai.StartCall` for other providers and for tool executions, `logtideai.WithConversation` to group the calls of one conversation
- prompts, answers, tool arguments and error messages are not recorded unless `CaptureContent` is set
- streams still open on `Client.Close` or on the shutdown of the `ConfigureTracing` provider are exported with what they received. `logtideai.EndOpenCalls()` does it for other providers
- `Scope.SetTraceContextSampled` and `Scope.TraceSampled`: a scope keeps the sampled flag of its trace context

### Fixed

- `nethttp.Middleware` without a tracer provider keeps the sampled flag of an inbound `traceparent`, so AI calls under an unsampled trace are not recorded
- `WrapTransport` sends flag `00` when the trace context comes only from a scope marked unsampled

## [1.1.0] - 2026-12-17

### Breaking

- minimum Go version is now 1.26 (`go 1.26.0` in `go.mod`, was 1.23). The patched OpenTelemetry (`otel`, `otel/sdk`, `otel/trace` and the OTLP trace exporter v1.47.0) and `golang.org/x/net` v0.64.0 both require Go 1.26, and no release that fixes the advisories below supports an older Go. Go 1.26 and 1.27 are the versions Go itself still supports

### Security

- dependencies upgraded to fix advisories that reach SDK users: `go.opentelemetry.io/otel` 1.38.0 to 1.47.0 (GO-2026-5506, GO-2026-6974), `otel/sdk` and `otel/trace` (GO-2026-4394, GO-2026-6505, GO-2026-6974), `otlptracehttp` (GO-2026-4985, GO-2026-6505), `golang.org/x/net` 0.43.0 to 0.64.0 (GO-2026-6603, 6611, 6612, 6617, 7052) and `google.golang.org/grpc` 1.75.0 to 1.83.2 (GO-2026-6061, GO-2026-6348). `govulncheck ./...` reports no vulnerabilities after the upgrade

### Added

- `otelexport.ConfigureTracing(TracingOptions)`: one call that builds an OpenTelemetry `TracerProvider` exporting to LogTide (DSN or API URL + key, service, environment, release, sample rate), with the W3C propagator registered globally. `otelexport.NewSampler(rate)` and `otelexport.Rate(v)` are exported alongside
- trace sampling decided once per trace: roots by trace id threshold, children and inbound `traceparent` follow the parent, sampled roots carry `tracestate: ot=th:<threshold>`
- `nethttp.Middleware` starts a SERVER span through the global OpenTelemetry tracer when a provider is configured, or reuses an active server span (otelhttp). Named `{METHOD} {route}` from the Go 1.22 mux pattern, parented on a valid inbound `traceparent`, 5xx and panics set status ERROR, panics add an `exception` event
- `nethttp.TracingTransport(base)`: `http.RoundTripper` that records CLIENT spans and injects `traceparent`/`tracestate` when absent
- `http.ResponseWriter` wrapper of the middleware implements `Unwrap()`
- `logtide.Version` constant

### Changed

- `otelexport.Exporter` now sends real OTLP traces to `/v1/otlp/traces` with the `X-API-Key` header (official OTLP/HTTP exporter, links, events, scope and resource included). Before it turned every span into a log entry on `/api/v1/ingest`, so nothing showed in the trace explorer. `New()`, `Setup` and `Exporter()` are unchanged, existing code starts sending traces after the upgrade, and spans no longer appear as log entries
- exported spans get `service.name`, `service.version` and `deployment.environment` from the client when the provider did not set them
- `WrapTransport` sends the real sampled flag of the active OpenTelemetry span and its `tracestate`
- `examples/gin`, `examples/echo` and `examples/otel` create spans and export them with `ConfigureTracing`

### Fixed

- `ParseTraceparent` now reads the sampled flag from the low bit of the flags byte (`03` is sampled), and rejects non hex, uppercase and all-zero ids

### Dependencies

- added `go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp`

## [1.0.1] - 2026-06-20

### Fixed

- `sdkVersion` is now `1.0.1`; it was inadvertently left at `0.9.4` in the 1.0.0 release, so the User-Agent header and embedded SDK metadata reported a stale version

### Documentation

- README now documents the `integrations/logtideslog` `log/slog` handler

## [1.0.0] - 2026-06-20

### Added

- `integrations/otelmetric`: opt-in OpenTelemetry metrics exporter. Implements `sdkmetric.Exporter` and bridges counters, gauges and histograms into the LogTide pipeline as log entries, inheriting the client's service name, environment, tags and resource attributes (closes #2)
  - exemplar support: when a data point carries an exemplar with trace context, the entry is linked to that `trace_id`/`span_id` and the full exemplar list is recorded under `metadata.metric.exemplars`

## [0.9.4] - 2026-06-11

### Added

- `WrapTransport(base)`: an `http.RoundTripper` that injects the W3C `traceparent` header on outbound requests (active OTel span → context scope; no-op when neither is set or the header already exists)

## [0.9.3] - 2026-06-11

### Changed

- A `Retry-After` header on retryable responses now overrides the computed backoff delay
- HTTP `408` is now retried (alongside 429 and 5xx)

## [0.9.2] - 2026-06-11

### Added

- Every entry now carries `metadata.sdk = {"name": "logtide-go", "version": ...}` (caller-provided `sdk` key wins; the stamp is discarded on unmarshal and re-added on marshal)

## [0.9.1] - 2026-06-11

### Added

- `integrations/logtideslog`: a `log/slog` Handler that routes records through the client — existing slog logging flows to LogTide with two lines of setup. Maps slog levels to LogTide levels (`>= ERROR+4` → `critical`), turns attributes into metadata, preserves `WithGroup`/`WithAttrs` nesting, and promotes attribute values implementing `error` to structured exceptions
- `Client.CaptureEntry(ctx, *LogEntry)`: public capture of a caller-built entry through the full pipeline (scope merge, processors, BeforeSend, sampling)
- `ExceptionsFromError(err)`: public helper serialising an error chain into `[]Exception`, as used by `CaptureError`

## [0.9.0] - 2026-06-11

### Fixed

- **Wire format now matches the ingest schema.** Log entries were serialised with `timestamp` and top-level `event_id`, `tags`, `breadcrumbs`, `errors`, `release`, `environment` and `server_name` fields; the backend only accepts `time`, `service`, `level`, `message`, `metadata`, `trace_id`, `span_id` and `session_id`, and silently dropped everything else — including the original timestamp (replaced by ingestion time), breadcrumbs and captured exceptions. `LogEntry` now marshals to the correct contract: `time` (RFC 3339, UTC) plus all SDK fields nested inside `metadata`, with exceptions converted to the backend's structured `metadata.exception` format (`type`, `message`, `language: "go"`, `stacktrace`, nested `cause` chain) so server-side error grouping and fingerprinting work
- `LogEntry` also gained a symmetric `UnmarshalJSON` so wire-format payloads round-trip back into the struct

## [0.8.4] - 2026-03-22

### Fixed

- `Scope.ApplyToEntry` no longer mutates the caller's `Metadata` map when the scope has a user but no scope-level metadata
- `otelexport`: completed span trace IDs are now correctly preserved; an ambient active span in the exporter context can no longer override them
- `retry.Do` now drains the response body and returns an error when retries are exhausted on a retryable HTTP status (was returning `nil` error with an open body)
- `tryExtractPkgErrorsStack` no longer panics when an error interface holds a nil concrete pointer
- Client-level event processor slice is now safely copied under lock before iteration, preventing a data race with concurrent `AddEventProcessor` calls
- `Client.Options()` Tags map is now copied inside the read lock, preventing a race if the caller mutates the original map concurrently
- `EnvironmentIntegration` processor copies the metadata map before adding the `runtime` key instead of mutating the entry's existing map
- `Hub.Init` flush timeout now correctly uses `client.Options().FlushTimeout` instead of a hardcoded value

### Changed

- `Client` log methods (`Debug`, `Info`, `Warn`, `Error`, `Critical`) now return `EventID` instead of `error`, consistent with the `Hub` API
- `ClientOptions.AttachStacktrace` changed from `bool` to `*bool`; use the new `Bool(v)` helper to set it explicitly and distinguish `false` from the zero value
- `retry.Do` returns an error (instead of `(resp, nil)`) when the maximum retry count is exhausted on a retryable HTTP status

### Removed

- `Scope.SetTags` and `Scope.SetMetadata` removed (use `SetTag` and pass metadata directly to log methods)
- `HasHubOnContext` removed (use `GetHubFromContext(ctx) != nil` directly)

## [0.1.0] - 2026-01-13

### Added

- Initial release of LogTide Go SDK
- Leveled logging: Debug, Info, Warn, Error, Critical
- Automatic batching with configurable size and interval
- Retry logic with exponential backoff and jitter
- Circuit breaker pattern for fault tolerance
- Graceful shutdown with context support
- OpenTelemetry integration for automatic trace ID extraction
- Thread-safe operations
- ~87% test coverage
- Framework integration examples:
  - Gin middleware
  - Echo middleware
  - Chi middleware
  - Standard library net/http middleware
- Complete documentation:
  - Installation guide
  - Quick start guide
  - Framework integrations guide

[0.8.4]: https://github.com/logtide-dev/logtide-sdk-go/releases/tag/v0.8.4
[0.1.0]: https://github.com/logtide-dev/logtide-sdk-go/releases/tag/v0.1.0
