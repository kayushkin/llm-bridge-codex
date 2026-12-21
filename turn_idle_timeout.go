package main

import (
	"context"
	"fmt"
	"log"
	"math"
	"os"
	"strconv"
	"sync"
	"time"
)

// defaultTurnIdleTimeout is how long a turn may go with nothing at all from
// the codex app-server (no notification, no request) before startTurn treats
// it as wedged. It replaces a fixed 30-minute wall-clock cap that ended long,
// busy turns. The longest quiet stretch inside a codex turn measured in
// log-store over the week to 2026-11-18 was 7.1 minutes (the model thinking
// between commands, or a command that prints nothing), so 20 minutes leaves
// room for a slow model call or a silent build while still bounding a hang.
const defaultTurnIdleTimeout = 20 * time.Minute

// turnIdleTimeoutEnvironmentVariable overrides defaultTurnIdleTimeout, in
// seconds. 0 turns the watchdog off.
const turnIdleTimeoutEnvironmentVariable = "CODEX_TURN_IDLE_TIMEOUT_SEC"

// turnIdleTimeoutFromEnvironment reads CODEX_TURN_IDLE_TIMEOUT_SEC. Unset means
// the default and 0 turns the watchdog off. A negative or unparseable value is
// an error rather than a silent fallback, so a typo cannot quietly change how
// turns end.
func turnIdleTimeoutFromEnvironment() (time.Duration, error) {
	raw := os.Getenv(turnIdleTimeoutEnvironmentVariable)
	if raw == "" {
		return defaultTurnIdleTimeout, nil
	}
	seconds, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("invalid %s %q: %w", turnIdleTimeoutEnvironmentVariable, raw, err)
	}
	if seconds < 0 {
		return 0, fmt.Errorf("invalid %s %q: must be 0 (off) or a positive number of seconds", turnIdleTimeoutEnvironmentVariable, raw)
	}
	return time.Duration(seconds) * time.Second, nil
}

// appServerActivityClock records when the codex app-server last sent anything,
// and how many of its requests (approvals, user-input prompts) this process is
// still answering. A pending request can wait hours for a person to approve a
// command, so while one is open the turn counts as busy, not quiet.
type appServerActivityClock struct {
	mutex               sync.Mutex
	now                 func() time.Time
	lastActivityAt      time.Time
	pendingRequestCount int
	sleepDeadlines      map[string]time.Time
}

func newAppServerActivityClock(now func() time.Time) *appServerActivityClock {
	return &appServerActivityClock{now: now, lastActivityAt: now()}
}

// beginTurn clears unfinished sleeps from a previous turn before sending
// turn/start. Notifications can arrive before the response.
func (clock *appServerActivityClock) beginTurn() {
	clock.mutex.Lock()
	defer clock.mutex.Unlock()
	clear(clock.sleepDeadlines)
	clock.lastActivityAt = clock.now()
}

// A clock.sleep item can be silent for longer than the idle limit. Give it
// only the requested time, even if the completion notification never arrives.
func (clock *appServerActivityClock) beginSleep(item CodexItem) {
	if item.ID == "" || item.DurationMS == nil || *item.DurationMS <= 0 || *item.DurationMS > math.MaxInt64/int64(time.Millisecond) {
		log.Printf("[turn] invalid sleep ID or duration for %q", item.ID)
		return
	}
	clock.mutex.Lock()
	defer clock.mutex.Unlock()
	if clock.sleepDeadlines == nil {
		clock.sleepDeadlines = make(map[string]time.Time)
	}
	if _, exists := clock.sleepDeadlines[item.ID]; !exists {
		clock.sleepDeadlines[item.ID] = clock.now().Add(time.Duration(*item.DurationMS) * time.Millisecond)
	}
}

func (clock *appServerActivityClock) endSleep(itemID string) {
	clock.mutex.Lock()
	defer clock.mutex.Unlock()
	delete(clock.sleepDeadlines, itemID)
	clock.lastActivityAt = clock.now()
}

// recordActivity marks that the app-server sent something just now.
func (clock *appServerActivityClock) recordActivity() {
	clock.mutex.Lock()
	defer clock.mutex.Unlock()
	clock.lastActivityAt = clock.now()
}

// beginRequest marks a request from the app-server that this process is
// answering; the turn counts as busy until the matching endRequest.
func (clock *appServerActivityClock) beginRequest() {
	clock.mutex.Lock()
	defer clock.mutex.Unlock()
	clock.pendingRequestCount++
	clock.lastActivityAt = clock.now()
}

// endRequest marks that this process answered a request; the quiet time
// starts counting from the answer.
func (clock *appServerActivityClock) endRequest() {
	clock.mutex.Lock()
	defer clock.mutex.Unlock()
	if clock.pendingRequestCount == 0 {
		log.Printf("[turn] endRequest with no request pending")
	} else {
		clock.pendingRequestCount--
	}
	clock.lastActivityAt = clock.now()
}

// quietDuration excludes scheduled sleep from silence and reports whether
// the bridge still owes the app-server a response.
func (clock *appServerActivityClock) quietDuration() (quiet time.Duration, requestPending bool) {
	clock.mutex.Lock()
	defer clock.mutex.Unlock()
	lastBusy := clock.lastActivityAt
	for _, deadline := range clock.sleepDeadlines {
		if deadline.After(lastBusy) {
			lastBusy = deadline
		}
	}
	// Recheck at least once per idle interval in case a sleep ends early.
	return max(0, clock.now().Sub(lastBusy)), clock.pendingRequestCount > 0
}

// turnIdleTimeoutError says a turn ended because the app-server went quiet.
type turnIdleTimeoutError struct {
	quiet       time.Duration
	idleTimeout time.Duration
}

func (err *turnIdleTimeoutError) Error() string {
	return fmt.Sprintf("turn idle timeout: codex sent nothing for %s (limit %s, set by %s)",
		err.quiet.Round(time.Second), err.idleTimeout, turnIdleTimeoutEnvironmentVariable)
}

// waitForTurnEnd waits for completion, cancellation or an idle timeout.
// Zero disables the watchdog.
func waitForTurnEnd(ctx context.Context, turnDone <-chan struct{}, clock *appServerActivityClock, idleTimeout time.Duration) error {
	if idleTimeout <= 0 {
		select {
		case <-turnDone:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	timer := time.NewTimer(idleTimeout)
	defer timer.Stop()
	for {
		select {
		case <-turnDone:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			quiet, requestPending := clock.quietDuration()
			switch {
			case requestPending:
				timer.Reset(idleTimeout)
			case quiet >= idleTimeout:
				return &turnIdleTimeoutError{quiet: quiet, idleTimeout: idleTimeout}
			default:
				timer.Reset(idleTimeout - quiet)
			}
		}
	}
}
