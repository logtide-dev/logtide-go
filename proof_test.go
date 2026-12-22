package logtide_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"os"
	"strings"
	"testing"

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
