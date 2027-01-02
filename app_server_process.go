package main

import (
	"log"
	"os"
	"os/exec"
	"runtime"
	"time"
)

// appServerStopGrace is how long an interrupted app-server has to end before
// it is killed. Codex ends at once when it is idle, and waits for a running
// turn when it is not.
const appServerStopGrace = 5 * time.Second

// appServerProcess is one codex app-server this wrapper started.
type appServerProcess struct {
	process *os.Process
	// exited closes when the process has ended and been reaped.
	exited chan struct{}
	// exitDescription says how it ended ("exit status 1", "signal: killed").
	// Read it only after exited closes.
	exitDescription string
}

// startAppServerProcess starts command as a process that does not outlive this
// wrapper: see endWithThisProcess.
func startAppServerProcess(command *exec.Cmd) (*appServerProcess, error) {
	endWithThisProcess(command)
	server := &appServerProcess{exited: make(chan struct{})}
	started := make(chan error)
	go func() {
		// Linux counts the thread that started a process as its parent, and
		// ends the process with that thread. So one goroutine starts it, holds
		// its thread and waits; the thread goes only after the process has.
		runtime.LockOSThread()
		if err := command.Start(); err != nil {
			started <- err
			return
		}
		server.process = command.Process
		started <- nil
		if err := command.Wait(); command.ProcessState != nil {
			server.exitDescription = command.ProcessState.String()
		} else {
			server.exitDescription = err.Error()
		}
		close(server.exited)
	}()
	if err := <-started; err != nil {
		return nil, err
	}
	return server, nil
}

// hasExited reports whether the process has ended.
func (s *appServerProcess) hasExited() bool {
	select {
	case <-s.exited:
		return true
	default:
		return false
	}
}

// stop interrupts the process, and kills it when it has not ended within grace.
func (s *appServerProcess) stop(grace time.Duration) {
	_ = s.process.Signal(os.Interrupt)
	if s.exitsWithin(grace) {
		return
	}
	_ = s.process.Kill()
	// A process waiting on a slow disk ends only when the disk answers.
	if !s.exitsWithin(grace) {
		log.Printf("[appserver] ERROR: pid %d was killed and has not ended after %s", s.process.Pid, grace)
	}
}

func (s *appServerProcess) exitsWithin(limit time.Duration) bool {
	select {
	case <-s.exited:
		return true
	case <-time.After(limit):
		return false
	}
}
