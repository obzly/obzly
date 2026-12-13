//go:build !linux

package browser

// sharedMemory: only Linux has /dev/shm.
func sharedMemory() uint64 { return 0 }
