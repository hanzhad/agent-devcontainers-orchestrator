//go:build linux

package auth

import (
	"fmt"
	"syscall"
)

// TmpfsMagic is the Linux statfs filesystem type magic for tmpfs.
const TmpfsMagic = 0x01021994

func defaultTmpfsChecker(path string) error {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return fmt.Errorf("statfs %q: %w", path, err)
	}
	if int64(st.Type) != TmpfsMagic {
		return fmt.Errorf("runtime dir %q is not backed by tmpfs (magic 0x%x)", path, uint64(st.Type))
	}
	return nil
}
