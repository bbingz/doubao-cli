//go:build windows

package sshserver

import (
	"golang.org/x/sys/windows"
)

// secureFile rewrites the DACL so only SYSTEM and the local Administrators
// group can read the file. Without this, the generated password lives in a
// directory that every local user can read, which would hand out an
// administrator shell to anyone with an unprivileged account.
func secureFile(path string) error {
	sd, err := windows.SecurityDescriptorFromString("D:P(A;;GA;;;SY)(A;;GA;;;BA)")
	if err != nil {
		return err
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return err
	}
	return windows.SetNamedSecurityInfo(
		path,
		windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
		nil, nil, dacl, nil,
	)
}
