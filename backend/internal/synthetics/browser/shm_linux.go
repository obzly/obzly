package browser

import "syscall"

// sharedMemory is /dev/shm's size in bytes, 0 when it can't be read.
func sharedMemory() uint64 {
	var stat syscall.Statfs_t
	if err := syscall.Statfs("/dev/shm", &stat); err != nil || stat.Bsize <= 0 {
		return 0
	}
	return stat.Blocks * uint64(stat.Bsize)
}
