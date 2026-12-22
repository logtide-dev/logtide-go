package logtide_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"

	logtide "github.com/logtide-dev/logtide-sdk-go"
)

// wire is what an entry looks like to the server.
func wire(t *testing.T, e logtide.LogEntry) (map[string]any, map[string]any) {
	t.Helper()
	data, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	var top map[string]any
	if err := json.Unmarshal(data, &top); err != nil {
		t.Fatal(err)
	}
	md, _ := top["metadata"].(map[string]any)
	return top, md
}

func asJSON(v any) string {
	data, _ := json.Marshal(v)
	return string(data)
}

type wrapped struct{ cause error }

func (w *wrapped) Error() string { return "boom: " + w.cause.Error() }
func (w *wrapped) Unwrap() error { return w.cause }

type selfCause struct{}

func (e *selfCause) Error() string { return "loop" }
func (e *selfCause) Unwrap() error { return e }

func TestErrorValuesInMetadata(t *testing.T) {
	err := &wrapped{errors.New("root cause")}
	var nilPointer *wrapped
	_, md := wire(t, logtide.LogEntry{
		Metadata: map[string]any{
			"err": err, "nested": map[string]any{"list": []any{err}}, "errs": []error{err},
			"joined": errors.Join(errors.New("a"), errors.New("b")), "loop": &selfCause{}, "nil": nilPointer,
		},
		Breadcrumbs: []*logtide.Breadcrumb{{Message: "c", Data: map[string]any{"err": err}}},
	})
	want := `{"cause":{"message":"root cause","type":"*errors.errorString"},"message":"boom: root cause","type":"*logtide_test.wrapped"}`
	for name, got := range map[string]any{
		"err": md["err"], "nested": md["nested"].(map[string]any)["list"].([]any)[0], "errs": md["errs"].([]any)[0],
		"breadcrumb": md["breadcrumbs"].([]any)[0].(map[string]any)["data"].(map[string]any)["err"],
	} {
		if asJSON(got) != want {
			t.Errorf("%s = %s", name, asJSON(got))
		}
	}
	if s := asJSON(md["joined"]); !strings.Contains(s, `"a\nb"`) {
		t.Errorf("joined = %s", s)
	}
	if n := strings.Count(asJSON(md["loop"]), `"loop"`); n < 1 || n > 10 {
		t.Errorf("loop = %s", asJSON(md["loop"]))
	}
}

// An error under the reserved key has the shape the server groups by.
func TestErrorAsTheException(t *testing.T) {
	_, md := wire(t, logtide.LogEntry{Metadata: map[string]any{"exception": &wrapped{errors.New("root cause")}}})
	ex, _ := md["exception"].(map[string]any)
	cause, _ := ex["cause"].(map[string]any)
	if ex["language"] != "go" || ex["message"] != "boom: root cause" || cause["language"] != "go" {
		t.Errorf("exception = %s", asJSON(md["exception"]))
	}
}

func TestBigIntegersAndOddFloats(t *testing.T) {
	huge, _ := new(big.Int).SetString("1208925819614629174706176", 10)
	_, md := wire(t, logtide.LogEntry{Metadata: map[string]any{
		"big": int64(9007199254740993), "neg": int64(-9007199254740993), "u64": uint64(math.MaxUint64),
		"very": huge, "safe": int64(9007199254740992), "small": 42, "list": []int64{9007199254740993, 1},
		"in":  map[string]any{"a": []any{int(9007199254740993)}},
		"nan": math.NaN(), "inf": math.Inf(1), "ninf": float32(math.Inf(-1)), "floats": []float64{math.NaN(), 0.5},
		"float": 1.5e308,
	}})
	want := map[string]string{
		"big": `"9007199254740993"`, "neg": `"-9007199254740993"`, "u64": `"18446744073709551615"`,
		"very": `"1208925819614629174706176"`, "safe": `9007199254740992`, "small": `42`,
		"list": `["9007199254740993",1]`, "in": `{"a":["9007199254740993"]}`,
		"nan": `"NaN"`, "inf": `"Infinity"`, "ninf": `"-Infinity"`, "floats": `["NaN",0.5]`, "float": `1.5e+308`,
	}
	for key, w := range want {
		if got := asJSON(md[key]); got != w {
			t.Errorf("%s = %s, want %s", key, got, w)
		}
	}
}

