package delivery

import (
	"net/http"
	"strconv"
	"sync"
	"time"
)

// warned holds the API keys already warned about.
var warned sync.Map

// FirstRefusal reports whether the refusal of key still has to be warned about:
// once for the logs and the spans of a client together.
func FirstRefusal(key string) bool {
	_, seen := warned.LoadOrStore(key, true)
	return !seen
}

// ForgetRefusal lets the next refusal of key be warned about again.
func ForgetRefusal(key string) { warned.Delete(key) }

// Status reads an HTTP answer: what to do with the batch that got it.
func Status(code int, header http.Header) Result {
	switch {
	case code >= 200 && code < 300:
		return Result{Outcome: Delivered}
	case code == http.StatusBadRequest || code == http.StatusRequestEntityTooLarge:
		return Result{Outcome: Refused}
	case code == http.StatusRequestTimeout || code == http.StatusTooManyRequests || code >= 500:
		return Result{Outcome: Retry, RetryAfter: retryAfter(header.Get("Retry-After"))}
	default:
		return Result{Outcome: Rejected}
	}
}

// retryAfter reads delta seconds or an HTTP date; zero when there is neither.
func retryAfter(value string) time.Duration {
	if seconds, err := strconv.ParseFloat(value, 64); err == nil {
		if seconds <= 0 {
			return 0
		}
		return time.Duration(min(seconds, maxRetryAfter.Seconds()) * float64(time.Second))
	}
	if date, err := http.ParseTime(value); err == nil {
		return max(0, time.Until(date))
	}
	return 0
}
