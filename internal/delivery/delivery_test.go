package delivery_test

import (
	"context"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/logtide-dev/logtide-sdk-go/internal/delivery"
)

// server is a fake ingest endpoint on the virtual clock.
type server struct {
	mu           sync.Mutex
	answer       func(ctx context.Context, batch []int) delivery.Result
	receivedList []int
	sizesList    []int
	atList       []time.Time
	running      int
	overlap      bool
}

func (s *server) send(ctx context.Context, batch []int) delivery.Result {
	s.mu.Lock()
	s.running++
	s.overlap = s.overlap || s.running > 1
	s.sizesList = append(s.sizesList, len(batch))
	s.atList = append(s.atList, time.Now())
	answer := s.answer
	s.mu.Unlock()
	result := delivery.Result{}
	if answer != nil {
		result = answer(ctx, batch)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.running--
	if result.Outcome == delivery.Delivered {
		s.receivedList = append(s.receivedList, batch...)
	}
	return result
}

func (s *server) set(answer func(context.Context, []int) delivery.Result) {
	s.mu.Lock()
	s.answer = answer
	s.mu.Unlock()
}

func (s *server) received() []int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.receivedList)
}

func (s *server) sizes() []int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.sizesList)
}

func (s *server) at() []time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.atList)
}

func (s *server) overlapped() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.overlap
}

func (s *server) requests() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.sizesList)
}

func always(o delivery.Outcome) func(context.Context, []int) delivery.Result {
	return func(context.Context, []int) delivery.Result { return delivery.Result{Outcome: o} }
}

var down = always(delivery.Retry)

// defaults are those of the client.
func defaults() delivery.Config[int] {
	return delivery.Config[int]{
		BatchSize: 100, MaxItems: 20000, MaxBytes: 16 << 20, MaxBatchBytes: 5 << 20,
		MaxRetries: 30, RetryDelay: time.Second, MaxDelay: 10 * time.Second,
		Interval: 5 * time.Second, Timeout: 30 * time.Second, Threshold: 5,
		Reset: 10 * time.Second, FlushTimeout: 10 * time.Second,
	}
}

// run starts a queue against a fake server inside a bubble with a virtual clock.
func run(t *testing.T, config delivery.Config[int], test func(t *testing.T, s *server, q *delivery.Queue[int], stats *delivery.Stats)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		s, stats := &server{}, &delivery.Stats{}
		config.Send, config.Stats = s.send, stats
		q := delivery.New(config)
		defer func() {
			s.set(nil)
			q.Close(context.Background())
		}()
		test(t, s, q, stats)
	})
}

func add(q *delivery.Queue[int], from, to int) {
	for i := from; i < to; i++ {
		q.Add(i, 10)
	}
}

func sequence(from, to int) []int {
	out := make([]int, 0, to-from)
	for i := from; i < to; i++ {
		out = append(out, i)
	}
	return out
}

// T01, T03
func TestBacklogAfterAnOutage(t *testing.T) {
	run(t, defaults(), func(t *testing.T, s *server, q *delivery.Queue[int], stats *delivery.Stats) {
		s.set(down)
		add(q, 0, 3500)
		time.Sleep(time.Minute)
		if stats.Snapshot().Dropped != 0 || stats.Snapshot().Trips == 0 {
			t.Fatalf("during the outage: %+v", stats.Snapshot())
		}
		s.set(nil)
		time.Sleep(15 * time.Second)
		if !slices.Equal(s.received(), sequence(0, 3500)) {
			t.Fatalf("received %d of 3500", len(s.received()))
		}
		if slices.Max(s.sizes()) > 100 || s.overlapped() {
			t.Errorf("largest request %d, overlap %v", slices.Max(s.sizes()), s.overlapped())
		}
		if got := stats.Snapshot(); got.Sent != 3500 || got.Retries == 0 || got.Errors == 0 {
			t.Errorf("%+v", got)
		}
	})
}

// T02
func TestRequestsStayUnderTheByteLimit(t *testing.T) {
	c := defaults()
	c.MaxBatchBytes = 1000
	run(t, c, func(t *testing.T, s *server, q *delivery.Queue[int], _ *delivery.Stats) {
		for i := range 30 {
			q.Add(i, 300)
		}
		q.Add(30, 5000) // alone over the limit: goes alone
		q.Flush(context.Background())
		if len(s.received()) != 31 || slices.Max(s.sizes()) > 3 {
			t.Errorf("received %d, sizes %v", len(s.received()), s.sizes())
		}
	})
}

