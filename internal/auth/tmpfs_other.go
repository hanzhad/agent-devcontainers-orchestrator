//go:build !linux

package auth

// TmpfsMagic is the Linux statfs filesystem type magic for tmpfs.
const TmpfsMagic = 0x01021994

func defaultTmpfsChecker(_ string) error {
	return nil
}