func TestHostnameOnTheWire(t *testing.T) {
	top, md := wire(t, logtide.LogEntry{ServerName: "web-1"})
	if top["hostname"] != "web-1" || md["server_name"] != "web-1" {
		t.Errorf("hostname %v, server_name %v", top["hostname"], md["server_name"])
	}
	top, _ = wire(t, logtide.LogEntry{})
	if _, ok := top["hostname"]; ok {
		t.Error("an empty host name is sent")
	}
	top, _ = wire(t, logtide.LogEntry{ServerName: strings.Repeat("h", 300)})
	if len(top["hostname"].(string)) != 255 {
		t.Error("the server refuses a longer one")
	}
	var back logtide.LogEntry
	if err := json.Unmarshal([]byte(`{"hostname":"web-2","service":"s","level":"info","message":"m"}`), &back); err != nil || back.ServerName != "web-2" {
		t.Errorf("read back %q %v", back.ServerName, err)
	}
}

// What is set on the global scope reaches every entry of the client of Init,
// however it is logged.
func TestGlobalScopeAppliesToTheClient(t *testing.T) {
	var got []*logtide.LogEntry
	logtide.Init(logtide.ClientOptions{
		Service: "s", Transport: logtide.NoopTransport{},
		BeforeSend: func(e *logtide.LogEntry, _ *logtide.EventHint) *logtide.LogEntry {
			got = append(got, e)
			return e
		},
	})
	client := logtide.CurrentHub().Client()
	logtide.CurrentHub().ConfigureScope(func(s *logtide.Scope) {
		s.SetUser(logtide.User{ID: "u-1"})
		s.SetTag("tier", "gold")
	})
	ctx := context.Background()
	client.Info(ctx, "info", nil)
	client.CaptureError(ctx, os.ErrNotExist, nil)
	client.CaptureEntry(ctx, &logtide.LogEntry{Message: "entry"})
	logtide.Info(ctx, "package", nil)
	for _, e := range got {
		if e.Tags["tier"] != "gold" || fmt.Sprint(e.Metadata["user"]) != fmt.Sprint(logtide.User{ID: "u-1"}) {
			t.Errorf("%s: tags %v, metadata %v", e.Message, e.Tags, e.Metadata)
		}
	}
	if len(got) != 4 {
		t.Fatalf("%d entries", len(got))
	}

	// a scope on the context replaces it, and another client does not see it
	got = nil
	own := logtide.NewScope(1)
	client.Info(logtide.WithScope(ctx, own), "own scope", nil)
	other, _ := logtide.NewClient(logtide.ClientOptions{
		Service: "o", Transport: logtide.NoopTransport{},
		BeforeSend: func(e *logtide.LogEntry, _ *logtide.EventHint) *logtide.LogEntry {
			got = append(got, e)
			return e
		},
	})
	other.Info(ctx, "other client", nil)
	for _, e := range got {
		if e.Tags["tier"] != "" || e.Metadata["user"] != nil {
			t.Errorf("%s: tags %v, metadata %v", e.Message, e.Tags, e.Metadata)
		}
	}
}

// An error too long for an entry is trimmed like any other value.
func TestHugeErrorIsTrimmed(t *testing.T) {
	c, s := connect(t, nil)
	c.Info(bg, "x", map[string]any{"err": errors.New(strings.Repeat("e", 300<<10))})
	c.Flush(bg)
	if md := s.logs[0]["metadata"].(map[string]any); s.bodies[0] > 100<<10 || md["_truncated"] != true {
		t.Errorf("%d bytes", s.bodies[0])
	}
}

