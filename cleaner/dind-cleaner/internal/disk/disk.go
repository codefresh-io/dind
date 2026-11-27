package disk

import (
	"fmt"
	"syscall"
)

type Stat struct {
	TotalBytes, FreeBytes   int64
	ReservedBytes           int64
	TotalInodes, FreeInodes int64
}

func Read(path string) (Stat, error) {
	var fs syscall.Statfs_t
	if err := syscall.Statfs(path, &fs); err != nil {
		return Stat{}, fmt.Errorf("statfs %s: %w", path, err)
	}
	bsize := int64(fs.Bsize)
	reserved := (int64(fs.Bfree) - int64(fs.Bavail)) * bsize
	if reserved < 0 {
		reserved = 0
	}
	return Stat{
		TotalBytes:    int64(fs.Blocks) * bsize,
		FreeBytes:     int64(fs.Bavail) * bsize,
		ReservedBytes: reserved,
		TotalInodes:   int64(fs.Files),
		FreeInodes:    int64(fs.Ffree),
	}, nil
}
