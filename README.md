<p align="center">
  <img src="https://raw.githubusercontent.com/logtide-dev/logtide/main/docs/images/logo.png" alt="LogTide Logo" width="400">
</p>

<h1 align="center">LogTide Go SDK</h1>

<p align="center">
  <a href="https://pkg.go.dev/github.com/logtide-dev/logtide-sdk-go"><img src="https://pkg.go.dev/badge/github.com/logtide-dev/logtide-sdk-go.svg" alt="Go Reference"></a>
  <a href="https://goreportcard.com/report/github.com/logtide-dev/logtide-sdk-go"><img src="https://goreportcard.com/badge/github.com/logtide-dev/logtide-sdk-go" alt="Go Report Card"></a>
  <a href="LICENSE"><img src="https://img.shields.io/badge/License-MIT-blue.svg" alt="License"></a>
  <a href="https://github.com/logtide-dev/logtide-sdk-go/releases"><img src="https://img.shields.io/github/v/release/logtide-dev/logtide-sdk-go" alt="Release"></a>
</p>

<p align="center">
  Official Go SDK for <a href="https://logtide.dev">LogTide</a> — structured logging with automatic batching, retry, circuit breaker, and OpenTelemetry integration.
</p>

---

## Features

- **Leveled logging** — Debug, Info, Warn, Error, Critical, CaptureError
- **Hub / Scope model** — per-request context isolation with breadcrumbs, tags, and user metadata
- **Automatic batching** — configurable batch size and flush interval
- **Delivery through outages**: logs and spans are kept, in order and within limits, until the server is back
- **Retry with backoff** — exponential backoff with jitter
- **Circuit breaker** — prevents cascading failures
- **OpenTelemetry** — trace/span IDs extracted automatically; span and metric exporters included
- **AI calls**: OpenAI, Anthropic and other model calls recorded with conversations, tokens and errors
- **log/slog handler** — route existing `slog` logging to LogTide with no code changes
- **net/http middleware** — per-request scope isolation out of the box
- **Thread-safe** — safe for concurrent use

## Requirements

- Go 1.26 or later
- A LogTide account and DSN

## Installation

```bash
go get github.com/logtide-dev/logtide-sdk-go
```

---

## Quick Start

### Global singleton (recommended for most apps)

```go
package main

import (
    "context"
    logtide "github.com/logtide-dev/logtide-sdk-go"
)

func main() {
    flush := logtide.Init(logtide.ClientOptions{
        DSN:         "https://lp_your_api_key@api.logtide.dev",
        Service:     "my-service",
        Environment: "production",
        Release:     "v1.2.3",
    })
    defer flush()

    logtide.Info(context.Background(), "Hello LogTide!", nil)
    logtide.Error(context.Background(), "Something went wrong", map[string]any{
        "user_id": 42,
    })
}
```

### Explicit client

```go
opts := logtide.NewClientOptions()
opts.DSN     = "https://lp_your_api_key@api.logtide.dev"
opts.Service = "my-service"

client, err := logtide.NewClient(opts)
if err != nil {
    log.Fatal(err)
}
defer client.Close()

id := client.Info(context.Background(), "Hello", nil)
fmt.Println("event id:", id)
```

---

## DSN format

```
https://{api_key}@{host}
```

Example: `https://lp_abc123@api.logtide.dev`

---

## Configuration

```go
opts := logtide.NewClientOptions()
opts.DSN                    = "https://lp_abc@api.logtide.dev"
opts.Service                = "my-service"       // required
opts.Release                = "v1.2.3"
opts.Environment            = "production"
opts.Hostname               = logtide.String("web-1") // default: the system's name, "" sends none
opts.Tags                   = map[string]string{"region": "eu-west-1"}
opts.BatchSize              = 100                // entries per request, at most 1000
opts.FlushInterval          = 5 * time.Second
opts.FlushTimeout           = 10 * time.Second
opts.MaxBufferSize          = 20000              // entries kept while they cannot be sent
opts.MaxBufferBytes         = 16 << 20
opts.MaxBatchBytes          = 5 << 20            // per request
opts.RequestTimeout         = 30 * time.Second
opts.MaxRetries             = 30                 // about five minutes of outage
opts.RetryMinBackoff        = 1 * time.Second
opts.RetryMaxBackoff        = 10 * time.Second
opts.CircuitBreakerThreshold = 5               // consecutive failures before open, negative disables
opts.CircuitBreakerTimeout  = 10 * time.Second
opts.AttachStacktrace       = logtide.Bool(true)
```