// hostname is the option of the contract, ServerName its older name.
func TestHostnameOption(t *testing.T) {
	system, _ := os.Hostname()
	cases := map[string]struct {
		hostname   *string
		serverName string
		want       string
	}{
		"default":               {nil, "", system},
		"older name":            {nil, "old", "old"},
		"hostname":              {logtide.String("new"), "", "new"},
		"hostname wins":         {logtide.String("new"), "old", "new"},
		"empty sends none":      {logtide.String(""), "", ""},
		"empty wins over older": {logtide.String(""), "old", ""},
	}
	for name, c := range cases {
		var got *logtide.LogEntry
		client, err := logtide.NewClient(logtide.ClientOptions{
			Service: "s", Transport: logtide.NoopTransport{}, Hostname: c.hostname, ServerName: c.serverName,
			BeforeSend: func(e *logtide.LogEntry, _ *logtide.EventHint) *logtide.LogEntry { got = e; return e },
		})
		if err != nil {
			t.Fatal(err)
		}
		client.Info(context.Background(), "m", nil)
		top, md := wire(t, *got)
		sent, present := top["hostname"]
		if c.want == "" {
			if present || md["server_name"] != nil {
				t.Errorf("%s: hostname %v, server_name %v", name, sent, md["server_name"])
			}
		} else if sent != c.want {
			t.Errorf("%s: hostname %v, want %s", name, sent, c.want)
		}
	}
}

// deep calls fn a given number of calls down.
func deep(n int, fn func()) {
	if n == 0 {
		fn()
		return
	}
	deep(n-1, fn)
}

type sentFrame struct {
	Function string `json:"function"`
	Line     int    `json:"line"`
}

type sentException struct {
	Message    string         `json:"message"`
	Stacktrace []sentFrame    `json:"stacktrace"`
	Cause      *sentException `json:"cause"`
}

