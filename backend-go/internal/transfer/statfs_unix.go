package transfer

import (
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// DiskStats summarizes capacity and write access for the download target directory.
type DiskStats struct {
	Dir        string `json:"dir"`
	Exists     bool   `json:"exists"`
	Writable   bool   `json:"writable"`
	Available  bool   `json:"available"`
	TotalBytes int64  `json:"total_bytes"`
	UsedBytes  int64  `json:"used_bytes"`
	FreeBytes  int64  `json:"free_bytes"`
	MinFreeGB  int    `json:"min_free_gb"`
	LowSpace   bool   `json:"low_space"`
}

func statfs(dir string) (int64, error) {
	free, _, ok := statfsFull(dir)
	if !ok {
		return 0, fmt.Errorf("statfs failed: %s", dir)
	}
	return free, nil
}

func statfsFull(dir string) (free, total int64, ok bool) {
	cur := dir
	for i := 0; i < 16; i++ {
		var st unix.Statfs_t
		if err := unix.Statfs(cur, &st); err == nil {
			bsize := int64(st.Bsize)
			if bsize <= 0 {
				return 0, 0, false
			}
			return int64(st.Bavail) * bsize, int64(st.Blocks) * bsize, true
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	return 0, 0, false
}

// ProbeDisk returns real filesystem capacity and writability for dir.
func ProbeDisk(dir string, minFreeGB int) DiskStats {
	info, statErr := os.Stat(dir)
	exists := statErr == nil && info.IsDir()
	writable := false
	if exists {
		writable = unix.Access(dir, unix.W_OK) == nil
	} else {
		parent := filepath.Dir(dir)
		if pInfo, err := os.Stat(parent); err == nil && pInfo.IsDir() {
			writable = unix.Access(parent, unix.W_OK) == nil
		}
	}
	free, total, ok := statfsFull(dir)
	used := int64(0)
	if total > free {
		used = total - free
	}
	low := ok && minFreeGB > 0 && free < (int64(minFreeGB)<<30)
	return DiskStats{
		Dir:        dir,
		Exists:     exists,
		Writable:   writable,
		Available:  ok && total > 0,
		TotalBytes: total,
		UsedBytes:  used,
		FreeBytes:  free,
		MinFreeGB:  minFreeGB,
		LowSpace:   low,
	}
}

// humanBytes formats a byte count the way the UI expects.
func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for v := n / unit; v >= unit; v /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(n)/float64(div), "KMGTPE"[exp])
}
