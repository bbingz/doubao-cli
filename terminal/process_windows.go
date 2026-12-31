//go:build windows

package terminal

import (
	"log"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

// The agent keeps every child process in one job object with
// JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE: Windows terminates the whole tree when
// the agent process dies, including the cases where no Go code gets to run
// (Task Manager kill, service crash, forced reboot of the wrapper). taskkill /T
// only covers the orderly path.
var (
	agentJobOnce   sync.Once
	agentJobHandle windows.Handle
)

// agentJob lazily creates and returns the agent-wide job object. A zero handle
// means the job could not be created; children then rely on killTree only.
func agentJob() windows.Handle {
	agentJobOnce.Do(func() {
		job, err := windows.CreateJobObject(nil, nil)
		if err != nil {
			log.Printf("terminal: create job object: %v", err)
			return
		}
		info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{
			BasicLimitInformation: windows.JOBOBJECT_BASIC_LIMIT_INFORMATION{
				LimitFlags: windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE,
			},
		}
		if _, err := windows.SetInformationJobObject(
			job,
			windows.JobObjectExtendedLimitInformation,
			uintptr(unsafe.Pointer(&info)),
			uint32(unsafe.Sizeof(info)),
		); err != nil {
			log.Printf("terminal: configure job object: %v", err)
			_ = windows.CloseHandle(job)
			return
		}
		agentJobHandle = job
	})
	return agentJobHandle
}

// configureChildProcess creates the job object before the child is started.
//
// Nothing is set on the command itself: Windows has no pre-start hook for job
// assignment, and CREATE_SUSPENDED would require the primary thread handle to
// resume the process. The join therefore happens in attachChildProcess right
// after Start. The window is harmless: a fresh shell has not received any input
// yet, so it cannot have spawned descendants that would escape the job.
func configureChildProcess(*exec.Cmd) {
	agentJob()
}

// attachChildProcess puts an already started child into the agent job.
func attachChildProcess(cmd *exec.Cmd) {
	job := agentJob()
	if job == 0 || cmd == nil || cmd.Process == nil {
		return
	}
	handle, err := windows.OpenProcess(
		windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE,
		false,
		uint32(cmd.Process.Pid),
	)
	if err != nil {
		log.Printf("terminal: open child pid %d for job assignment: %v", cmd.Process.Pid, err)
		return
	}
	defer func() { _ = windows.CloseHandle(handle) }()
	if err := windows.AssignProcessToJobObject(job, handle); err != nil {
		log.Printf("terminal: assign child pid %d to job: %v", cmd.Process.Pid, err)
	}
}

// killTree stops the wrapper and every descendant. `cmd.exe /c` and
// `powershell -File` both spawn the real command as a child, so killing only
// the wrapper would leave the command running.
func killTree(p *os.Process) error {
	if p == nil {
		return os.ErrProcessDone
	}
	_ = exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(p.Pid)).Run()
	return p.Kill()
}

func signalProcessGroup(p *os.Process, _ string) error { return killTree(p) }

func killProcessGroup(p *os.Process) error { return killTree(p) }
