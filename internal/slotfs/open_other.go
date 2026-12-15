//go:build !linux

package slotfs

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
)

var (
	fallbackMu     sync.Mutex
	fallbackDirs   = map[int]string{}
	nextFallbackFD = 1000
	errSymlink     = errors.New("symlink encountered")
)

func openRootDir(rootDir string) (int, error) {
	info, err := os.Stat(rootDir)
	if err != nil {
		return -1, err
	}
	if !info.IsDir() {
		return -1, errors.New("not a directory")
	}
	fallbackMu.Lock()
	defer fallbackMu.Unlock()
	nextFallbackFD++
	fd := nextFallbackFD
	fallbackDirs[fd] = rootDir
	return fd, nil
}

func openDirNoFollow(parentFD int, name string) (int, error) {
	fallbackMu.Lock()
	parent, ok := fallbackDirs[parentFD]
	fallbackMu.Unlock()
	if !ok {
		return -1, os.ErrInvalid
	}
	p := filepath.Join(parent, name)
	info, err := os.Lstat(p)
	if err != nil {
		return -1, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return -1, errSymlink
	}
	if !info.IsDir() {
		return -1, errors.New("not a directory")
	}
	fallbackMu.Lock()
	defer fallbackMu.Unlock()
	nextFallbackFD++
	fd := nextFallbackFD
	fallbackDirs[fd] = p
	return fd, nil
}

func openFileReadNoFollow(parentFD int, name string) (*os.File, error) {
	fallbackMu.Lock()
	parent, ok := fallbackDirs[parentFD]
	fallbackMu.Unlock()
	if !ok {
		return nil, os.ErrInvalid
	}
	p := filepath.Join(parent, name)
	info, err := os.Lstat(p)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, errSymlink
	}
	return os.Open(p)
}

func openFileWriteNoFollow(parentFD int, name string, mode uint32) (*os.File, error) {
	fallbackMu.Lock()
	parent, ok := fallbackDirs[parentFD]
	fallbackMu.Unlock()
	if !ok {
		return nil, os.ErrInvalid
	}
	p := filepath.Join(parent, name)
	info, err := os.Lstat(p)
	if err == nil && info.Mode()&os.ModeSymlink != 0 {
		return nil, errSymlink
	}
	return os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, os.FileMode(mode))
}

func mkdirAtNoFollow(parentFD int, name string, mode uint32) error {
	fallbackMu.Lock()
	parent, ok := fallbackDirs[parentFD]
	fallbackMu.Unlock()
	if !ok {
		return os.ErrInvalid
	}
	return os.Mkdir(filepath.Join(parent, name), os.FileMode(mode))
}

func closeFD(fd int) {
	fallbackMu.Lock()
	delete(fallbackDirs, fd)
	fallbackMu.Unlock()
}

func isELOOP(err error) bool {
	return errors.Is(err, errSymlink)
}

func isENOENT(err error) bool {
	return errors.Is(err, os.ErrNotExist)
}