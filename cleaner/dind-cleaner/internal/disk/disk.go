package disk

import (
	"fmt"
	"syscall"
)

type Stat struct {
	TotalBytes    int64
	FreeBytes     int64
	ReservedBytes int64
	TotalInodes   int64
	FreeInodes    int64
}

// assumedReserveDivisor gives ext4's default root reserve, 5% of the size.
const assumedReserveDivisor = 20

// RootReserve returns the bytes the filesystem keeps for root and whether
// that figure was measured. A filesystem filled into its reserve reports no
// available space, and ReservedBytes is then only what is left of the
// reserve, so the reserve is assumed to be at least ext4's default.
func (s Stat) RootReserve() (bytes int64, isMeasured bool) {
	if s.FreeBytes > 0 {
		return s.ReservedBytes, true
	}
	return max(s.ReservedBytes, s.TotalBytes/assumedReserveDivisor), false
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
