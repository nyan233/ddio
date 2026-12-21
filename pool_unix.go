//go:build unix

package ddio

import "golang.org/x/sys/unix"

func mapSpan() ([]byte, error) {
	return unix.Mmap(-1, 0, spanSize, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANON)
}

func discardSpan(b []byte) error {
	if len(b)%unix.Getpagesize() != 0 {
		return unix.EINVAL
	}
	return unix.Madvise(b, unix.MADV_DONTNEED)
}
func unmapSpan(b []byte) error { return unix.Munmap(b) }
