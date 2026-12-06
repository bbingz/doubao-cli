//go:build !windows

package sshserver

import "os"

// secureFile keeps the host key and the generated password readable by the
// agent account only.
func secureFile(path string) error {
	return os.Chmod(path, 0o600)
}
