//go:build windows

package updater

import "os"

// runHandoffHelper is the FD-handoff worker that TestMain starts for the
// handoff tests. Those tests, and the helper, are unix-only (handoff_test.go),
// but TestMain is shared, so Windows needs this stand-in to build the tests.
func runHandoffHelper(string) {
	os.Exit(1)
}
