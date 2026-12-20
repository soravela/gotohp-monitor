//go:build linux

package transfer

import (
	"os"

	"golang.org/x/sys/unix"
)

// fadviseSequential hints one-pass sequential access to avoid read-ahead thrashing.
func fadviseSequential(f *os.File) {
	fd := int(f.Fd())
	_ = unix.Fadvise(fd, 0, 0, unix.FADV_SEQUENTIAL)
	_ = unix.Fadvise(fd, 0, 0, unix.FADV_NOREUSE)
}

// fadviseDontNeed asks Linux to drop page-cache pages for cold media files
// once hashing or downloading finishes.
func fadviseDontNeed(f *os.File) {
	_ = unix.Fadvise(int(f.Fd()), 0, 0, unix.FADV_DONTNEED)
}
