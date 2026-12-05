//go:build linux

package collect

import "syscall"

func sysStatfs(path string) (StatfsResult, error) {
	var b syscall.Statfs_t
	if err := syscall.Statfs(path, &b); err != nil {
		return StatfsResult{}, err
	}
	return StatfsResult{Blocks: uint64(b.Blocks), Bfree: uint64(b.Bfree), Bavail: uint64(b.Bavail),
		Files: uint64(b.Files), Ffree: uint64(b.Ffree), Bsize: uint64(b.Bsize)}, nil
}
