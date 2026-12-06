//go:build !linux && !windows

package cmd

// cleanupLegacyArtifacts is a no-op where the upstream agent never wrote a
// boot-time notice.
func cleanupLegacyArtifacts() {}
