//go:build !windows

package project

import (
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

func isRootProcess() bool {
	return os.Geteuid() == 0
}

func ownerUIDGID(path string) (int, int, bool) {
	info, err := os.Lstat(path)
	if err != nil {
		return 0, 0, false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return 0, 0, false
	}
	return int(st.Uid), int(st.Gid), true
}

func chownPath(path string, uid, gid int) {
	if uid == 0 && gid == 0 {
		return
	}
	_ = os.Lchown(path, uid, gid)
}

func chownPathRecursive(root string, uid, gid int) {
	if uid == 0 && gid == 0 {
		return
	}
	_ = filepath.WalkDir(root, func(p string, _ fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		_ = os.Lchown(p, uid, gid)
		return nil
	})
}
