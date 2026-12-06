// Package brand holds the user-visible identity of this fork.
//
// Only presentation strings live here: binaries, services, log banners and the
// default process name. Import paths keep the upstream module name so the fork
// can still merge upstream commits without touching every file.
package brand

const (
	// Name is the short identifier used for binaries, services, process names
	// and the CLI root command.
	Name = "doubao-cli"
	// DisplayName is the human readable service/log description.
	DisplayName = "Doubao CLI"
	// UserAgent is sent on outbound HTTP requests to the panel and to GitHub.
	UserAgent = Name
	// ConfigDir is the directory (relative to the install root) that holds the
	// host key, the generated access password and the auto-update state.
	ConfigDir = "doubao-cli"
	// TempPrefix marks transient files created by the agent (upload parts,
	// remote-task scripts, the container marker). It is deliberately neutral:
	// the task script name shows up in the process command line while a remote
	// command runs.
	TempPrefix = ".node-"
)
