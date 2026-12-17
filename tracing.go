package logtide

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"go.opentelemetry.io/otel/trace"
)

// ParseTraceparent parses a W3C traceparent header value:
//
//	00-{32 hex}-{16 hex}-{2 hex}
//
// Returns the extracted trace ID, span ID, and sampled flag (the low bit of
// the flags byte). Returns an error if the header is malformed, if an ID is
// not lowercase hex or is all zeros.
func ParseTraceparent(header string) (traceID, spanID string, sampled bool, err error) {
	bad := fmt.Errorf("logtide: invalid traceparent %q", header)
	parts := strings.Split(strings.TrimSpace(header), "-")
	if len(parts) != 4 || parts[0] != "00" {
		return "", "", false, bad
	}
	if len(parts[1]) != 32 || len(parts[2]) != 16 || len(parts[3]) != 2 {
		return "", "", false, bad
	}
	if !isLowerHex(parts[1]) || !isLowerHex(parts[2]) || !isLowerHex(parts[3]) {
		return "", "", false, bad
	}
	if isAllZero(parts[1]) || isAllZero(parts[2]) {
		return "", "", false, bad
	}
	flags, _ := strconv.ParseUint(parts[3], 16, 8)
	return parts[1], parts[2], flags&1 == 1, nil
}

func isLowerHex(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

func isAllZero(s string) bool { return strings.Trim(s, "0") == "" }

// FormatTraceparent formats trace and span IDs into a W3C traceparent header.
func FormatTraceparent(traceID, spanID string, sampled bool) string {
	flags := "00"
	if sampled {
		flags = "01"
	}
	return fmt.Sprintf("00-%s-%s-%s", traceID, spanID, flags)
}

// traceContextFromContext extracts trace correlation from an active OTel span in ctx.
// Scope-based trace context is applied separately via Scope.ApplyToEntry.
func traceContextFromContext(ctx context.Context) (traceID, spanID string) {
	span := trace.SpanFromContext(ctx)
	if span != nil && span.SpanContext().IsValid() {
		sc := span.SpanContext()
		return sc.TraceID().String(), sc.SpanID().String()
	}
	return "", ""
}
