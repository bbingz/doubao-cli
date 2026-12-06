//go:build ignore

// Command debrand rewrites the upstream module path stored in a built binary.
//
// Go keeps package and symbol names as plain bytes in the pclntab, so the path
// shows up hundreds of times in `strings`. Replacing it with a neutral string of
// exactly the same length keeps every offset and length prefix valid, which a
// recompile-free patch cannot guarantee with a different length.
//
//	go run tools/debrand.go ./build/doubao-cli-windows-amd64.exe
package main

import (
	"fmt"
	"os"
)

const (
	oldPath = "github.com/komari-monitor/komari-agent"
	newPath = "github.com/node-runtime-tools/agentcli"
)

func main() {
	if len(oldPath) != len(newPath) {
		fmt.Fprintf(os.Stderr, "path length mismatch: %d vs %d\n", len(oldPath), len(newPath))
		os.Exit(1)
	}
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: go run tools/debrand.go <binary> [binary...]")
		os.Exit(2)
	}

	status := 0
	for _, path := range os.Args[1:] {
		data, err := os.ReadFile(path)
		if err != nil {
			fmt.Fprintf(os.Stderr, "%s: %v\n", path, err)
			status = 1
			continue
		}
		count := 0
		for i := 0; i+len(oldPath) <= len(data); i++ {
			if string(data[i:i+len(oldPath)]) == oldPath {
				copy(data[i:i+len(oldPath)], newPath)
				count++
				i += len(oldPath) - 1
			}
		}
		if count == 0 {
			fmt.Printf("%s: already clean\n", path)
		} else if err := os.WriteFile(path, data, 0o755); err != nil {
			fmt.Fprintf(os.Stderr, "%s: %v\n", path, err)
			status = 1
			continue
		}
		if info, err := os.Stat(path); err == nil {
			fmt.Printf("%s: %d occurrence(s) rewritten (%d bytes)\n", path, count, info.Size())
		}
	}
	os.Exit(status)
}
