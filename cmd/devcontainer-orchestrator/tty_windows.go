//go:build windows

package main

import (
	"os"
	"syscall"
)

// detectOwnerTTY returns true when stderr or stdout is attached to an
// interactive Windows console. It intentionally never inspects stdin so
// callers can pipe secrets into commands like auth-unlock.
func detectOwnerTTY() bool {
	return isConsoleFile(os.Stderr) || isConsoleFile(os.Stdout)
}

func isConsoleFile(f *os.File) bool {
	if f == nil {
		return false
	}
	var mode uint32
	return syscall.GetConsoleMode(syscall.Handle(f.Fd()), &mode) == nil
}
