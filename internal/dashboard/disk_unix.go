//go:build linux || darwin || freebsd

package dashboard

import "syscall"

// diskFree returns the free and total bytes of the file system holding path.
func diskFree(path string) (free, total uint64, ok bool) {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(path, &stat); err != nil {
		return 0, 0, false
	}
	return stat.Bavail * uint64(stat.Bsize), stat.Blocks * uint64(stat.Bsize), true
}