func exceptionOf(t *testing.T, e logtide.LogEntry) *sentException {
	t.Helper()
	data, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	var sent struct {
		Metadata struct {
			Exception *sentException `json:"exception"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal(data, &sent); err != nil || sent.Metadata.Exception == nil {
		t.Fatalf("%v %s", err, data)
	}
	return sent.Metadata.Exception
}

// On the wire the line that captured comes first; processors keep reading the
// documented order, outermost first.
func TestInnermostFrameIsSentFirst(t *testing.T) {
	var got *logtide.LogEntry
	client, err := logtide.NewClient(logtide.ClientOptions{
		Service: "s", Transport: logtide.NoopTransport{},
		BeforeSend: func(e *logtide.LogEntry, _ *logtide.EventHint) *logtide.LogEntry { got = e; return e },
	})
	if err != nil {
		t.Fatal(err)
	}
	var line int
	deep(150, func() {
		_, _, line, _ = runtime.Caller(0)
		client.CaptureError(context.Background(), &wrapped{errors.New("root cause")}, nil) // the line after
	})
	line++

	public := got.Errors[0].Stacktrace.Frames
	if last := public[len(public)-1]; last.Lineno != line {
		t.Errorf("processors: the last frame is line %d, want %d", last.Lineno, line)
	}
	for ex, n := exceptionOf(t, *got), 0; ; ex, n = ex.Cause, n+1 {
		if ex == nil {
			if n != 2 {
				t.Errorf("%d exceptions", n)
			}
			break
		}
		if len(ex.Stacktrace) != 100 || ex.Stacktrace[0].Line != line || !strings.Contains(ex.Stacktrace[1].Function, "deep") {
			t.Errorf("%s: %d frames, first %+v, want line %d", ex.Message, len(ex.Stacktrace), ex.Stacktrace[:min(2, len(ex.Stacktrace))], line)
		}
	}

	// read back, the order is the public one again
	data, _ := json.Marshal(*got)
	var back logtide.LogEntry
	if err := json.Unmarshal(data, &back); err != nil {
		t.Fatal(err)
	}
	frames := back.Errors[0].Stacktrace.Frames
	if frames[len(frames)-1].Lineno != line {
		t.Errorf("read back: last line %d", frames[len(frames)-1].Lineno)
	}
}

// Trimming an entry for size drops the outermost frames first.
func TestTrimmedEntryKeepsTheInnermostFrames(t *testing.T) {
	c, s := connect(t, nil)
	var chain []logtide.Exception
	for range 10 {
		frames := make([]logtide.Frame, 100)
		for i := range frames {
			frames[i] = logtide.Frame{Function: strings.Repeat("f", 200), Lineno: i + 1}
		}
		chain = append(chain, logtide.Exception{Type: "t", Value: "v", Stacktrace: &logtide.Stacktrace{Frames: frames}})
	}
	entry := &logtide.LogEntry{Message: "m", Errors: chain}
	c.CaptureEntry(bg, entry)
	c.Flush(bg)
	if len(s.bodies) != 1 || s.bodies[0] > 100<<10 {
		t.Fatalf("%v bytes", s.bodies)
	}
	ex := s.logs[0]["metadata"].(map[string]any)["exception"].(map[string]any)
	for ex != nil {
		frames := ex["stacktrace"].([]any)
		if len(frames) < 10 || frames[0].(map[string]any)["line"] != 100.0 {
			t.Errorf("%d frames, first %v", len(frames), frames[0])
		}
		ex, _ = ex["cause"].(map[string]any)
	}
	if len(chain[0].Stacktrace.Frames) != 100 {
		t.Error("the caller's entry was changed")
	}
}

// The server reads ten causes; an error that is its own cause ends there.
func TestCauseThatLoops(t *testing.T) {
	var got *logtide.LogEntry
	client, _ := logtide.NewClient(logtide.ClientOptions{
		Service: "s", Transport: logtide.NoopTransport{},
		BeforeSend: func(e *logtide.LogEntry, _ *logtide.EventHint) *logtide.LogEntry { got = e; return e },
	})
	done := make(chan struct{})
	go func() {
		client.CaptureError(context.Background(), &selfCause{}, nil)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("CaptureError does not return")
	}
	if len(got.Errors) != 10 {
		t.Errorf("%d causes", len(got.Errors))
	}
}

type shop struct{}

//go:noinline
func (shop) value(fn func()) { fn() }

//go:noinline
func (*shop) pointer(fn func()) { fn() }

// A function is named once, as Go prints it, and its package is the package.
func TestFunctionNamesAreQualifiedOnce(t *testing.T) {
	var got *logtide.LogEntry
	client, err := logtide.NewClient(logtide.ClientOptions{
		Service: "s", Transport: logtide.NoopTransport{},
		BeforeSend: func(e *logtide.LogEntry, _ *logtide.EventHint) *logtide.LogEntry { got = e; return e },
	})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	(shop{}).value(func() {
		new(shop).pointer(func() {
			func() {
				pcs := make([]uintptr, 32)
				frames := runtime.CallersFrames(pcs[:runtime.Callers(1, pcs)])
				for {
					f, more := frames.Next()
					if strings.HasPrefix(f.Function, "github.com/logtide-dev/logtide-sdk-go_test.") {
						names = append(names, f.Function)
					}
					if !more {
						break
					}
				}
				client.CaptureError(context.Background(), errors.New("x"), nil)
			}()
		})
	})
	sent := exceptionOf(t, *got).Stacktrace
	var functions []string
	for _, f := range sent {
		functions = append(functions, f.Function)
	}
	if len(names) < 6 || len(functions) < len(names) || strings.Join(functions[:len(names)], "\n") != strings.Join(names, "\n") {
		t.Errorf("sent:\n%s\nwant:\n%s", strings.Join(functions, "\n"), strings.Join(names, "\n"))
	}
	for _, f := range got.Errors[0].Stacktrace.Frames {
		if strings.HasPrefix(f.Function, "github.com/logtide-dev/logtide-sdk-go_test.") && f.Module != "github.com/logtide-dev/logtide-sdk-go_test" {
			t.Errorf("module of %s: %s", f.Function, f.Module)
		}
	}
}

// Read back, a frame is what it was, whether its name was full or short; a
// frame built by hand with a short name is still sent qualified.
func TestFunctionNameRoundTrip(t *testing.T) {
	for function, sent := range map[string]string{
		"gopkg.in/yaml.v3.(*Decoder).Decode": "gopkg.in/yaml.v3.(*Decoder).Decode",
		"Decode":                             "gopkg.in/yaml.v3.Decode",
	} {
		e := logtide.LogEntry{Errors: []logtide.Exception{{Type: "t", Value: "v", Stacktrace: &logtide.Stacktrace{
			Frames: []logtide.Frame{{Function: function, Module: "gopkg.in/yaml.v3"}},
		}}}}
		if got := exceptionOf(t, e).Stacktrace[0].Function; got != sent {
			t.Errorf("%s sent as %s", function, got)
		}
		data, _ := json.Marshal(e)
		var back logtide.LogEntry
		if err := json.Unmarshal(data, &back); err != nil || back.Errors[0].Stacktrace.Frames[0].Function != function {
			t.Errorf("%s read back as %+v %v", function, back.Errors, err)
		}
	}
}
