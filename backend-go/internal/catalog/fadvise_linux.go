//go:build linux

package catalog

import (
	"os"

	"golang.org/x/sys/unix"
)

// fadviseSequential tells the kernel this is a one-pass sequential read:
// keeps 213GB of cold hashing from evicting useful page-cache pages on the NAS.
func fadviseSequential(f *os.File) {
	fd := int(f.Fd())
	_ = unix.Fadvise(fd, 0, 0, unix.FADV_SEQUENTIAL)
	_ = unix.Fadvise(fd, 0, 0, unix.FADV_NOREUSE)
}

// fadviseDontNeed releases cold hashed file pages from the Linux page cache.
func fadviseDontNeed(f *os.File) {
	_ = unix.Fadvise(int(f.Fd()), 0, 0, unix.FADV_DONTNEED)
}