---

## Logging

All log methods return the `EventID` assigned to the entry, or `""` if the entry was dropped.

```go
ctx := context.Background()

client.Debug(ctx, "cache miss", map[string]any{"key": "user:42"})
client.Info(ctx, "request handled", map[string]any{"status": 200, "ms": 12})
client.Warn(ctx, "rate limit approaching", nil)
client.Error(ctx, "db query failed", map[string]any{"query": "SELECT ..."})
client.Critical(ctx, "out of memory", nil)

// Capture an error with full stack trace
if err := doSomething(); err != nil {
    client.CaptureError(ctx, err, map[string]any{"op": "doSomething"})
}
```

---

## Hub & Scope

The Hub/Scope model lets you attach contextual data (tags, breadcrumbs, user info, trace context) to all log entries within a logical unit of work.

```go
// The global scope applies to every entry of the client created by Init, from
// the package functions and from the client itself
logtide.CurrentHub().ConfigureScope(func(s *logtide.Scope) {
    s.SetTag("region", "eu-west-1")
    s.SetUser(logtide.User{ID: "u123", Email: "alice@example.com"})
})

// A unit of work of its own: a copy of the hub, carried by the context
hub := logtide.CurrentHub().Clone()
ctx = logtide.SetHubOnContext(ctx, hub)

hub.ConfigureScope(func(s *logtide.Scope) {
    s.SetTag("request_id", requestID)
    s.AddBreadcrumb(&logtide.Breadcrumb{
        Category: "auth",
        Message:  "user authenticated",
        Level:    logtide.LevelInfo,
    }, nil)
})

logtide.Info(ctx, "processing order", nil) // includes request_id tag + breadcrumb
```

A client you create yourself with `NewClient` has no global scope: pass one with
`logtide.WithScope(ctx, scope)` or a hub with `logtide.SetHubOnContext`.

