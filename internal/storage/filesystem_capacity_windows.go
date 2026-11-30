package storage

import (
	"fmt"

	"golang.org/x/sys/windows"
)

func filesystemCapacity(path string) (int64, int64, error) {
	directory, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, 0, fmt.Errorf("convert filesystem path: %w", err)
	}
	var available, total, free uint64
	if err := windows.GetDiskFreeSpaceEx(directory, &available, &total, &free); err != nil {
		return 0, 0, fmt.Errorf("get filesystem capacity: %w", err)
	}
	return int64(available), int64(total - free), nil
}
