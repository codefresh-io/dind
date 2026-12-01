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
func (stat Stat) RootReserve() (bytes int64, isMeasured bool) {
	if stat.FreeBytes > 0 {
		return stat.ReservedBytes, true
	}
	return max(stat.ReservedBytes, stat.TotalBytes/assumedReserveDivisor), false
}

func Read(path string) (Stat, error) {
	var statfs syscall.Statfs_t
	if err := syscall.Statfs(path, &statfs); err != nil {
		return Stat{}, fmt.Errorf("statfs %s: %w", path, err)
	}
	blockSize := int64(statfs.Bsize)
	reserved := (int64(statfs.Bfree) - int64(statfs.Bavail)) * blockSize
	if reserved < 0 {
		reserved = 0
	}
	return Stat{
		TotalBytes:    int64(statfs.Blocks) * blockSize,
		FreeBytes:     int64(statfs.Bavail) * blockSize,
		ReservedBytes: reserved,
		TotalInodes:   int64(statfs.Files),
		FreeInodes:    int64(statfs.Ffree),
	}, nil
}
