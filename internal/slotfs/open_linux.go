//go:build linux

package slotfs

import (
	"errors"
	"os"
	"syscall"
)

func openRootDir(rootDir string) (int, error) {
	return syscall.Open(rootDir, syscall.O_RDONLY|syscall.O_DIRECTORY, 0)
}

func openDirNoFollow(parentFD int, name string) (int, error) {
	fd, err := syscall.Openat(parentFD, name, syscall.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return -1, err
	}
	var st syscall.Stat_t
	if fErr := syscall.Fstat(fd, &st); fErr != nil {
		_ = syscall.Close(fd)
		return -1, fErr
	}
	if st.Mode&syscall.S_IFMT != syscall.S_IFDIR {
		_ = syscall.Close(fd)
		return -1, syscall.ENOTDIR
	}
	return fd, nil
}

func openFileReadNoFollow(parentFD int, name string) (*os.File, error) {
	fd, err := syscall.Openat(parentFD, name, syscall.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), name), nil
}

func openFileWriteNoFollow(parentFD int, name string, mode uint32) (*os.File, error) {
	fd, err := syscall.Openat(parentFD, name, syscall.O_WRONLY|syscall.O_CREAT|syscall.O_TRUNC|syscall.O_NOFOLLOW, mode)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), name), nil
}

func mkdirAtNoFollow(parentFD int, name string, mode uint32) error {
	return syscall.Mkdirat(parentFD, name, mode)
}

func closeFD(fd int) {
	if fd >= 0 {
		_ = syscall.Close(fd)
	}
}

func isELOOP(err error) bool {
	return errors.Is(err, syscall.ELOOP)
}

func isENOENT(err error) bool {
	return errors.Is(err, syscall.ENOENT)
}