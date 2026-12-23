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

func TestModuleFromFunc(t *testing.T) {
	for fn, want := range map[string]string{
		"main.main":                          "main",
		"main.main.func1":                    "main",
		"shop/api.Handle.func2.1":            "shop/api",
		"github.com/a/b.T.Value":             "github.com/a/b",
		"github.com/a/b.(*T).Pointer.func1":  "github.com/a/b",
		"github.com/a/b.Map[go.shape.int]":   "github.com/a/b",
		"github.com/a/b.(*T[x/y.Z]).M":       "github.com/a/b",
		"gopkg.in/yaml.v3.(*Decoder).Decode": "gopkg.in/yaml.v3",
		"gopkg.in/yaml%2ev3.Marshal":         "gopkg.in/yaml%2ev3",
		"github.com/a/b.glob..func1":         "github.com/a/b",
	} {
		if got := moduleFromFunc(fn); got != want {
			t.Errorf("moduleFromFunc(%s) = %s, want %s", fn, got, want)
		}
	}
}
