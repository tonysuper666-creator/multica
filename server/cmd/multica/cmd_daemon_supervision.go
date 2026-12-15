package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// A daemon start can come from a supervisor rather than a person: launchd runs
// the per-profile LaunchAgent and re-runs "daemon start --foreground"
// whenever that job is (re)loaded. When the profile's daemon is already up,
// the outcome the job wanted already holds, so the start is an idempotent
// success.
//
// Reporting that as a failure is not cosmetic. launchd records the exit
// status of the job, so every attempt leaves "launchctl list <label>"
// reporting exit=1, and every attempt appends one more line to the job's
// StandardError file. A profile whose daemon is healthy then looks
// permanently broken, and its error log grows without bound.
//
// launchd exports XPC_SERVICE_NAME — the job's label — into the environment
// of every process it starts. Only the Multica LaunchAgent labels for this
// exact profile identify a supervised invocation: macOS graphical terminals
// can export XPC_SERVICE_NAME=0, and unrelated application services have
// their own labels.
//
// Every exclusion below is a process that merely inherits the label from a
// parent that happens to be a launchd job:
//
//   - The Desktop app spawns the CLI as a child of its own process and
//     marks it with MULTICA_LAUNCHED_BY.
//   - The daemon's own update handoff re-runs this command as a successor
//     while its predecessor still holds the profile lock. The successor has
//     to wait for that lock and take over, so it must keep the old
//     behaviour; it announces itself with MULTICA_DAEMON_HANDOFF.
//   - A daemon-injected task environment (MULTICA_DAEMON_PORT) belongs to a
//     process the daemon started, not to a supervisor.
func supervisedDaemonStart(profile string) bool {
	if os.Getenv("MULTICA_LAUNCHED_BY") != "" {
		return false
	}
	if os.Getenv("MULTICA_DAEMON_HANDOFF") == "1" {
		return false
	}
	if os.Getenv("MULTICA_DAEMON_PORT") != "" || inAgentExecutionContext() {
		return false
	}
	label := os.Getenv("XPC_SERVICE_NAME")
	if label == launchAgentLabel(profile) {
		return true
	}
	// Older installations used com.multica.<profile> rather than the
	// current ai.multica.daemon.<profile> label.
	legacyLabel := "com.multica.daemon"
	if profile != "" {
		legacyLabel = "com.multica." + profile
	}
	return label == legacyLabel
}

// daemonAlreadyRunningForProfile reports whether a live daemon for this
// profile answers on its health port. "starting" counts: a daemon that is
// still coming up holds the profile lock and reaches "running" on its own.
func daemonAlreadyRunningForProfile(profile string) bool {
	port := resolveHealthPort(profile)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	health := checkDaemonHealthOnPort(ctx, port)
	cancel()
	if !daemonAlive(health) {
		return false
	}
	return daemonIdentityMismatch(health, profile, port) == nil
}

// daemonProfileOccupied reports whether another process holds this profile's
// lock — the single-instance guard that says a daemon for this profile is
// running or starting.
func daemonProfileOccupied(profile string) bool {
	dir := daemonDirForProfile(profile)
	if dir == "" {
		return false
	}
	path := filepath.Join(dir, "daemon.lock")
	if _, err := os.Stat(path); err != nil {
		return false
	}
	f, acquired, err := tryLockDaemonProfile(path)
	if err != nil {
		return false
	}
	if acquired {
		_ = f.Close()
		return false
	}
	return true
}

// daemonAlreadyRunningConflict reports the conflict a direct --foreground
// start must refuse: an older daemon holds no profile lock, so a start can
// still find this profile's daemon already up on its health port.
func daemonAlreadyRunningConflict(profile string) error {
	port := resolveHealthPort(profile)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	existing := checkDaemonHealthOnPort(ctx, port)
	cancel()
	if daemonAlive(existing) && daemonIdentityMismatch(existing, profile, port) == nil {
		return fmt.Errorf("daemon %s is already running or starting", describeProfile(profile))
	}
	return nil
}

// daemonAlreadyRunningMessage is the line a supervised start prints when the
// profile's daemon is already up.
func daemonAlreadyRunningMessage(profile string) string {
	return fmt.Sprintf("daemon %s is already running or starting; nothing to start", describeProfile(profile))
}

// startDaemonUnderLock acquires the profile lock for a foreground daemon.
//
// It returns (nil, nil) when a supervised start finds the profile's daemon
// already up: the job is done, so it must exit 0 rather than report a
// failure. Every other failure keeps its error, including for an
// interactive start, where "the daemon is already running" is genuinely
// something the caller has to hear about.
func startDaemonUnderLock(profile string, handoff bool) (*os.File, error) {
	if supervisedDaemonStart(profile) && daemonAlreadyRunningForProfile(profile) {
		fmt.Fprintln(os.Stdout, daemonAlreadyRunningMessage(profile))
		return nil, nil
	}
	lock, err := acquireDaemonProfileLock(profile, handoff)
	if err != nil {
		// The profile's daemon can come up between the check above and the
		// lock wait, which is when the lock reports the conflict.
		if supervisedDaemonStart(profile) && daemonProfileOccupied(profile) {
			fmt.Fprintln(os.Stdout, daemonAlreadyRunningMessage(profile))
			return nil, nil
		}
		return nil, err
	}
	return lock, nil
}
