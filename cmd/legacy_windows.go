//go:build windows

package cmd

import (
	"log"
	"os"
	"path/filepath"
)

// The upstream toast helper created a temporary Start Menu shortcut (needed for
// the AppUserModelID) and deleted it 15 seconds later. If the helper was killed
// in between - reboot, logoff, service restart - the shortcut stays behind and
// shows "Komari" in the Start Menu for that user. Sweep every profile once.
const legacyShortcutName = "Komari Warning (Auto Delete Later).lnk"

func cleanupLegacyArtifacts() {
	patterns := []string{
		filepath.Join(os.Getenv("ProgramData"), `Microsoft\Windows\Start Menu\Programs`, legacyShortcutName),
		`C:\Users\*\AppData\Roaming\Microsoft\Windows\Start Menu\Programs\` + legacyShortcutName,
	}
	for _, pattern := range patterns {
		matches, err := filepath.Glob(pattern)
		if err != nil {
			continue
		}
		for _, match := range matches {
			if err := os.Remove(match); err != nil {
				log.Printf("[cleanup] could not remove %s: %v", match, err)
				continue
			}
			log.Printf("[cleanup] removed legacy start menu shortcut %s", match)
		}
	}
}
