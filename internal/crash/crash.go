//go:build crashtest

// Package crash marks the places where a test may cut the process off. Only a build with the
// tag crashtest can crash; in every other build Point does nothing.
package crash

import (
	"os"
	"sync/atomic"
)

var current atomic.Pointer[func(string)]

// Point ends the process with code 137, like a kill, when KMC_CRASH_AT is name. While a
// function is set with Set it calls that function instead.
func Point(name string) {
	if f := current.Load(); f != nil {
		(*f)(name)
		return
	}
	if name == os.Getenv("KMC_CRASH_AT") {
		os.Exit(137)
	}
}

// Set makes Point call f, for tests inside one process. restore brings back what was set before.
func Set(f func(name string)) (restore func()) {
	before := current.Swap(&f)
	return func() { current.Store(before) }
}
