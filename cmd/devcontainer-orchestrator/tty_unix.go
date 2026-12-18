//go:build !windows

package main

import (
	"os"
	"syscall"
	"unsafe"
)

type winsize struct {
	Row    uint16
	Col    uint16
	Xpixel uint16
	Ypixel uint16
}

// detectOwnerTTY returns true when the process has an interactive controlling
// terminal (/dev/tty) or a terminal attached to stderr/stdout.
// It intentionally never inspects stdin so callers can pipe secrets into
// commands like auth-unlock while keeping an interactive terminal.
func detectOwnerTTY() bool {
	if f, err := os.OpenFile("/dev/tty", os.O_RDONLY, 0); err == nil {
		_ = f.Close()
		return true
	}
	return isTerminalFile(os.Stderr) || isTerminalFile(os.Stdout)
}

func isTerminalFile(f *os.File) bool {
	if f == nil {
		return false
	}
	fi, err := f.Stat()
	if err != nil || fi.Mode()&os.ModeCharDevice == 0 {
		return false
	}
	var ws winsize
	_, _, errno := syscall.Syscall(
		syscall.SYS_IOCTL,
		f.Fd(),
		uintptr(syscall.TIOCGWINSZ),
		uintptr(unsafe.Pointer(&ws)),
	)
	return errno == 0
}
