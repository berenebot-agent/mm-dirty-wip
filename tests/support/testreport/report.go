// Package testreport provides assertion and diagnostic helpers for tests.
package testreport

import "testing"

// Equal reports the source location and both values when they differ.
func Equal[T comparable](t testing.TB, got, want T) {
	t.Helper()
	if got != want {
		t.Errorf("ASSERT expected %v, got %v", want, got)
	}
}

// Note records a diagnostic at its call site.
func Note(t testing.TB, message string) {
	t.Helper()
	t.Log(message)
}
