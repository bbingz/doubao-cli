// Package securefile restricts secrets (agent token, enrollment key, SSH
// credentials) to the account that runs the agent.
//
// It exists because the installers and the agent both write files whose
// contents are enough to impersonate this node or log in to it, and the
// default ACL of Program Files / /etc is readable by every local user.
package securefile

// Secure rewrites the file so only the owning service account (and, on
// Windows, SYSTEM + Administrators) can read it.
func Secure(path string) error {
	return secure(path)
}
