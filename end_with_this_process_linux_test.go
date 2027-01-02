package main

import (
	"os"
	"os/exec"
	"testing"
	"time"
)

// A runner machine ends a session by killing the wrapper alone.
func TestTheAppServerEndsWithAKilledWrapper(t *testing.T) {
	folder := useFakeCodex(t, 0, "")
	wrapper := exec.Command(os.Args[0])
	wrapper.Env = append(os.Environ(), holdAppServerVariable+"=1")
	wrapper.Stderr = os.Stderr
	if err := wrapper.Start(); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Second); len(fakeCodexRequests(t, folder, "initialized")) == 0; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			_ = wrapper.Process.Kill()
			t.Fatal("the app-server never started")
		}
	}
	pids, _ := fakeCodexStarts(t, folder)
	if processHasEnded(pids[0]) {
		t.Fatal("the app-server ended before its wrapper did")
	}
	if err := wrapper.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = wrapper.Wait()
	waitForProcessToEnd(t, pids[0])
}
