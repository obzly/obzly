//go:build unix

package segments

import "syscall"

// diskSpace is the size and free space (for unprivileged writers) of the
// volume holding dir; ok is false when it can't be read.
func diskSpace(dir string) (total, free int64, ok bool) {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(dir, &stat); err != nil {
		return 0, 0, false
	}
	blockSize := int64(stat.Bsize) //nolint:unconvert // uint32 on darwin, int64 on linux
	return int64(stat.Blocks) * blockSize, int64(stat.Bavail) * blockSize, true
}