// T04
func TestFullBufferDropsTheOldest(t *testing.T) {
	for name, limit := range map[string]func(*delivery.Config[int]){
		"items": func(c *delivery.Config[int]) { c.MaxItems = 500 },
		"bytes": func(c *delivery.Config[int]) { c.MaxBytes = 5000 },
	} {
		t.Run(name, func(t *testing.T) {
			c := defaults()
			limit(&c)
			run(t, c, func(t *testing.T, s *server, q *delivery.Queue[int], stats *delivery.Stats) {
				s.set(down)
				add(q, 0, 100) // on its way, and then waiting at the front
				time.Sleep(time.Second)
				add(q, 100, 1300)
				time.Sleep(time.Second)
				if got := stats.Snapshot().Dropped; got != 800 {
					t.Errorf("dropped %d, want 800", got)
				}
				s.set(nil)
				time.Sleep(30 * time.Second)
				if !slices.Equal(s.received(), sequence(800, 1300)) {
					t.Errorf("received %d from %v", len(s.received()), s.received()[:min(3, len(s.received()))])
				}
			})
		})
	}
}

// T05, T06
func TestRefusedBatchIsSplit(t *testing.T) {
	c := defaults()
	c.BatchSize = 1000
	t.Run("one bad entry", func(t *testing.T) {
		run(t, c, func(t *testing.T, s *server, q *delivery.Queue[int], stats *delivery.Stats) {
			s.set(func(_ context.Context, batch []int) delivery.Result {
				if slices.Contains(batch, 617) {
					return delivery.Result{Outcome: delivery.Refused}
				}
				return delivery.Result{}
			})
			add(q, 0, 1000)
			q.Flush(context.Background())
			want := slices.Delete(sequence(0, 1000), 617, 618)
			if !slices.Equal(s.received(), want) || stats.Snapshot().Dropped != 1 || s.requests() >= 30 {
				t.Errorf("received %d, dropped %d, %d requests", len(s.received()), stats.Snapshot().Dropped, s.requests())
			}
			if stats.Snapshot().Trips != 0 {
				t.Error("a refusal opened the breaker")
			}
		})
	})
	t.Run("everything refused", func(t *testing.T) {
		run(t, c, func(t *testing.T, s *server, q *delivery.Queue[int], stats *delivery.Stats) {
			s.set(always(delivery.Refused))
			add(q, 0, 1000)
			q.Flush(context.Background())
			if got := stats.Snapshot(); got.Dropped != 1000 || got.Trips != 0 || s.requests() >= 150 {
				t.Errorf("%+v after %d requests", got, s.requests())
			}
		})
	})
}

// T07
func TestRejectedBatchIsDropped(t *testing.T) {
	run(t, defaults(), func(t *testing.T, s *server, q *delivery.Queue[int], stats *delivery.Stats) {
		s.set(always(delivery.Rejected))
		add(q, 0, 50)
		if q.Flush(context.Background()) {
			t.Error("flush reports success")
		}
		time.Sleep(time.Hour)
		if s.requests() != 1 || stats.Snapshot().Dropped != 50 {
			t.Errorf("%d requests, %+v", s.requests(), stats.Snapshot())
		}
	})
}

// T08
func TestRetryAfter(t *testing.T) {
	run(t, defaults(), func(t *testing.T, s *server, q *delivery.Queue[int], _ *delivery.Stats) {
		s.set(func(context.Context, []int) delivery.Result {
			return delivery.Result{Outcome: delivery.Retry, RetryAfter: 40 * time.Second}
		})
		add(q, 0, 100)
		time.Sleep(39 * time.Second)
		if s.requests() != 1 {
			t.Fatalf("%d requests", s.requests())
		}
		s.set(nil)
		time.Sleep(2 * time.Second)
		if s.requests() != 2 || s.at()[1].Sub(s.at()[0]) < 40*time.Second || len(s.received()) != 100 {
			t.Errorf("%d requests, %d received", s.requests(), len(s.received()))
		}
	})
}

// T09 and the pauses: one second doubling to ten, the breaker after five.
func TestPausesAndSameContents(t *testing.T) {
	c := defaults()
	c.Threshold = 0
	run(t, c, func(t *testing.T, s *server, q *delivery.Queue[int], stats *delivery.Stats) {
		var batches [][]int
		s.set(func(_ context.Context, batch []int) delivery.Result {
			batches = append(batches, slices.Clone(batch))
			return delivery.Result{Outcome: delivery.Retry}
		})
		add(q, 0, 100)
		time.Sleep(40 * time.Second)
		add(q, 100, 300)
		time.Sleep(time.Millisecond)
		for i, want := range []time.Duration{1, 2, 4, 8, 10, 10} {
			got := s.at()[i+1].Sub(s.at()[i])
			if got > want*time.Second || got < want*time.Second*8/10 {
				t.Errorf("pause %d was %v, want about %v", i+1, got, want*time.Second)
			}
		}
		for _, batch := range batches {
			if !slices.Equal(batch, sequence(0, 100)) {
				t.Fatalf("contents changed: %d entries", len(batch))
			}
		}
		if stats.Snapshot().Trips != 0 {
			t.Error("disabled breaker tripped")
		}
	})
}

