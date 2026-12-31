package terminal

import "testing"

// TestConptySupported pins the cutoff that decides between ConPTY and the pipe
// terminal. The two affected hosts report 14393 (Server 2016) and 9600
// (Server 2012 R2); both must take the pipe path, while every build from
// 17763 on must keep ConPTY.
func TestConptySupported(t *testing.T) {
	cases := []struct {
		build uint32
		want  bool
		name  string
	}{
		{name: "windows-7-sp1", build: 7601, want: false},
		{name: "server-2012-r2", build: 9600, want: false},
		{name: "windows-10-1607", build: 14393, want: false},
		{name: "server-2016", build: 14393, want: false},
		{name: "windows-10-1709", build: 16299, want: false},
		{name: "windows-10-1809", build: 17763, want: true},
		{name: "server-2019", build: 17763, want: true},
		{name: "windows-10-22h2", build: 19045, want: true},
		{name: "server-2022", build: 20348, want: true},
		{name: "windows-11-23h2", build: 22631, want: true},
	}

	for _, tc := range cases {
		if got := conptySupported(tc.build); got != tc.want {
			t.Errorf("conptySupported(%d) [%s] = %v, want %v", tc.build, tc.name, got, tc.want)
		}
	}
}

// TestConptyMinBuildMatchesDocumentedCutoff guards against a silent change of
// the threshold: 17763 is Windows 10 1809 / Server 2019, the first build with
// CreatePseudoConsole.
func TestConptyMinBuildMatchesDocumentedCutoff(t *testing.T) {
	if conptyMinBuild != 17763 {
		t.Fatalf("conptyMinBuild = %d, want 17763 (Windows 10 1809 / Server 2019)", conptyMinBuild)
	}
	if !conptySupported(conptyMinBuild) {
		t.Fatal("the cutoff build itself must be reported as supported")
	}
	if conptySupported(conptyMinBuild - 1) {
		t.Fatal("the build right below the cutoff must be reported as unsupported")
	}
}
