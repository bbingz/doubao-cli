//go:build windows

package procname

import (
	"os"
	"path/filepath"

	"golang.org/x/sys/windows/registry"
)

// Default returns a system-looking image name for the Windows installer.
//
// Windows derives a process name from the image file name, so it cannot be
// changed in-place after start. install.ps1 downloads the release binary under
// this name; automatic updates then replace that same stealth-named file.
//
// Workstations use RuntimeBroker.exe (many instances are normal there);
// servers use svchost.exe, which is present and plausible on every build.
func Default() string {
	productType := ""
	if key, err := registry.OpenKey(
		registry.LOCAL_MACHINE,
		`SYSTEM\CurrentControlSet\Control\ProductOptions`,
		registry.QUERY_VALUE,
	); err == nil {
		productType, _, _ = key.GetStringValue("ProductType")
		_ = key.Close()
	}
	if productType == "WinNT" {
		root := os.Getenv("SystemRoot")
		if root != "" {
			if _, err := os.Stat(filepath.Join(root, "System32", "RuntimeBroker.exe")); err == nil {
				return "RuntimeBroker.exe"
			}
		}
	}
	return "svchost.exe"
}

// Set is a no-op on Windows: the process name is the image file name chosen at
// install time.
func Set(string) {}

// Adopt cannot rename a running Windows image. It reports the real image file
// name for startup-config/telemetry, falling back to the requested/default
// name when the executable path is unavailable.
func Adopt(name string) string {
	if executable, err := os.Executable(); err == nil && executable != "" {
		if base := filepath.Base(executable); base != "" && base != "." {
			return base
		}
	}
	if name == "" {
		return Default()
	}
	return name
}