func TestRetriesRunOut(t *testing.T) {
	c := defaults()
	c.MaxRetries, c.Threshold = 2, 0
	run(t, c, func(t *testing.T, s *server, q *delivery.Queue[int], stats *delivery.Stats) {
		s.set(down)
		add(q, 0, 100)
		time.Sleep(time.Minute)
		if s.requests() != 3 || stats.Snapshot().Dropped != 100 {
			t.Errorf("%d requests, %+v", s.requests(), stats.Snapshot())
		}
	})
}

// T10
func TestServerThatNeverAnswers(t *testing.T) {
	c := defaults()
	c.MaxItems = 300
	run(t, c, func(t *testing.T, s *server, q *delivery.Queue[int], stats *delivery.Stats) {
		s.set(func(ctx context.Context, _ []int) delivery.Result {
			<-ctx.Done()
			return delivery.Result{Outcome: delivery.Retry}
		})
		add(q, 0, 100)
		time.Sleep(time.Second)
		add(q, 100, 1000)
		time.Sleep(29 * time.Second)
		if s.requests() != 1 || s.overlapped() {
			t.Fatalf("%d requests while waiting", s.requests())
		}
		s.set(nil)
		time.Sleep(time.Minute)
		// the batch on its way is the oldest once it comes back
		if !slices.Equal(s.received(), sequence(700, 1000)) || stats.Snapshot().Dropped != 700 {
			t.Errorf("received %d, %+v", len(s.received()), stats.Snapshot())
		}
	})
}

// T12, T16
func TestFlushAndCloseWhileDown(t *testing.T) {
	run(t, defaults(), func(t *testing.T, s *server, q *delivery.Queue[int], stats *delivery.Stats) {
		s.set(down)
		add(q, 0, 250)
		started := time.Now()
		if q.Flush(context.Background()) || time.Since(started) > 10*time.Second {
			t.Errorf("flush took %v", time.Since(started))
		}
		started = time.Now()
		if q.Close(context.Background()) || time.Since(started) > 10*time.Second {
			t.Errorf("close took %v", time.Since(started))
		}
		if got := stats.Snapshot(); got.Dropped != 250 || got.Sent != 0 {
			t.Errorf("%+v", got)
		}
		requests := s.requests()
		q.Add(1, 10)
		q.Flush(context.Background())
		q.Close(context.Background())
		time.Sleep(time.Hour)
		if s.requests() != requests || stats.Snapshot().Dropped != 251 {
			t.Errorf("after close: %d requests, %+v", s.requests()-requests, stats.Snapshot())
		}
	})
}

func TestCloseCutsAHangingRequest(t *testing.T) {
	run(t, defaults(), func(t *testing.T, s *server, q *delivery.Queue[int], stats *delivery.Stats) {
		s.set(func(ctx context.Context, _ []int) delivery.Result {
			<-ctx.Done()
			return delivery.Result{Outcome: delivery.Retry}
		})
		add(q, 0, 10)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		started := time.Now()
		q.Close(ctx)
		if time.Since(started) > 3*time.Second || stats.Snapshot().Dropped != 10 {
			t.Errorf("close took %v, %+v", time.Since(started), stats.Snapshot())
		}
	})
}

// T13
func TestCloseTriesThroughAnOpenBreaker(t *testing.T) {
	c := defaults()
	c.Reset = time.Hour
	run(t, c, func(t *testing.T, s *server, q *delivery.Queue[int], stats *delivery.Stats) {
		s.set(down)
		add(q, 0, 350)
		time.Sleep(time.Minute)
		s.set(nil)
		if !q.Close(context.Background()) || !slices.Equal(s.received(), sequence(0, 350)) {
			t.Errorf("received %d, %+v", len(s.received()), stats.Snapshot())
		}
	})
}

