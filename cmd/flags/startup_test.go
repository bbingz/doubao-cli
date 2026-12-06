package flags_pkg

import "testing"

// TestStartupConfigDropsSecrets: the startup config is sent to the panel and
// returned by admin:getAgentStartupConfig, so credentials must never be part of
// it.
func TestStartupConfigDropsSecrets(t *testing.T) {
	GlobalConfig.SSHPassword = "correct-horse"
	GlobalConfig.SSHRelayPassword = "relay-secret"
	GlobalConfig.SSHListen = "127.0.0.1:2222"
	GlobalConfig.SSHAuthorizedKeys = "/etc/doubao-cli/authorized_keys"
	t.Cleanup(func() {
		GlobalConfig.SSHPassword = ""
		GlobalConfig.SSHRelayPassword = ""
		GlobalConfig.SSHListen = ""
		GlobalConfig.SSHAuthorizedKeys = ""
	})

	if err := CaptureStartupConfig(nil); err != nil {
		t.Fatalf("capture: %v", err)
	}
	values := StartupConfig()

	for _, key := range []string{"ssh_password", "ssh_relay_password"} {
		if _, ok := values[key]; ok {
			t.Fatalf("secret %q leaked into the startup config", key)
		}
	}
	if values["ssh_listen"] != "127.0.0.1:2222" {
		t.Fatalf("ssh_listen missing from startup config: %#v", values["ssh_listen"])
	}
	if values["ssh_authorized_keys"] != "/etc/doubao-cli/authorized_keys" {
		t.Fatalf("ssh_authorized_keys missing from startup config")
	}
}
