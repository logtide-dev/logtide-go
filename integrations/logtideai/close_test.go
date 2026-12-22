package logtideai_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace/noop"

	logtide "github.com/logtide-dev/logtide-sdk-go"
	"github.com/logtide-dev/logtide-sdk-go/integrations/logtideai"
	"github.com/logtide-dev/logtide-sdk-go/integrations/otelexport"
)

const partial = "data: {\"id\":\"c1\",\"model\":\"m1\",\"choices\":[{\"delta\":{\"content\":\"half\"}}]}\n\n"

// open starts a stream that has delivered its first event and no more.
func open(t *testing.T, o logtideai.Options) *http.Response {
	t.Helper()
	res := send(t, logtideai.OpenAI(o), "/v1/chat/completions", `{"model":"m","stream":true}`, 200, "text/event-stream", partial+"data: [DONE]\n\n")
	readAndLeave(t, res, len(partial))
	return res
}

// A stream left open is exported on close with what it received, ending when
// the last byte came.
func TestOpenStreamsEndOnClose(t *testing.T) {
	client, err := logtide.NewClient(logtide.ClientOptions{Service: "s", Transport: logtide.NoopTransport{}})
	if err != nil {
		t.Fatal(err)
	}
	for name, end := range map[string]func(*http.Response){
		"EndOpenCalls": func(*http.Response) { logtideai.EndOpenCalls() },
		"client close": func(*http.Response) { client.Close() },
		"body closed":  func(res *http.Response) { _ = res.Body.Close() },
	} {
		t.Run(name, func(t *testing.T) {
			tp, rec := recorder()
			res := open(t, logtideai.Options{TracerProvider: tp, CaptureContent: true})
			read := time.Now()
			time.Sleep(100 * time.Millisecond)
			end(res)
			s := one(t, rec)
			if s.Status().Code == codes.Error {
				t.Errorf("an open stream is not an error: %v", s.Status())
			}
			wantAttr(t, s, "gen_ai.response.id", "c1")
			wantAttr(t, s, "gen_ai.output.messages", `[{"parts":[{"content":"half","type":"text"}],"role":"assistant"}]`)
			if s.EndTime().After(read) || s.EndTime().Before(s.StartTime()) {
				t.Errorf("ended %v after the last byte", s.EndTime().Sub(read))
			}
			_ = res.Body.Close()
		})
	}
}

func TestCallInFlightEndsOnClose(t *testing.T) {
	tp, rec := recorder()
	req, _ := http.NewRequest(http.MethodPost, "http://provider.invalid/v1/chat/completions", strings.NewReader(`{"model":"m","stream":true}`))
	res, err := logtideai.OpenAI(logtideai.Options{TracerProvider: tp})(req, func(*http.Request) (*http.Response, error) {
		logtideai.EndOpenCalls()
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(partial))}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	consume(t, res, partial)
	if one(t, rec).Name() != "chat m" {
		t.Error(rec.Ended()[0].Name())
	}
}

// Shutting down the provider of ConfigureTracing is enough.
func TestProviderShutdownExportsOpenStreams(t *testing.T) {
	var mu sync.Mutex
	var exported strings.Builder
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		exported.Write(body)
		mu.Unlock()
	}))
	defer server.Close()
	tp, err := otelexport.ConfigureTracing(otelexport.TracingOptions{APIURL: server.URL, APIKey: "k", Service: "s"})
	if err != nil {
		t.Fatal(err)
	}
	defer otel.SetTracerProvider(noop.NewTracerProvider())
	res := open(t, logtideai.Options{})
	if err := tp.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	mu.Lock()
	defer mu.Unlock()
	if !strings.Contains(exported.String(), "chat m") || !strings.Contains(exported.String(), "c1") {
		t.Errorf("not exported: %q", exported.String())
	}
}

// Closing while streams are being read is safe.
func TestCloseWhileReading(t *testing.T) {
	tp, rec := recorder()
	var wg sync.WaitGroup
	for range 20 {
		res := send(t, logtideai.OpenAI(logtideai.Options{TracerProvider: tp}), "/v1/chat/completions", `{"model":"m","stream":true}`, 200, "text/event-stream", strings.Repeat(partial, 50))
		wg.Go(func() {
			_, _ = io.Copy(io.Discard, res.Body)
			_ = res.Body.Close()
		})
		wg.Go(logtideai.EndOpenCalls)
	}
	wg.Wait()
	if len(rec.Ended()) != 20 {
		t.Errorf("%d of 20 spans", len(rec.Ended()))
	}
}

// Cancelling the context of an unread stream ends it at the last byte too.
func TestCancelledStreamEndsAtItsLastByte(t *testing.T) {
	tp, rec := recorder()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "http://provider.invalid/v1/chat/completions", strings.NewReader(`{"model":"m","stream":true}`))
	res, err := logtideai.OpenAI(logtideai.Options{TracerProvider: tp})(req, func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(partial + partial))}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	readAndLeave(t, res, len(partial))
	read := time.Now()
	time.Sleep(100 * time.Millisecond)
	cancel()
	for range 500 {
		if len(rec.Ended()) == 1 {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	s := one(t, rec)
	if s.Status().Code == codes.Error || s.EndTime().After(read) {
		t.Errorf("status %v, ended %v after the last byte", s.Status(), s.EndTime().Sub(read))
	}
}