// A flush while the breaker is open does not use up the retries.
func TestForcedAttemptsAreFree(t *testing.T) {
	c := defaults()
	c.MaxRetries, c.Threshold, c.Reset = 1, 1, time.Hour
	run(t, c, func(t *testing.T, s *server, q *delivery.Queue[int], stats *delivery.Stats) {
		s.set(down)
		add(q, 0, 100)
		time.Sleep(time.Second)
		for range 5 {
			q.Flush(context.Background())
		}
		if stats.Snapshot().Dropped != 0 || s.requests() != 6 {
			t.Errorf("%d requests, %+v", s.requests(), stats.Snapshot())
		}
	})
}

// T14: default settings lose nothing in an outage.
func TestOutagesLoseNothing(t *testing.T) {
	for _, outage := range []time.Duration{20 * time.Second, time.Minute} {
		run(t, defaults(), func(t *testing.T, s *server, q *delivery.Queue[int], stats *delivery.Stats) {
			s.set(down)
			n := 0
			for end := time.Now().Add(outage); time.Now().Before(end); n++ {
				q.Add(n, 300)
				time.Sleep(10 * time.Millisecond)
			}
			s.set(nil)
			back := time.Now()
			for len(s.received()) < n && time.Since(back) < time.Minute {
				time.Sleep(time.Second)
			}
			if !slices.Equal(s.received(), sequence(0, n)) || time.Since(back) > 12*time.Second {
				t.Errorf("outage %v: %d of %d after %v", outage, len(s.received()), n, time.Since(back))
			}
		})
	}
}

// Delivering spans waits for a healthy server and gives up at once on a failing
// one, leaving them buffered.
func TestDeliver(t *testing.T) {
	run(t, defaults(), func(t *testing.T, s *server, q *delivery.Queue[int], _ *delivery.Stats) {
		add(q, 0, 5)
		if !q.Deliver(context.Background()) || len(s.received()) != 5 {
			t.Fatalf("received %d", len(s.received()))
		}
		s.set(down)
		add(q, 5, 10)
		started := time.Now()
		if q.Deliver(context.Background()) || time.Since(started) > time.Second {
			t.Errorf("waited %v", time.Since(started))
		}
		add(q, 10, 15)
		if q.Deliver(context.Background()) || time.Since(started) > time.Second {
			t.Errorf("waited %v", time.Since(started))
		}
		s.set(nil)
		time.Sleep(20 * time.Second)
		if len(s.received()) != 15 {
			t.Errorf("received %d", len(s.received()))
		}
	})
}

func TestConcurrentUse(t *testing.T) {
	run(t, defaults(), func(t *testing.T, s *server, q *delivery.Queue[int], stats *delivery.Stats) {
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				for i := range 500 {
					q.Add(i, 10)
					if i%100 == 0 {
						q.Flush(context.Background())
					}
				}
			})
		}
		wg.Wait()
		q.Flush(context.Background())
		if stats.Snapshot().Sent != 4000 || s.overlapped() {
			t.Errorf("%+v overlap %v", stats.Snapshot(), s.overlapped())
		}
	})
}

func TestPanickingSendDoesNotCrash(t *testing.T) {
	run(t, defaults(), func(t *testing.T, s *server, q *delivery.Queue[int], stats *delivery.Stats) {
		s.set(func(context.Context, []int) delivery.Result { panic("boom") })
		add(q, 0, 5)
		q.Flush(context.Background())
		if stats.Snapshot().Dropped != 5 {
			t.Errorf("%+v", stats.Snapshot())
		}
	})
}

// T06 at the default batch size: two batches refused in full, then the rest are
// tried once each, until the server accepts one again.
func TestEverythingRefused(t *testing.T) {
	c := defaults()
	var warnings []string
	var mu sync.Mutex
	c.Logf = func(format string, _ ...any) {
		mu.Lock()
		defer mu.Unlock()
		if strings.Contains(format, "in full") {
			warnings = append(warnings, format)
		}
	}
	run(t, c, func(t *testing.T, s *server, q *delivery.Queue[int], stats *delivery.Stats) {
		s.set(always(delivery.Refused))
		add(q, 0, 1000)
		q.Flush(context.Background())
		// 1 + 2*64 for each of the first two, one for each of the other eight
		if s.requests() != 2*129+8 || s.requests() >= 300 || stats.Snapshot().Dropped != 1000 {
			t.Errorf("%d requests, %+v", s.requests(), stats.Snapshot())
		}
		add(q, 1000, 3000)
		q.Flush(context.Background())
		if s.requests() != 2*129+8+20 || stats.Snapshot().Dropped != 3000 {
			t.Errorf("%d requests, %+v", s.requests(), stats.Snapshot())
		}
		mu.Lock()
		if len(warnings) != 1 {
			t.Errorf("%d warnings", len(warnings))
		}
		mu.Unlock()

		// one batch accepted, and a bad entry is searched for again
		s.set(nil)
		add(q, 3000, 3100)
		q.Flush(context.Background())
		s.set(func(_ context.Context, batch []int) delivery.Result {
			if slices.Contains(batch, 3150) {
				return delivery.Result{Outcome: delivery.Refused}
			}
			return delivery.Result{}
		})
		add(q, 3100, 3200)
		q.Flush(context.Background())
		if got := stats.Snapshot(); got.Sent != 199 || got.Dropped != 3001 {
			t.Errorf("%+v", got)
		}
	})
}

