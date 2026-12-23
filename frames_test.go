package logtide_test

import (
	"context"
	"errors"
	"log/slog"
	"runtime"
	"strings"
	"testing"

	logtide "github.com/logtide-dev/logtide-sdk-go"
	"github.com/logtide-dev/logtide-sdk-go/integrations/logtideslog"
)

func TestStandardLibraryFramesAreNotInApp(t *testing.T) {
	var got *logtide.LogEntry
	client, err := logtide.NewClient(logtide.ClientOptions{
		Service: "s", Transport: logtide.NoopTransport{},
		BeforeSend: func(e *logtide.LogEntry, _ *logtide.EventHint) *logtide.LogEntry { got = e; return e },
	})
	if err != nil {
		t.Fatal(err)
	}
	var line int
	// a standard library call between the test and the log
	_ = strings.Map(func(r rune) rune {
		_, _, line, _ = runtime.Caller(0)
		slog.New(logtideslog.New(client, nil)).ErrorContext(context.Background(), "failed", "err", errors.New("x"))
		return r
	}, "a")
	frames := got.Errors[0].Stacktrace.Frames
	// the capturing line is the innermost: the logging machinery is not part of it
	if last := frames[len(frames)-1]; last.Lineno != line+1 {
		t.Errorf("innermost frame %s line %d, want line %d", last.Function, last.Lineno, line+1)
	}
	std, own := 0, 0
	for _, f := range got.Errors[0].Stacktrace.Frames {
		switch {
		case strings.HasPrefix(f.Function, "strings."):
			std++
			if f.InApp {
				t.Errorf("%s (%s) is marked in app", f.Function, f.AbsPath)
			}
		case strings.Contains(f.Function, "TestStandardLibraryFrames"):
			own++
			if !f.InApp {
				t.Errorf("%s is not marked in app", f.Function)
			}
		}
	}
	if std == 0 || own == 0 {
		t.Errorf("%d library frames, %d of the test", std, own)
	}
}
