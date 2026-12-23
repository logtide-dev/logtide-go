package logtide

import (
	"errors"
	"path/filepath"
	"reflect"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
)

const sdkPkgPrefix = "github.com/logtide-dev/logtide-sdk-go"

const (
	// maxFrames is how many frames of a stack are kept, the innermost ones:
	// the server reads no more.
	maxFrames = 100
	// maxCauses is how many errors of a chain are recorded.
	maxCauses = 10
)

// NewStacktrace captures the current goroutine's call stack, stripping
// SDK-internal and Go runtime frames. The innermost 100 frames are kept, in the
// order of Stacktrace: the innermost last.
//
// skip controls how many additional frames above the SDK boundary are skipped.
// Pass 0 to start from the immediate caller of NewStacktrace.
func NewStacktrace(skip int) *Stacktrace {
	// room over maxFrames for the frames that are left out
	pcs := make([]uintptr, maxFrames+32)
	n := runtime.Callers(skip+2, pcs) // +2: runtime.Callers + NewStacktrace
	return buildStacktrace(pcs[:n])
}

// ExtractStacktrace attempts to extract a pre-existing stack trace from err.
// It supports errors wrapped with github.com/pkg/errors or any error that
// implements a StackTrace() method returning a slice of uintptr (or a named
// type with uintptr as its underlying element type). Falls back to capturing
// the current call stack.
func ExtractStacktrace(err error) *Stacktrace {
	for depth := 0; err != nil && depth < maxCauses; depth++ {
		if pcs := tryExtractPkgErrorsStack(err); pcs != nil {
			return buildStacktrace(pcs)
		}
		err = errors.Unwrap(err)
	}
	return NewStacktrace(1)
}

// tryExtractPkgErrorsStack uses reflection to call StackTrace() on err without
// importing github.com/pkg/errors. It handles both []uintptr and named slice
// types whose elements have an underlying uintptr kind (e.g. pkg/errors.Frame).
func tryExtractPkgErrorsStack(err error) []uintptr {
	rv := reflect.ValueOf(err)
	// Guard against a non-nil interface holding a nil concrete pointer:
	// calling a method on a nil receiver would panic inside StackTrace().
	if rv.Kind() == reflect.Pointer && rv.IsNil() {
		return nil
	}
	m := rv.MethodByName("StackTrace")
	if !m.IsValid() {
		return nil
	}
	res := m.Call(nil)
	if len(res) != 1 || res[0].Kind() != reflect.Slice {
		return nil
	}
	val := res[0]
	pcs := make([]uintptr, val.Len())
	for i := 0; i < val.Len(); i++ {
		elem := val.Index(i)
		if elem.Kind() != reflect.Uintptr {
			return nil
		}
		pcs[i] = uintptr(elem.Uint())
	}
	return pcs
}

func buildStacktrace(pcs []uintptr) *Stacktrace {
	if len(pcs) == 0 {
		return &Stacktrace{}
	}

	frames := runtime.CallersFrames(pcs)
	var result []Frame
	for {
		f, more := frames.Next()
		if f.Function == "" {
			break
		}
		if !isSDKInternal(f.Function) && !isGoRuntime(f.Function) {
			result = append(result, Frame{
				Function: f.Function,
				Module:   moduleFromFunc(f.Function),
				Filename: filepath.Base(f.File),
				AbsPath:  f.File,
				Lineno:   f.Line,
				InApp:    isInApp(f.Function, f.File),
			})
		}
		if !more {
			break
		}
	}

	// The runtime lists the innermost call first. Stacktrace has it last; it is
	// turned around again when sent (see wire.go).
	result = result[:min(len(result), maxFrames)]
	slices.Reverse(result)

	return &Stacktrace{Frames: result}
}

func isSDKInternal(fn string) bool {
	if !strings.HasPrefix(fn, sdkPkgPrefix) {
		return false
	}
	// Allow external test packages ("…_test.TestXxx") to appear in stack traces.
	// Internal SDK frames end with '.' (same package) or '/' (sub-package);
	// the external test package path has '_test' immediately after the prefix.
	if len(fn) > len(sdkPkgPrefix) {
		next := fn[len(sdkPkgPrefix)]
		return next == '.' || next == '/'
	}
	return true
}

func isGoRuntime(fn string) bool {
	return strings.HasPrefix(fn, "runtime.") ||
		strings.HasPrefix(fn, "testing.") ||
		strings.HasPrefix(fn, "reflect.")
}

// goSource is where the standard library was compiled from, "" in a binary
// built with -trimpath.
var goSource = func() string {
	f := runtime.FuncForPC(reflect.ValueOf(strings.Contains).Pointer())
	if f == nil {
		return ""
	}
	file, _ := f.FileLine(f.Entry())
	return strings.TrimSuffix(file, "strings/strings.go")
}()

// mainModule is the path of the application's module.
var mainModule = func() string {
	if info, ok := debug.ReadBuildInfo(); ok {
		return info.Main.Path
	}
	return ""
}()

func isStandard(fn, file, source, module string) bool {
	if source != "" {
		return strings.HasPrefix(file, source)
	}
	// without paths: a package of the standard library has no domain in its
	// first element, and is neither main nor part of the application
	pkg := moduleFromFunc(fn)
	first, _, _ := strings.Cut(pkg, "/")
	ours := pkg == "main" || module != "" && (pkg == module || strings.HasPrefix(pkg, module+"/"))
	return !ours && !strings.Contains(first, ".")
}

func isInApp(fn, file string) bool {
	return !isGoRuntime(fn) &&
		!isStandard(fn, file, goSource, mainModule) &&
		!strings.Contains(file, "/vendor/") &&
		!strings.Contains(file, "go/pkg/mod/")
}

// moduleFromFunc returns the package of a function as the runtime names it:
// "github.com/org/pkg.(*T).Method.func1" is in "github.com/org/pkg".
func moduleFromFunc(fn string) string {
	// the type arguments of a generic function have slashes and dots of their own
	name, _, _ := strings.Cut(fn, "[")
	start := strings.LastIndex(name, "/") + 1
	first, rest, ok := strings.Cut(name[start:], ".")
	if !ok {
		return fn
	}
	end := start + len(first)
	// gopkg.in puts a version after a dot: "gopkg.in/yaml.v3.Marshal"
	if version, _, more := strings.Cut(rest, "."); more && strings.HasPrefix(name, "gopkg.in/") && strings.HasPrefix(version, "v") {
		end += 1 + len(version)
	}
	return name[:end]
}
