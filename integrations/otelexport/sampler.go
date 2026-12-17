package otelexport

import (
	"fmt"
	"math"
	"strings"

	"go.opentelemetry.io/otel/trace"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

// threshold56 is 2^56, the size of the randomness space used by the
// consistent probability sampling rule.
const threshold56 = 1 << 56

// NewSampler returns the sampler used by ConfigureTracing: a parent based
// sampler whose root decision depends only on the trace id.
//
// Requests that arrive with a traceparent, and child spans, follow their
// parent. For a root span with 0 < rate < 1 the trace is kept when the last 14
// hex digits of the trace id (as an integer, R) are >= T, where
// T = ceil((1 - rate) * 2^56). Sampled roots carry the tracestate entry
// "ot=th:<T as 14 hex digits, trailing zeros removed>" so the backend can scale
// counts. rate >= 1 keeps every trace and rate <= 0 keeps none.
func NewSampler(rate float64) sdktrace.Sampler {
	return sdktrace.ParentBased(&rootSampler{rate: rate, threshold: thresholdFor(rate)})
}

func thresholdFor(rate float64) uint64 {
	if rate >= 1 || rate <= 0 || math.IsNaN(rate) {
		return 0
	}
	t := math.Ceil((1 - rate) * threshold56)
	if t < 1 {
		t = 1
	}
	return uint64(t)
}

type rootSampler struct {
	rate      float64
	threshold uint64
}

func (s *rootSampler) Description() string {
	return fmt.Sprintf("LogTideRootSampler{rate=%g}", s.rate)
}

func (s *rootSampler) ShouldSample(p sdktrace.SamplingParameters) sdktrace.SamplingResult {
	psc := trace.SpanContextFromContext(p.ParentContext)
	ts := psc.TraceState()
	switch {
	case s.rate >= 1:
		return sdktrace.SamplingResult{Decision: sdktrace.RecordAndSample, Tracestate: ts}
	case s.rate <= 0 || math.IsNaN(s.rate):
		return sdktrace.SamplingResult{Decision: sdktrace.Drop, Tracestate: ts}
	}
	if traceRandomness(p.TraceID) < s.threshold {
		return sdktrace.SamplingResult{Decision: sdktrace.Drop, Tracestate: ts}
	}
	th := strings.TrimRight(fmt.Sprintf("%014x", s.threshold), "0")
	if next, err := ts.Insert("ot", "th:"+th); err == nil {
		ts = next
	}
	return sdktrace.SamplingResult{Decision: sdktrace.RecordAndSample, Tracestate: ts}
}

// traceRandomness returns the last 14 hex digits (56 bits) of the trace id.
func traceRandomness(id trace.TraceID) uint64 {
	var r uint64
	for _, b := range id[9:] {
		r = r<<8 | uint64(b)
	}
	return r
}
