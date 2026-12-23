// Package delivery buffers entries, logs or spans, and sends them to a server
// that may be slow, refusing or away. One goroutine sends, one request at a
// time, oldest first.
package delivery

import (
	"context"
	"math/rand/v2"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// Outcome tells what happened to a batch.
type Outcome int

const (
	// Delivered: the server accepted the batch.
	Delivered Outcome = iota
	// Retry: no answer, a timeout, 408, 429 or 5xx. The batch is sent again.
	Retry
	// Refused: 400 or 413. The batch is split to find what is wrong with it.
	Refused
	// Rejected: any other 4xx. The batch is dropped.
	Rejected
)

// Result is what a send reports.
type Result struct {
	Outcome Outcome
	// RetryAfter replaces the computed pause when above zero.
	RetryAfter time.Duration
}

const (
	maxRequest    = 1000 // entries in one request
	maxSplits     = 64   // of one refused batch
	maxRetryAfter = 5 * time.Minute
	// smallestCounted is the size under which a batch refused in full does not
	// count towards giving up the search.
	smallestCounted = 10
	// stuckMargin is how long past its timeout a request is waited for.
	stuckMargin = 5 * time.Second
)

// Config of a Queue. Zero limits are not defaulted: the caller sets them all.
type Config[T any] struct {
	// Send makes one request and must return when ctx is done.
	Send func(ctx context.Context, batch []T) Result

	BatchSize, MaxItems, MaxBytes, MaxBatchBytes int
	// MaxRetries below zero means none.
	MaxRetries int
	// Threshold below one disables the circuit breaker.
	Threshold int

	RetryDelay, MaxDelay, Reset, Interval, Timeout, FlushTimeout time.Duration

	Stats *Stats
	Logf  func(format string, args ...any)
}

// Stats counts what happened to the entries of one or more queues.
type Stats struct {
	sent, dropped, errors, retries, trips, latency atomic.Int64
}

// Counts is a snapshot of Stats.
type Counts struct {
	Sent, Dropped, Errors, Retries, Trips int64
	// Latency is a moving average of the time a request takes.
	Latency time.Duration
}

// Snapshot returns the current counts.
func (s *Stats) Snapshot() Counts {
	return Counts{
		Sent: s.sent.Load(), Dropped: s.dropped.Load(), Errors: s.errors.Load(),
		Retries: s.retries.Load(), Trips: s.trips.Load(), Latency: time.Duration(s.latency.Load()),
	}
}

// Reset sets every count to zero.
func (s *Stats) Reset() {
	for _, c := range []*atomic.Int64{&s.sent, &s.dropped, &s.errors, &s.retries, &s.trips, &s.latency} {
		c.Store(0)
	}
}

// Drop counts entries lost before they reached a queue.
func (s *Stats) Drop(n int) { s.dropped.Add(int64(n)) }

type item[T any] struct {
	value T
	size  int
	seq   uint64
	at    time.Time
}

// group is a batch that goes again: after a failure or as half of a refused one.
type group[T any] struct {
	items    []item[T]
	attempts int
	origin   *origin // the refused batch it was cut from
}

// origin follows a refused batch through the pieces it is cut into.
type origin struct {
	size     int // of the batch as it was first refused
	splits   int // left
	pieces   int // not dealt with yet
	accepted bool
	lost     bool // some entries went for another reason than a refusal
}

// Queue buffers entries and delivers them.
type Queue[T any] struct {
	config Config[T]

	mu     sync.Mutex
	queue  []item[T]
	front  []*group[T] // older than queue
	count  int         // entries in front and queue
	bytes  int
	seq    uint64
	flying *group[T]

	drainUntil uint64    // send up to here without waiting for a full batch
	forced     int       // flushes waiting for an attempt now
	failures   int       // consecutive failed requests
	pauseUntil time.Time // before the next retry
	openUntil  time.Time // circuit breaker
	lost       uint64    // entries dropped, to tell a flush that it was not clean
	full       bool      // already said so
	closed     bool
	// refused counts the batches refused in full since the last accepted
	// one. From the second on, a refused batch is dropped without a search.
	refused int

	wake     chan struct{}
	progress chan struct{} // closed and replaced whenever something happens
	ctx      context.Context
	cancel   context.CancelFunc
	done     chan struct{}
}

// New starts a queue.
func New[T any](config Config[T]) *Queue[T] {
	if config.Stats == nil {
		config.Stats = &Stats{}
	}
	if config.Logf == nil {
		config.Logf = func(string, ...any) {}
	}
	config.BatchSize = min(max(config.BatchSize, 1), maxRequest)
	q := &Queue[T]{
		config: config, wake: make(chan struct{}, 1), progress: make(chan struct{}), done: make(chan struct{}),
	}
	q.ctx, q.cancel = context.WithCancel(context.Background())
	go q.work()
	return q
}

// Add buffers an entry of size bytes. It never waits for the network.
func (q *Queue[T]) Add(value T, size int) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		q.config.Stats.Drop(1)
		return
	}
	q.seq++
	q.queue = append(q.queue, item[T]{value: value, size: size, seq: q.seq, at: time.Now()})
	q.count++
	q.bytes += size
	q.trim()
	// the first entry starts the interval, a full batch goes at once
	if len(q.queue) == 1 || len(q.queue) >= q.config.BatchSize {
		q.poke()
	}
}

