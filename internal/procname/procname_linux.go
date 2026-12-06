//go:build linux

package procname

import (
	"unsafe"

	"golang.org/x/sys/unix"
)

// Set renames the process as reported by the kernel (ps -o comm, top, htop,
// /proc/<pid>/comm). The full command line in /proc/<pid>/cmdline still shows
// the executable path, which is why the installer also renames the binary.
func Set(name string) {
	if name == "" {
		return
	}
	buf := append([]byte(name), 0)
	_ = unix.Prctl(unix.PR_SET_NAME, uintptr(unsafe.Pointer(&buf[0])), 0, 0, 0)
}
