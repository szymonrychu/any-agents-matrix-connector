//go:build !crashtest

// Package crash marks the places where a test may cut the process off. Only a build with the
// tag crashtest can crash; in every other build Point does nothing.
package crash

// Point does nothing in this build.
func Point(string) {}
