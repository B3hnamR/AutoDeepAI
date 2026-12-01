//go:build !windows

package main

import "errors"

// Desktop mode (an app window hosting the console) is only implemented on Windows; see
// desktop_windows.go. These stubs give the shared main.go the same symbols on every other GOOS so
// release cross-compiles and the Docker build keep working unchanged.

// runDesktop is never reached elsewhere: -desktop is rejected by main before the gateway starts.
func runDesktop(url string, hooks desktopHooks) error {
	return errors.New("desktop mode is only available on Windows; run without -desktop")
}

// singleInstance is a no-op elsewhere: desktop mode (the only caller) does not run there.
func singleInstance() (already bool, release func(), err error) { return false, func() {}, nil }

// focusExistingDesktop is a no-op elsewhere.
func focusExistingDesktop() bool { return false }

// notifyDesktopSettings is a no-op elsewhere.
func notifyDesktopSettings() {}

// notify is a no-op elsewhere: startup errors go to stderr as usual.
func notify(title, message string) {}
