package logtide

import "testing"

func TestIsStandardLibrary(t *testing.T) {
	cases := []struct {
		fn, file, src, module string
		standard              bool
	}{
		{"log/slog.(*Logger).log", "/usr/local/go/src/log/slog/logger.go", "/usr/local/go/src/", "shop", true},
		{"net/http.HandlerFunc.ServeHTTP", "/usr/local/go/src/net/http/server.go", "/usr/local/go/src/", "shop", true},
		{"main.main", "/home/me/shop/main.go", "/usr/local/go/src/", "shop", false},
		{"shop/api.Handle", "/home/me/shop/api/h.go", "/usr/local/go/src/", "shop", false},
		// built with -trimpath: files are named after their package
		{"log/slog.(*Logger).log", "log/slog/logger.go", "", "shop", true},
		{"main.main", "shop/main.go", "", "shop", false},
		{"shop/api.Handle", "shop/api/h.go", "", "shop", false},
		{"shop.Run", "shop/run.go", "", "shop", false},
		{"github.com/acme/x.Do", "github.com/acme/x@v1.0.0/x.go", "", "shop", false},
	}
	for _, c := range cases {
		if got := isStandard(c.fn, c.file, c.src, c.module); got != c.standard {
			t.Errorf("isStandard(%s, %s, %q) = %v", c.fn, c.file, c.src, got)
		}
	}
	if goSource == "" {
		t.Error("the path of the standard library was not found")
	}
	if isInApp("strings.Index", goSource+"strings/strings.go") {
		t.Error("the standard library is marked in app")
	}
}
