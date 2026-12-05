// computer-control is local operator pause/resume control, not an MCP resume tool.
package main

import (
	"fmt"
	"os"
	"path/filepath"
	"webcode/internal/computer"
)

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: computer-control pause|resume|status")
		os.Exit(2)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	dir := filepath.Join(home, ".local", "share", "webcode", "computer")
	switch os.Args[1] {
	case "pause":
		err = computer.Pause(dir)
	case "resume":
		err = computer.Resume(dir)
	case "status":
		_, err = os.Stat(filepath.Join(dir, "PAUSED"))
		if os.IsNotExist(err) {
			fmt.Println("not paused")
			return
		}
		if err == nil {
			fmt.Println("paused")
			return
		}
	default:
		fmt.Fprintln(os.Stderr, "unknown local control")
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Println(os.Args[1] + " completed")
}
