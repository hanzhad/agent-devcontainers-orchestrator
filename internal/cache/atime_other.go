//go:build !linux

package cache

import (
	"os"
	"time"
)

func fileLastUsed(info os.FileInfo) time.Time {
	return info.ModTime()
}
