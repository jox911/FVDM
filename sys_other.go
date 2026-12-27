//go:build !windows

package main

import (
	"fmt"
	"log"
	"os/exec"
	"syscall"
)

// Non-Windows build, used only for development and testing.
func hide(c *exec.Cmd) { c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} }
func killTree(c *exec.Cmd) {
	if c.Process != nil {
		syscall.Kill(-c.Process.Pid, syscall.SIGKILL)
	}
}
func openFolder(dir, file string) {}
func chooseDir() string           { return "" }
func fatal(m string)              { log.Fatal(m) }
func runWindow(url, data string, a *App) {
	fmt.Println(url)
	select {}
}
