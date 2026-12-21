package ddio

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

func mapSpan() ([]byte, error) {
	ptr, err := windows.VirtualAlloc(0, spanSize, windows.MEM_RESERVE|windows.MEM_COMMIT, windows.PAGE_READWRITE)
	if err != nil {
		return nil, err
	}
	return unsafe.Slice((*byte)(unsafe.Pointer(ptr)), spanSize), nil
}
func discardSpan(b []byte) error {
	_, err := windows.VirtualAlloc(uintptr(unsafe.Pointer(&b[0])), uintptr(len(b)), windows.MEM_RESET, windows.PAGE_READWRITE)
	return err
}
func unmapSpan(b []byte) error {
	return windows.VirtualFree(uintptr(unsafe.Pointer(&b[0])), 0, windows.MEM_RELEASE)
}
