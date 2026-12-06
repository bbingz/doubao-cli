//go:build !linux

package procname

// Set is a no-op on platforms where the process name cannot be changed at
// runtime:
//   - Windows derives the process name from the image file name, so the
//     installer ships the binary as doubao-cli.exe (see install.ps1).
//   - macOS and the BSDs expose argv[0] and have no portable rename syscall.
//
// The flag is still accepted and validated on those platforms so a shared
// configuration file works everywhere.
func Set(string) {}
