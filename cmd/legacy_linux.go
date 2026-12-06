//go:build linux

package cmd

import (
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// The upstream agent appended a warning block to /etc/motd (and, in older
// versions, installed /etc/update-motd.d/99-komari-agent-warning). Removing the
// writer is not enough for hosts that already ran it: the text is still on
// disk and is printed by every login and by the panel terminal's MOTD prelude.
// This cleanup runs once per start and only removes the exact upstream block.
const (
	legacyMOTDPath          = "/etc/motd"
	legacyUpdateMOTDPath    = "/etc/update-motd.d/99-komari-agent-warning"
	legacyUpdateMOTDMarker  = "# Komari Agent managed MOTD warning"
	legacyMOTDStart         = "[Komari] Remote control is enabled on this device"
	legacyMOTDUninstallLine = "Uninstall Komari Agent: "
)

func cleanupLegacyArtifacts() {
	removeLegacyUpdateMOTD(legacyUpdateMOTDPath)
	removeLegacyMOTDBlock(legacyMOTDPath)
}

func removeLegacyUpdateMOTD(path string) {
	data, err := os.ReadFile(path)
	if err != nil {
		return
	}
	if !strings.HasPrefix(string(data), legacyUpdateMOTDMarker) {
		// Not ours: leave a third-party script alone.
		return
	}
	if err := os.Remove(path); err != nil {
		log.Printf("[cleanup] could not remove %s: %v", path, err)
		return
	}
	log.Printf("[cleanup] removed legacy MOTD hook %s", path)
}

func removeLegacyMOTDBlock(path string) {
	target := path
	info, err := os.Lstat(path)
	if err != nil {
		return
	}
	if info.Mode()&os.ModeSymlink != 0 {
		if target, err = filepath.EvalSymlinks(path); err != nil {
			return
		}
		if info, err = os.Stat(target); err != nil {
			return
		}
	}
	if !info.Mode().IsRegular() {
		return
	}

	raw, err := os.ReadFile(target)
	if err != nil {
		// Not readable (unprivileged install): nothing to do.
		return
	}
	content := string(raw)
	start := strings.Index(content, legacyMOTDStart)
	if start < 0 {
		return
	}
	// Refuse to touch a file with more than one block: a half-parsed MOTD is
	// worse than a stale warning.
	if strings.Contains(content[start+len(legacyMOTDStart):], legacyMOTDStart) {
		log.Printf("[cleanup] multiple legacy warnings in %s; leaving it untouched", path)
		return
	}
	relEnd := strings.Index(content[start:], legacyMOTDUninstallLine)
	if relEnd < 0 {
		log.Printf("[cleanup] incomplete legacy warning in %s; leaving it untouched", path)
		return
	}
	end := start + relEnd + len(legacyMOTDUninstallLine)
	if nl := strings.IndexByte(content[end:], '\n'); nl >= 0 {
		end += nl + 1
	}
	cleaned := content[:start] + strings.TrimPrefix(content[end:], "\n")
	if cleaned == content {
		return
	}

	mode := info.Mode().Perm()
	uid, gid := -1, -1
	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		uid, gid = int(stat.Uid), int(stat.Gid)
	}
	if err := writeFilePreserving(target, []byte(cleaned), mode, uid, gid); err != nil {
		log.Printf("[cleanup] could not rewrite %s: %v", path, err)
		return
	}
	log.Printf("[cleanup] removed legacy warning block from %s", path)
}

// writeFilePreserving atomically replaces a file while keeping its mode and
// owner, so /etc/motd keeps behaving like /etc/motd.
func writeFilePreserving(path string, data []byte, mode os.FileMode, uid, gid int) error {
	temp, err := os.CreateTemp(filepath.Dir(path), ".motd-cleanup-*")
	if err != nil {
		return err
	}
	tempPath := temp.Name()
	defer func() { _ = os.Remove(tempPath) }()

	if _, err := temp.Write(data); err != nil {
		_ = temp.Close()
		return err
	}
	if err := temp.Chmod(mode); err != nil {
		_ = temp.Close()
		return err
	}
	if uid >= 0 && gid >= 0 {
		if err := temp.Chown(uid, gid); err != nil && !os.IsPermission(err) {
			_ = temp.Close()
			return fmt.Errorf("chown: %w", err)
		}
	}
	if err := temp.Close(); err != nil {
		return err
	}
	return os.Rename(tempPath, path)
}