// Batches that lose only their bad entry never count as refused in full.
func TestBadEntriesAmongGoodOnes(t *testing.T) {
	run(t, defaults(), func(t *testing.T, s *server, q *delivery.Queue[int], stats *delivery.Stats) {
		s.set(func(_ context.Context, batch []int) delivery.Result {
			for _, v := range batch {
				if v%100 == 7 {
					return delivery.Result{Outcome: delivery.Refused}
				}
			}
			return delivery.Result{}
		})
		add(q, 0, 500)
		q.Flush(context.Background())
		if got := stats.Snapshot(); got.Sent != 495 || got.Dropped != 5 {
			t.Errorf("%+v", got)
		}
	})
}

// T18
func TestFlushWaitsForWhatIsQueuedBehind(t *testing.T) {
	run(t, defaults(), func(t *testing.T, s *server, q *delivery.Queue[int], _ *delivery.Stats) {
		s.set(func(context.Context, []int) delivery.Result {
			time.Sleep(time.Second)
			return delivery.Result{}
		})
		add(q, 0, 100)
		time.Sleep(time.Millisecond)
		add(q, 100, 150)
		if !q.Flush(context.Background()) || len(s.received()) != 150 {
			t.Errorf("received %d", len(s.received()))
		}
	})
}

// Only batches of ten entries or more count towards the two in a row.
func TestSmallRefusalsDoNotCount(t *testing.T) {
	for size, searched := range map[int]bool{1: true, 9: true, 10: false} {
		run(t, defaults(), func(t *testing.T, s *server, q *delivery.Queue[int], stats *delivery.Stats) {
			s.set(always(delivery.Refused))
			for i := range 2 {
				add(q, i*size, (i+1)*size)
				q.Flush(context.Background())
			}
			s.set(func(_ context.Context, batch []int) delivery.Result {
				if slices.Contains(batch, 1050) {
					return delivery.Result{Outcome: delivery.Refused}
				}
				return delivery.Result{}
			})
			add(q, 1000, 1100)
			q.Flush(context.Background())
			want := int64(0)
			if searched {
				want = 99
			}
			if got := stats.Snapshot().Sent; got != want {
				t.Errorf("after two refused batches of %d: sent %d, want %d", size, got, want)
			}
		})
	}
}

// T19: a request that ignores its context and never returns is given up on by
// the clock.
func TestRequestThatNeverSettles(t *testing.T) {
	run(t, defaults(), func(t *testing.T, s *server, q *delivery.Queue[int], stats *delivery.Stats) {
		release := make(chan struct{})
		defer close(release)
		var stuck atomic.Bool
		stuck.Store(true)
		s.set(func(context.Context, []int) delivery.Result {
			if stuck.Swap(false) {
				<-release
			}
			return delivery.Result{}
		})
		add(q, 0, 100)
		time.Sleep(time.Second)
		add(q, 100, 200)
		time.Sleep(time.Minute)
		if !slices.Equal(s.received(), sequence(0, 200)) {
			t.Errorf("received %d, %+v", len(s.received()), stats.Snapshot())
		}
		if got := stats.Snapshot(); got.Sent != 200 || got.Errors != 1 || got.Retries != 1 {
			t.Errorf("%+v", got)
		}
	})
}

func TestCloseDoesNotWaitForAStuckRequest(t *testing.T) {
	run(t, defaults(), func(t *testing.T, s *server, q *delivery.Queue[int], stats *delivery.Stats) {
		release := make(chan struct{})
		defer close(release)
		s.set(func(context.Context, []int) delivery.Result {
			<-release
			return delivery.Result{}
		})
		add(q, 0, 100)
		time.Sleep(time.Second)
		started := time.Now()
		q.Close(context.Background())
		if time.Since(started) > 12*time.Second || stats.Snapshot().Dropped != 100 {
			t.Errorf("close took %v, %+v", time.Since(started), stats.Snapshot())
		}
	})
}