In metadata, an `error` is recorded with its type, message and causes, integers
beyond 2^53 as strings, and `NaN` and infinities as the strings `"NaN"`,
`"Infinity"` and `"-Infinity"`. Fields inside your own structs follow the rules
of `encoding/json`. Every entry carries the host name (`Hostname`, by default
the system's), and spans have it as `host.name`. `ServerName`, the older name of
the option, still works; `Hostname` wins when both are set.

---

## net/http middleware

```go
import lnethttp "github.com/logtide-dev/logtide-sdk-go/integrations/nethttp"

mux := http.NewServeMux()
mux.HandleFunc("GET /users/{id}", getUser)
http.ListenAndServe(":8080", lnethttp.Middleware(mux))
```

The middleware automatically:
- clones the Hub for each request (scope isolation)
- sets `http.method`, `http.url`, `http.host`, `http.client_ip` tags
- adds request and response breadcrumbs
- when an OpenTelemetry tracer provider is configured (see below), starts a
  SERVER span through the global tracer, or reuses an active server span such
  as otelhttp's. The span is named `{METHOD} {route}` using the Go 1.22 mux
  pattern (`GET /users/{id}`), and just `{METHOD}` when no pattern matched. It
  is the child of a valid inbound `traceparent` (and `tracestate`), HTTP 5xx and
  panics mark it as an error, and a panic adds an `exception` event
- without a provider it only parses the `Traceparent` header onto the scope, as before

Wrap the mux itself (the pattern is read from the request the mux receives).
The wrapped `ResponseWriter` implements `http.Flusher` and `Unwrap()`, so
`http.ResponseController` works.

For outgoing calls use `TracingTransport`. It records a CLIENT span per request
and injects `traceparent`/`tracestate` unless the request already has a
`traceparent`:

```go
client := &http.Client{Transport: lnethttp.TracingTransport(nil)}
req, _ := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
resp, err := client.Do(req)
```

`logtide.WrapTransport` still only injects the header, and now uses the real sampled flag.

---

## OpenTelemetry

OpenTelemetry is the span API of this SDK: create spans with any OTel tracer
and they reach the LogTide trace explorer.

### One-call setup

```go
import "github.com/logtide-dev/logtide-sdk-go/integrations/otelexport"

tp, err := otelexport.ConfigureTracing(otelexport.TracingOptions{
    DSN:         "https://lp_abc@api.logtide.dev", // or APIURL + APIKey
    Service:     "checkout",
    Environment: "production",
    Release:     "1.4.0",
    SampleRate:  otelexport.Rate(0.2), // omit to keep every trace
})
if err != nil { log.Fatal(err) }
defer tp.Shutdown(context.Background())
```

It builds a `TracerProvider` that batches spans to `{base}/v1/otlp/traces`
with the `X-API-Key` header, sets `service.name`, `service.version` and
`deployment.environment` on the resource, and registers the provider and a W3C
trace context propagator globally (`SkipGlobal: true` to opt out). Fields left
empty are taken from the client created by `logtide.Init`.

Sampling is decided once per trace. Requests with an inbound `traceparent`
follow its sampled flag (flag `00`: no spans exported, logs still flow). For a
new root trace with `0 < rate < 1` the trace is kept when the last 14 hex digits
of the trace id are `>= ceil((1 - rate) * 2^56)`, and the spans carry
`tracestate: ot=th:<threshold>` so LogTide can scale counts.
`otelexport.NewSampler(rate)` returns this sampler for your own provider.

### Automatic trace context extraction

Trace and span IDs are extracted automatically from any active OTel span in the context:

```go
ctx, span := tracer.Start(ctx, "process-order")
defer span.End()

// trace_id and span_id are included automatically
client.Info(ctx, "order processed", map[string]any{"order_id": 99})
```

### Span exporter

To keep a provider you already build yourself, register the integration's exporter:

```go
integration := otelexport.New()

flush := logtide.Init(logtide.ClientOptions{
    DSN:     "https://lp_abc@api.logtide.dev",
    Service: "my-service",
    Integrations: func(defaults []logtide.Integration) []logtide.Integration {
        return append(defaults, integration)
    },
})
defer flush()

tp := sdktrace.NewTracerProvider(
    sdktrace.WithBatcher(integration.Exporter()),
)
```

Spans are exported as OTLP traces (kind, parent, links, events, status, scope)
using the DSN and service of the client. The client's service, environment and
release fill the resource when the provider did not set them.

### Metric exporter

Export OpenTelemetry metrics (counters, gauges, histograms) to LogTide. Each
data point becomes a log entry carrying the same service name, environment, tags
and resource attributes as your logs and traces. It is opt-in — register it only
if you need metrics.

```go
import (
    sdkmetric "go.opentelemetry.io/otel/sdk/metric"

    "github.com/logtide-dev/logtide-sdk-go/integrations/otelmetric"
)

integration := otelmetric.New()

flush := logtide.Init(logtide.ClientOptions{
    DSN:     "https://lp_abc@api.logtide.dev",
    Service: "my-service",
    Integrations: func(defaults []logtide.Integration) []logtide.Integration {
        return append(defaults, integration)
    },
})
defer flush()

mp := sdkmetric.NewMeterProvider(
    sdkmetric.WithReader(sdkmetric.NewPeriodicReader(integration.Exporter())),
)
otel.SetMeterProvider(mp)
```

When metric exemplars are enabled (an exemplar filter is configured and a sampled
span is active during measurement), each linked data point's entry inherits the
exemplar's `trace_id`/`span_id`, and the full exemplar list is recorded under
`metadata.metric.exemplars` — correlating metrics with the traces that produced
them.

---

## AI calls

`integrations/logtideai` records calls to language models as spans, so LogTide
shows them as conversations with tokens and cost. It plugs into the request
middleware of the official [openai-go](https://github.com/openai/openai-go) and
[anthropic-sdk-go](https://github.com/anthropics/anthropic-sdk-go) clients.
This SDK does not depend on either: add the one you use.

Spans go to the global OpenTelemetry tracer provider, so set up tracing first
(see [One-call setup](#one-call-setup)). `logtide.Init` alone records nothing
here, and without a provider the clients behave as if the middleware was not
there.

> **Anthropic users: keep `option.WithoutOpenTelemetry()` on the client.**
> From 1.81 `anthropic-sdk-go` starts spans of its own whenever a tracer
> provider is registered, so without that option every call appears twice and
> its tokens are counted twice.

```go
import (
    "github.com/anthropics/anthropic-sdk-go"
    anthropicoption "github.com/anthropics/anthropic-sdk-go/option"
    "github.com/openai/openai-go/v3"
    openaioption "github.com/openai/openai-go/v3/option"

    "github.com/logtide-dev/logtide-sdk-go/integrations/logtideai"
)

openaiClient := openai.NewClient(
    openaioption.WithMiddleware(logtideai.OpenAI(logtideai.Options{})))

anthropicClient := anthropic.NewClient(
    anthropicoption.WithoutOpenTelemetry(), // required, see above
    anthropicoption.WithMiddleware(logtideai.Anthropic(logtideai.Options{})))

ctx = logtideai.WithConversation(ctx, ticketID)
stream := openaiClient.Chat.Completions.NewStreaming(ctx, params)
defer stream.Close()
for stream.Next() {
    // ...
}
```

Recorded calls are chat completions, responses and embeddings for OpenAI, and
messages (beta included) for Anthropic, with the tool runners. A span is a child
of the span in the context you pass to the call.

Options:

```go
logtideai.Options{
    CaptureContent: false,  // default: no prompts, answers, tool arguments or error messages
    ConversationID: "abc",  // for every call of the client; WithConversation wins
    Provider:       "groq", // for OpenAI or Anthropic compatible providers
    TracerProvider: nil,    // default: the global one
}
```

With `CaptureContent: true` messages and system instructions are recorded in the
OpenTelemetry GenAI shape. Images, audio and documents are replaced by their type
and size, and the URLs of files, images and links given as message or tool result
parts are removed, and resources embedded in MCP tool results become their type
and size. A URL written inside ordinary text stays. Each attribute is kept under
10 240 characters:
the oldest messages are dropped first, then long strings are shortened.

`gen_ai.usage.input_tokens` is always all input tokens, cached ones included,
also for Anthropic, which counts them apart. Streaming options are never added
for you: to get token counts on OpenAI chat streams set
`StreamOptions.IncludeUsage`.

Other providers, and the tools your code runs for a model, are recorded by hand:

```go
ctx, call := logtideai.StartCall(ctx, logtideai.CallInfo{Provider: "mistral", Model: "mistral-large-latest"})
defer call.End()

answer, err := askMistral(ctx, question)
if err != nil {
    call.RecordError(err)
    return err
}
call.RecordResponse(logtideai.Response{Model: answer.Model, ID: answer.ID, FinishReasons: []string{"stop"}})
call.RecordUsage(logtideai.Usage{
    InputTokens:  logtideai.Int(answer.PromptTokens), // cached tokens included
    OutputTokens: logtideai.Int(answer.CompletionTokens),
})

_, tool := logtideai.StartCall(ctx, logtideai.CallInfo{Operation: "execute_tool", ToolName: "get_order"})
defer tool.End()
```

Good to know:

- A call the client retries shows one span per attempt, because the middleware
  runs inside the client's retry loop. Only the attempt that succeeds carries
  tokens, and `http.request.resend_count` is set from the second attempt on (1,
  2, ...). It is read from the client's `X-Stainless-Retry-Count` header, so it
  is missing if you remove or override that header.
- A stream span ends when the stream delivers its last event, fails, is closed or
  its context is cancelled. A stream still open when the SDK is closed is exported
  with what it received, ending at its last byte. At most 1000 calls can be open,
  older ones are dropped.
- **Close before you exit.** Go has no exit hook. `tp.Shutdown` of the provider
  from `ConfigureTracing` ends the open calls and sends them; `client.Close()`
  ends them too, so call it before `tp.Shutdown`. With a `TracerProvider` of your
  own, call `logtideai.EndOpenCalls()` before shutting it down.
- Add the Anthropic middleware before a Bedrock or Vertex option, which rewrite
  the request path. These platforms are not tested.
- Not recorded: the legacy completions endpoint, the Assistants, Realtime and
  WebSocket APIs, batches, managed agent sessions, and reading back a background
  response.

---

## log/slog handler

Route existing `log/slog` logging through LogTide without changing call sites.
Records honour the full client pipeline (scope merge, processors, BeforeSend,
sampling, batching). Attributes become entry metadata, slog groups become nested
metadata objects, and attribute values implementing `error` are promoted to
structured exceptions for server-side error grouping.

```go
import (
    "log/slog"

    "github.com/logtide-dev/logtide-sdk-go/integrations/logtideslog"
)

client, _ := logtide.NewClient(logtide.ClientOptions{
    DSN:     "https://lp_abc@api.logtide.dev",
    Service: "my-service",
})

logger := slog.New(logtideslog.New(client, nil))
slog.SetDefault(logger)

slog.Info("user signed up", "user_id", 42) // flows to LogTide
```

Pass `&logtideslog.Options{Level: slog.LevelDebug}` to change the minimum level
(defaults to `slog.LevelInfo`).

---

## Delivery

Capture never waits for the network. One goroutine sends the entries, oldest
first, one request at a time.

- While the server is unreachable, or answers `408`, `429` or `5xx`, entries are
  kept and sent again after a growing pause (`Retry-After` is honoured). Past
  `MaxBufferSize` or `MaxBufferBytes` the oldest are dropped.
- A batch refused with `400` or `413` is split until the entry at fault is found,
  and only that one is dropped. After two batches in a row are refused in full,
  the next ones are tried once and dropped, until one is accepted. `401`, `403`
  and other `4xx` drop the batch.
- A value that cannot be serialised is replaced, and an entry over 100 KiB has
  its largest metadata values trimmed (`_truncated`).
- Delivery is at least once: a request given up on may have been stored.

`client.Metrics()` reports what was sent, dropped and retried for logs, and
`otelexport.Metrics()` for spans.

Spans exported by `otelexport` follow the same rules. `tp.ForceFlush` returns an
error while the server is not answering: the spans stay buffered and are sent
later, or by `tp.Shutdown`.

---

## Flush & shutdown

Go has no exit hook: entries still buffered when the process ends are lost, so
`defer` the flush function, `client.Close()` and `tp.Shutdown`. This matters most
for command line tools and short-lived jobs, and `os.Exit` or `log.Fatal` skip
deferred calls.

```go
// Flush with deadline
ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
defer cancel()
client.Flush(ctx)

// Close flushes and releases all resources
client.Close()
```

---

## BeforeSend hook

Inspect or drop entries before they are sent:

```go
opts.BeforeSend = func(entry *logtide.LogEntry, hint *logtide.EventHint) *logtide.LogEntry {
    // drop health-check noise
    if entry.Message == "health check" {
        return nil
    }
    return entry
}
```

---

## Testing

Use `NoopTransport` to silence all output in tests:

```go
client, _ := logtide.NewClient(logtide.ClientOptions{
    Service:   "test",
    Transport: logtide.NoopTransport{},
})
```

---

## Examples

| Example | Description |
|---------|-------------|
| [examples/basic](./examples/basic) | All log levels, metadata, CaptureError |
| [examples/gin](./examples/gin) | Gin framework integration |
| [examples/echo](./examples/echo) | Echo framework integration |
| [examples/stdlib](./examples/stdlib) | Standard library net/http |
| [examples/otel](./examples/otel) | OpenTelemetry distributed tracing |
| [examples/otelmetric](./examples/otelmetric) | OpenTelemetry metrics export |

---

## API reference

- **Online:** [pkg.go.dev/github.com/logtide-dev/logtide-sdk-go](https://pkg.go.dev/github.com/logtide-dev/logtide-sdk-go)
- **Local:** `godoc -http=:6060`

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md).

## License

MIT — see [LICENSE](LICENSE).
