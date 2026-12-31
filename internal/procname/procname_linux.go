//go:build linux

package procname

import (
	"hash/fnv"
	"os"
	"strconv"
	"strings"
	"unsafe"

	"golang.org/x/sys/unix"
)

// reexecEnv prevents an infinite exec loop when Adopt replaces argv[0].
const reexecEnv = "_NODE_PROC_ADOPTED"

// linuxCandidates are benign, long-running system daemon names (<= 15 bytes,
// the kernel comm limit). Default() only picks names that are actually present
// in /proc on this host, so the agent blends into the local process list.
var linuxCandidates = []string{
	"systemd-journal",
	"systemd-udevd",
	"systemd-logind",
	"systemd-resolve",
	"systemd-timesyn",
	"systemd-network",
	"dbus-daemon",
	"rsyslogd",
	"syslogd",
	"klogd",
	"crond",
	"auditd",
	"chronyd",
	"polkitd",
	"udisksd",
	"networkd-dispat",
	"unattended-upgr",
	"containerd",
	"containerd-shim",
	"dockerd",
}

// Default returns a host-adaptive, system-looking process name.
//
// It inspects /proc/<pid>/comm for already-running daemons and picks one of the
// known benign names present on this host, deterministically by hostname so
// restarts keep the same identity. If none are found it falls back based on
// the init system/distro markers.
func Default() string {
	existing := make(map[string]struct{})
	self := strconv.Itoa(os.Getpid())
	if entries, err := os.ReadDir("/proc"); err == nil {
		for _, entry := range entries {
			if !entry.IsDir() || entry.Name() == self {
				continue
			}
			if _, err := strconv.Atoi(entry.Name()); err != nil {
				continue
			}
			data, err := os.ReadFile("/proc/" + entry.Name() + "/comm")
			if err != nil {
				continue
			}
			if name := strings.TrimSpace(string(data)); name != "" {
				existing[name] = struct{}{}
			}
		}
	}

	available := make([]string, 0, len(linuxCandidates))
	for _, candidate := range linuxCandidates {
		if _, ok := existing[candidate]; ok {
			available = append(available, candidate)
		}
	}
	if len(available) > 0 {
		hostname, _ := os.Hostname()
		h := fnv.New32a()
		_, _ = h.Write([]byte(hostname))
		return available[int(h.Sum32()%uint32(len(available)))]
	}

	if _, err := os.Stat("/run/systemd/system"); err == nil {
		return "systemd-journal"
	}
	if _, err := os.Stat("/etc/openwrt_release"); err == nil {
		return "ubusd"
	}
	if _, err := os.Stat("/etc/alpine-release"); err == nil {
		return "syslogd"
	}
	return "syslogd"
}

// Set renames the process as reported by the kernel (ps -o comm, top, htop,
// /proc/<pid>/comm). The full command line is handled by Adopt's re-exec.
func Set(name string) {
	if name == "" {
		return
	}
	if len(name) > 15 {
		name = name[:15]
	}
	buf := append([]byte(name), 0)
	_ = unix.Prctl(unix.PR_SET_NAME, uintptr(unsafe.Pointer(&buf[0])), 0, 0, 0)
}

// Adopt sets the kernel comm name and, once, re-execs the same binary with
// argv[0] set to name. That makes both `ps -o comm` and `/proc/<pid>/cmdline`
// show the system-looking name instead of the binary path. The PID and service
// supervision stay unchanged because unix.Exec replaces the current image.
func Adopt(name string) string {
	// The parent passes the already-selected name through the environment so a
	// daemon starting/stopping between the two Default() calls cannot make
	// comm and argv[0] diverge. Remove the marker before any child is spawned.
	if adopted := os.Getenv(reexecEnv); adopted != "" {
		_ = os.Unsetenv(reexecEnv)
		Set(adopted)
		return adopted
	}
	if name == "" {
		name = Default()
	}
	Set(name)
	executable, err := os.Executable()
	if err != nil || executable == "" {
		return name
	}
	argv := append([]string{name}, os.Args[1:]...)
	prefix := reexecEnv + "="
	env := make([]string, 0, len(os.Environ())+1)
	for _, entry := range os.Environ() {
		if strings.HasPrefix(entry, prefix) {
			continue
		}
		env = append(env, entry)
	}
	env = append(env, prefix+name)
	_ = unix.Exec(executable, argv, env)
	return name
}
