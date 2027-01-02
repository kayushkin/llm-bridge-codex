//go:build !linux

package main

import "os/exec"

// endWithThisProcess does nothing here: only Linux ends a process with its
// parent. On other systems the app-server ends with a wrapper that shuts down
// (Bridge.Shutdown), and outlives one that is killed.
func endWithThisProcess(*exec.Cmd) {}
