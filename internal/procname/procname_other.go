//go:build !linux && !windows

package procname

import "github.com/komari-monitor/komari-agent/internal/brand"

// Default keeps the fork name on platforms without a system-like runtime
// process rename facility.
func Default() string { return brand.Name }

// Adopt is a no-op on macOS and the BSDs; the flag is still accepted so a
// shared configuration file works everywhere.
func Adopt(name string) string {
	if name == "" {
		return Default()
	}
	return name
}

// Set is a no-op on platforms where the process name cannot be changed at
// runtime.
func Set(string) {}
