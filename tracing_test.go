package logtide_test

import (
	"testing"

	logtide "github.com/logtide-dev/logtide-sdk-go"
)

func TestParseTraceparent(t *testing.T) {
	tests := []struct {
		name    string
		header  string
		traceID string
		spanID  string
		sampled bool
		wantErr bool
	}{
		{
			name:    "sampled",
			header:  "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01",
			traceID: "4bf92f3577b34da6a3ce929d0e0e4736",
			spanID:  "00f067aa0ba902b7",
			sampled: true,
		},
		{
			name:    "not sampled",
			header:  "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-00",
			traceID: "4bf92f3577b34da6a3ce929d0e0e4736",
			spanID:  "00f067aa0ba902b7",
			sampled: false,
		},
		{
			name:    "malformed",
			header:  "invalid-header",
			wantErr: true,
		},
		{
			name:    "wrong version",
			header:  "01-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			traceID, spanID, sampled, err := logtide.ParseTraceparent(tt.header)
			if (err != nil) != tt.wantErr {
				t.Fatalf("ParseTraceparent(%q) err = %v, wantErr %v", tt.header, err, tt.wantErr)
			}
			if tt.wantErr {
				return
			}
			if traceID != tt.traceID {
				t.Errorf("traceID = %q, want %q", traceID, tt.traceID)
			}
			if spanID != tt.spanID {
				t.Errorf("spanID = %q, want %q", spanID, tt.spanID)
			}
			if sampled != tt.sampled {
				t.Errorf("sampled = %v, want %v", sampled, tt.sampled)
			}
		})
	}
}

func TestFormatTraceparent(t *testing.T) {
	got := logtide.FormatTraceparent("4bf92f3577b34da6a3ce929d0e0e4736", "00f067aa0ba902b7", true)
	want := "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
	if got != want {
		t.Errorf("FormatTraceparent() = %q, want %q", got, want)
	}

	got2 := logtide.FormatTraceparent("4bf92f3577b34da6a3ce929d0e0e4736", "00f067aa0ba902b7", false)
	if got2[len(got2)-2:] != "00" {
		t.Errorf("unsampled flags = %q, want 00", got2[len(got2)-2:])
	}
}

func TestParseTraceparentStrict(t *testing.T) {
	const tid = "4bf92f3577b34da6a3ce929d0e0e4736"
	const sid = "00f067aa0ba902b7"
	cases := []struct {
		name    string
		header  string
		sampled bool
		wantErr bool
	}{
		{"flags 03 is sampled", "00-" + tid + "-" + sid + "-03", true, false},
		{"flags 09 is sampled", "00-" + tid + "-" + sid + "-09", true, false},
		{"flags 02 is not sampled", "00-" + tid + "-" + sid + "-02", false, false},
		{"flags fe is not sampled", "00-" + tid + "-" + sid + "-fe", false, false},
		{"all zero trace id", "00-00000000000000000000000000000000-" + sid + "-01", false, true},
		{"all zero span id", "00-" + tid + "-0000000000000000-01", false, true},
		{"non hex trace id", "00-zzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzz-" + sid + "-01", false, true},
		{"non hex span id", "00-" + tid + "-00f067aa0ba902bg-01", false, true},
		{"non hex flags", "00-" + tid + "-" + sid + "-0g", false, true},
		{"uppercase hex", "00-4BF92F3577B34DA6A3CE929D0E0E4736-" + sid + "-01", false, true},
		{"version ff", "ff-" + tid + "-" + sid + "-01", false, true},
		{"version 00 with extra field", "00-" + tid + "-" + sid + "-01-extra", false, true},
		{"surrounding spaces", " 00-" + tid + "-" + sid + "-01 ", true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			traceID, spanID, sampled, err := logtide.ParseTraceparent(tc.header)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
			if tc.wantErr {
				return
			}
			if traceID != tid || spanID != sid {
				t.Errorf("ids = %s/%s", traceID, spanID)
			}
			if sampled != tc.sampled {
				t.Errorf("sampled = %v, want %v", sampled, tc.sampled)
			}
		})
	}
}
