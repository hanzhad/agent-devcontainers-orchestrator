//go:build windows

package gateway

import "os"

func sighupSignals() []os.Signal {
	return nil
}
