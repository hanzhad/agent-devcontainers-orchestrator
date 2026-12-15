//go:build linux

package cache

import (
	"os"
	"syscall"
	"time"
)

func fileLastUsed(info os.FileInfo) time.Time {
	mtime := info.ModTime()
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return mtime
	}
	atime := time.Unix(int64(st.Atim.Sec), int64(st.Atim.Nsec))
	if atime.After(mtime) {
		return atime
	}
	return mtime
}
