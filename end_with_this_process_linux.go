package main

import (
	"os/exec"
	"syscall"
)

// endWithThisProcess has the kernel kill command when this wrapper ends,
// however it ends. A runner machine ends a session by killing the wrapper
// alone, with a signal no process can catch, so the wrapper gets no chance to
// stop its app-server. Until 2027-01-01 that left the app-server running, with
// the conversation open.
//
// npm's codex launcher replaces itself with the codex binary (execve), which
// keeps this setting, so the process killed is codex itself.
func endWithThisProcess(command *exec.Cmd) {
	if command.SysProcAttr == nil {
		command.SysProcAttr = &syscall.SysProcAttr{}
	}
	command.SysProcAttr.Pdeathsig = syscall.SIGKILL
}
