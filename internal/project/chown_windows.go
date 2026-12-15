//go:build windows

package project

func isRootProcess() bool {
	return false
}

func ownerUIDGID(_ string) (int, int, bool) {
	return 0, 0, false
}

func chownPath(_ string, _, _ int) {}

func chownPathRecursive(_ string, _, _ int) {}