func (q *Queue[T]) poke() {
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

func (q *Queue[T]) drop(n int) {
	q.lost += uint64(n)
	q.config.Stats.Drop(n)
}

// trim drops the oldest entries while the buffer is over a limit. It needs q.mu.
func (q *Queue[T]) trim() {
	over := func() bool { return q.count > q.config.MaxItems || q.bytes > q.config.MaxBytes }
	if !over() {
		return
	}
	if !q.full {
		q.full = true
		q.config.Logf("buffer full, dropping the oldest entries")
	}
	for over() && q.count > 0 {
		var oldest item[T]
		if len(q.front) > 0 {
			g := q.front[0]
			oldest, g.items = g.items[0], g.items[1:]
			if len(g.items) == 0 {
				q.front = q.front[1:]
			}
		} else {
			oldest, q.queue[0] = q.queue[0], item[T]{}
			q.queue = q.queue[1:]
		}
		q.count--
		q.bytes -= oldest.size
		q.drop(1)
	}
}

// next returns the batch to send now, or how long to wait for one (zero: until
// poked). It needs q.mu.
func (q *Queue[T]) next(now time.Time) (g *group[T], free bool, wait time.Duration) {
	if q.count == 0 {
		return nil, false, 0
	}
	blocked := q.pauseUntil
	if q.openUntil.After(blocked) {
		blocked = q.openUntil
	}
	if q.forced > 0 {
		q.forced = 0
		// an attempt the breaker would not have made does not use a retry
		free = now.Before(q.openUntil)
	} else if now.Before(blocked) {
		return nil, false, blocked.Sub(now)
	}
	if len(q.front) > 0 {
		g, q.front = q.front[0], q.front[1:]
	} else {
		first := q.queue[0]
		due := first.at.Add(q.config.Interval)
		if len(q.queue) < q.config.BatchSize && first.seq > q.drainUntil {
			if now.Before(due) {
				return nil, false, due.Sub(now)
			}
			q.drainUntil = q.seq // the timer sends all that waits
		}
		n, size := 0, 0
		for n < len(q.queue) && n < q.config.BatchSize {
			if n > 0 && size+q.queue[n].size > q.config.MaxBatchBytes {
				break
			}
			size += q.queue[n].size
			n++
		}
		g = &group[T]{items: slices.Clone(q.queue[:n])}
		clear(q.queue[:n])
		q.queue = q.queue[n:]
	}
	q.count -= len(g.items)
	for _, it := range g.items {
		q.bytes -= it.size
	}
	return g, free, 0
}

func (q *Queue[T]) work() {
	defer close(q.done)
	timer := time.NewTimer(time.Hour)
	defer timer.Stop()
	for {
		q.mu.Lock()
		if q.closed {
			q.mu.Unlock()
			return
		}
		g, free, wait := q.next(time.Now())
		q.flying = g
		q.mu.Unlock()

		if g == nil {
			var expired <-chan time.Time
			if wait > 0 {
				timer.Reset(wait)
				expired = timer.C
			}
			select {
			case <-q.wake:
			case <-expired:
			case <-q.ctx.Done():
			}
			continue
		}

		start := time.Now()
		result := q.send(g)
		took := int64(time.Since(start))
		if old := q.config.Stats.latency.Load(); old > 0 {
			took = (9*old + took) / 10
		}
		q.config.Stats.latency.Store(took)

		q.mu.Lock()
		q.settle(g, result, free)
		close(q.progress)
		q.progress = make(chan struct{})
		q.mu.Unlock()
	}
}

func (q *Queue[T]) send(g *group[T]) Result {
	batch := make([]T, len(g.items))
	for i, it := range g.items {
		batch[i] = it.value
	}
	ctx, cancel := context.WithTimeout(q.ctx, q.config.Timeout)
	defer cancel()

	// Send should return when ctx is done, but a transport may not listen: one
	// request that never returns must not stop delivery for good.
	answer := make(chan Result, 1)
	go func() {
		defer func() {
			// a panic of a custom http transport must not take the application down
			if r := recover(); r != nil {
				q.config.Logf("send panicked: %v", r)
				answer <- Result{Outcome: Rejected}
			}
		}()
		answer <- q.config.Send(ctx, batch)
	}()

	overdue := time.NewTimer(q.config.Timeout + stuckMargin)
	defer overdue.Stop()
	select {
	case result := <-answer:
		return result
	case <-overdue.C:
		q.config.Logf("a request did not return after %v: giving up on it", q.config.Timeout+stuckMargin)
	case <-q.ctx.Done():
		// closed: nobody waits for the answer
	}
	// a late answer stays in the channel, unread
	return Result{Outcome: Retry}
}

// settle files what was sent according to the outcome. It needs q.mu.
func (q *Queue[T]) settle(g *group[T], result Result, free bool) {
	if q.flying != g {
		return // given up by Close
	}
	q.flying = nil
	stats := q.config.Stats
	if result.Outcome != Delivered {
		stats.errors.Add(1)
	}
	switch result.Outcome {
	case Delivered:
		stats.sent.Add(int64(len(g.items)))
		q.answered()
		q.full = false
		q.refused = 0
		if g.origin != nil {
			g.origin.accepted = true
			q.resolve(g.origin)
		}
		if q.count == 0 {
			q.forced = 0
		}
	case Rejected:
		q.abandon(g)
	case Refused:
		// the server is there: not a failure for the breaker
		q.answered()
		q.split(g)
	case Retry:
		q.failed(result.RetryAfter, free)
		if !free {
			g.attempts++
		}
		if g.attempts > max(q.config.MaxRetries, 0) {
			q.config.Logf("giving up on %d entries after %d attempts", len(g.items), g.attempts)
			q.abandon(g)
			return
		}
		stats.retries.Add(1)
		q.putBack(g)
	}
}

func (q *Queue[T]) answered() {
	q.failures = 0
	q.pauseUntil, q.openUntil = time.Time{}, time.Time{}
}

func (q *Queue[T]) failed(retryAfter time.Duration, free bool) {
	now := time.Now()
	// what waits now goes as soon as the server is back
	q.drainUntil = q.seq
	if free {
		return
	}
	q.failures++
	pause := q.config.MaxDelay
	if shift := q.failures - 1; shift < 30 {
		pause = min(q.config.RetryDelay<<shift, q.config.MaxDelay)
	}
	pause = time.Duration(float64(pause) * (0.8 + 0.2*rand.Float64()))
	if retryAfter > 0 {
		pause = min(retryAfter, maxRetryAfter)
	}
	q.pauseUntil = now.Add(pause)
	if q.config.Threshold > 0 && q.failures >= q.config.Threshold {
		q.openUntil = now.Add(q.config.Reset)
		q.config.Stats.trips.Add(1)
		q.config.Logf("circuit breaker open for %v", q.config.Reset)
	}
}

// putBack returns a batch to the front, where the limits apply to it again.
func (q *Queue[T]) putBack(groups ...*group[T]) {
	q.front = append(groups, q.front...)
	for _, g := range groups {
		q.count += len(g.items)
		for _, it := range g.items {
			q.bytes += it.size
		}
	}
	q.trim()
}

func (q *Queue[T]) split(g *group[T]) {
	if q.refused >= 2 {
		// the server refuses whatever it gets: one request for each batch
		q.drop(len(g.items))
		return
	}
	if g.origin == nil {
		g.origin = &origin{size: len(g.items), splits: maxSplits, pieces: 1}
	}
	if len(g.items) == 1 || g.origin.splits == 0 {
		q.config.Logf("the server refused %d entries", len(g.items))
		q.drop(len(g.items))
		q.resolve(g.origin)
		return
	}
	g.origin.splits--
	g.origin.pieces++
	half := len(g.items) / 2
	q.putBack(
		&group[T]{items: g.items[:half:half], origin: g.origin},
		&group[T]{items: g.items[half:], origin: g.origin},
	)
}

// abandon drops a batch for another reason than a refusal.
func (q *Queue[T]) abandon(g *group[T]) {
	q.drop(len(g.items))
	if g.origin != nil {
		g.origin.lost = true
		q.resolve(g.origin)
	}
}

// resolve marks one piece of a refused batch as dealt with.
func (q *Queue[T]) resolve(o *origin) {
	o.pieces--
	if o.pieces > 0 || o.accepted || o.lost || o.size < smallestCounted {
		return
	}
	if q.refused++; q.refused == 2 {
		q.config.Logf("two batches in a row refused in full: dropping what the server refuses until it accepts a batch")
	}
}

// oldest is the sequence number of the oldest entry not yet dealt with. It
// needs q.mu.
func (q *Queue[T]) oldest() uint64 {
	switch {
	case q.flying != nil && len(q.flying.items) > 0:
		return q.flying.items[0].seq
	case len(q.front) > 0:
		return q.front[0].items[0].seq
	case len(q.queue) > 0:
		return q.queue[0].seq
	}
	return q.seq + 1
}

// Flush sends what is buffered now, trying at least once even while the breaker
// is open. It reports whether all of it was accepted before ctx ran out, or
// FlushTimeout when ctx has no deadline.
func (q *Queue[T]) Flush(ctx context.Context) bool {
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, q.config.FlushTimeout)
		defer cancel()
	}

	q.mu.Lock()
	target, lost := q.seq, q.lost
	if q.closed || q.oldest() > target {
		q.mu.Unlock()
		return true
	}
	q.drainUntil = target
	q.forced++
	errors := q.config.Stats.errors.Load()
	q.poke()
	for {
		if q.oldest() > target {
			ok := q.lost == lost
			q.mu.Unlock()
			return ok
		}
		if deadline, _ := ctx.Deadline(); q.config.Stats.errors.Load() > errors && q.failures > 0 && q.forced == 0 {
			// after trying: not worth waiting for an open breaker or a long pause
			if time.Now().Before(q.openUntil) || q.pauseUntil.After(deadline) {
				q.mu.Unlock()
				return false
			}
		}
		progress := q.progress
		q.mu.Unlock()
		select {
		case <-progress:
		case <-ctx.Done():
			return false
		}
		q.mu.Lock()
		if q.closed {
			q.mu.Unlock()
			return false
		}
	}
}

