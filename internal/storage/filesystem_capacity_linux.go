package storage

import (
	"fmt"
	"syscall"
)

func filesystemCapacity(path string) (int64, int64, error) {
	var stats syscall.Statfs_t
	if err := syscall.Statfs(path, &stats); err != nil {
		return 0, 0, fmt.Errorf("get filesystem capacity: %w", err)
	}
	blockSize := int64(stats.Bsize)
	available := int64(stats.Bavail) * blockSize
	used := (int64(stats.Blocks) - int64(stats.Bfree)) * blockSize
	return available, used, nil
}
