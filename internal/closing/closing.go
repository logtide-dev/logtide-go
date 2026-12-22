// Package closing lets parts of the SDK finish what is still open when the SDK
// is closed. Go has no exit hook: this runs on Close and Shutdown only.
package closing

import "sync"

var (
	mu    sync.Mutex
	hooks []func()
)

// Register adds a function for Run to call.
func Register(hook func()) {
	mu.Lock()
	defer mu.Unlock()
	hooks = append(hooks, hook)
}

// Run calls the registered functions. A panic of one stops nothing.
func Run() {
	mu.Lock()
	run := hooks
	mu.Unlock()
	for _, hook := range run {
		func() {
			defer func() { _ = recover() }()
			hook()
		}()
	}
}