// Deliver waits for what is buffered to be sent while the server answers, and
// returns false at once when it does not: the entries stay buffered.
func (q *Queue[T]) Deliver(ctx context.Context) bool {
	q.mu.Lock()
	target, lost := q.seq, q.lost
	q.drainUntil = target
	q.poke()
	for {
		if q.closed || q.failures > 0 {
			q.mu.Unlock()
			return false
		}
		if q.oldest() > target {
			ok := q.lost == lost
			q.mu.Unlock()
			return ok
		}
		progress := q.progress
		q.mu.Unlock()
		select {
		case <-progress:
		case <-ctx.Done():
			return false
		}
		q.mu.Lock()
	}
}

// Close flushes, then stops: what is still buffered is dropped and counted, and
// no further request is made. It is safe to call more than once.
func (q *Queue[T]) Close(ctx context.Context) bool {
	ok := q.Flush(ctx)
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return ok
	}
	q.closed = true
	left := q.count
	if q.flying != nil {
		left += len(q.flying.items)
		q.flying = nil
	}
	if left > 0 {
		ok = false
		q.drop(left)
		q.config.Logf("closed with %d entries not sent", left)
	}
	q.queue, q.front, q.count, q.bytes = nil, nil, 0, 0
	close(q.progress)
	q.progress = make(chan struct{})
	q.mu.Unlock()

	q.cancel()
	// a transport that ignores cancellation must not hold up the shutdown
	select {
	case <-q.done:
	case <-time.After(time.Second):
	}
	return ok
}
