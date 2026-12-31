package terminal

// conptyMinBuild is the first Windows build that ships ConPTY
// (Windows 10 1809 / Windows Server 2019, build 17763). Older builds have no
// CreatePseudoConsole at all: Windows Server 2016 is 14393, Server 2012 R2 is
// 9600, and both fail at conpty.Start.
const conptyMinBuild = 17763

// conptySupported reports whether a machine with the given Windows build
// number can host a ConPTY session. It is a pure function so the decision is
// testable on every platform, not just on Windows.
func conptySupported(build uint32) bool {
	return build >= conptyMinBuild
}
