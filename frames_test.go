package logtide_test

import (
	"context"
	"errors"
	"log/slog"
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
	slog.New(logtideslog.New(client, nil)).ErrorContext(context.Background(), "failed", "err", errors.New("x"))
	std, own := 0, 0
	for _, f := range got.Errors[0].Stacktrace.Frames {
		switch {
		case strings.HasPrefix(f.Function, "log/slog."):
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
