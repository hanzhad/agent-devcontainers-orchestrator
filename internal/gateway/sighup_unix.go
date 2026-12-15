//go:build !windows

package gateway

import (
	"os"
	"syscall"
)

func sighupSignals() []os.Signal {
	return []os.Signal{syscall.SIGHUP}
}
