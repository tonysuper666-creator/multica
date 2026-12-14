package main

import (
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A launchd job announces itself through XPC_SERVICE_NAME; the Desktop app
// marks its own spawns with MULTICA_LAUNCHED_BY. Only a launchd job may turn
// "the daemon is already running" into a success.
func TestSupervisedDaemonStartNeedsLaunchdJobEnvironment(t *testing.T) {
	t.Setenv("MULTICA_LAUNCHED_BY", "")
	t.Setenv("XPC_SERVICE_NAME", "com.multica.release-gate")
	if !supervisedDaemonStart() {
		t.Fatal("a launchd job must be recognised as a supervised start")
	}

	t.Setenv("XPC_SERVICE_NAME", "")
	if supervisedDaemonStart() {
		t.Fatal("a start without XPC_SERVICE_NAME is not supervised")
	}

	t.Setenv("MULTICA_LAUNCHED_BY", "desktop")
	t.Setenv("XPC_SERVICE_NAME", "com.multica.release-gate")
	if supervisedDaemonStart() {
		t.Fatal("a Desktop-app start keeps the interactive semantics")
	}
}

// The regression this guards: a launchd job re-running
// "daemon start --foreground --profile <p>" while that profile's daemon is
// already up must exit 0. Reporting a failure made launchd record exit=1 and
// append one more error line to the job's stderr on every attempt.
func TestSupervisedStartWithRunningDaemonExitsZero(t *testing.T) {
	const profile = "supervised-running"
	mkProfiles(t, profile)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, `{"status":"running","profile":%q,"pid":4242}`, profile)
	}))
	defer server.Close()
	if err := publishDaemonPort(profile, daemonPortRecord{
		Port: server.Listener.Addr().(*net.TCPAddr).Port,
		PID:  4242,
	}); err != nil {
		t.Fatal(err)
	}

	t.Setenv("MULTICA_LAUNCHED_BY", "")
	t.Setenv("XPC_SERVICE_NAME", "com.multica.release-gate")

	lock, err := startDaemonUnderLock(profile, false)
	if err != nil {
		t.Fatalf("supervised start against a running daemon = %v, want success", err)
	}
	if lock != nil {
		lock.Close()
		t.Fatal("a supervised start must not take the profile lock")
	}
}

// The same conflict without a supervisor stays an error: the caller asked to
// start a daemon and this invocation did not start one.
func TestInteractiveStartWithRunningDaemonStillFails(t *testing.T) {
	const profile = "interactive-running"
	mkProfiles(t, profile)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, `{"status":"running","profile":%q,"pid":4242}`, profile)
	}))
	defer server.Close()
	if err := publishDaemonPort(profile, daemonPortRecord{
		Port: server.Listener.Addr().(*net.TCPAddr).Port,
		PID:  4242,
	}); err != nil {
		t.Fatal(err)
	}

	t.Setenv("MULTICA_LAUNCHED_BY", "")
	t.Setenv("XPC_SERVICE_NAME", "")

	lock, err := startDaemonUnderLock(profile, false)
	if err != nil {
		t.Fatalf("interactive start = %v, want the lock to be taken", err)
	}
	if lock == nil {
		t.Fatal("an interactive start must take the profile lock")
	}
	lock.Close()

	// The lock does not stop the conflict: an interactive start still has to
	// refuse to run a second daemon for a profile that already has one.
	if err := daemonAlreadyRunningConflict(profile); err == nil {
		t.Fatal("an interactive start must still report the conflict")
	}
}

// The path that produced the reported failure: the profile lock is held by a
// daemon that is not answering on its health port yet, so the lock wait ends
// in the "already running or starting" conflict.
func TestSupervisedStartWithHeldProfileLockExitsZero(t *testing.T) {
	const profile = "supervised-locked"
	mkProfiles(t, profile)

	held, err := acquireDaemonProfileLock(profile, false)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()

	t.Setenv("MULTICA_LAUNCHED_BY", "")
	t.Setenv("XPC_SERVICE_NAME", "com.multica.release-gate")

	lock, err := startDaemonUnderLock(profile, false)
	if err != nil {
		t.Fatalf("supervised start against a locked profile = %v, want success", err)
	}
	if lock != nil {
		lock.Close()
		t.Fatal("a supervised start must not take the profile lock")
	}
}

// A profile with no daemon at all must still start one, supervised or not.
func TestSupervisedStartWithIdleProfileAcquiresLock(t *testing.T) {
	const profile = "supervised-idle"
	mkProfiles(t, profile)

	t.Setenv("MULTICA_LAUNCHED_BY", "")
	t.Setenv("XPC_SERVICE_NAME", "com.multica.release-gate")

	lock, err := startDaemonUnderLock(profile, false)
	if err != nil {
		t.Fatalf("supervised start on an idle profile = %v, want the lock", err)
	}
	if lock == nil {
		t.Fatal("an idle profile must be started, not reported as already running")
	}
	lock.Close()
}

// The conflict message names the profile so an operator reading the job's
// stdout can tell which daemon was already up.
func TestSupervisedStartMessageNamesTheProfile(t *testing.T) {
	msg := daemonAlreadyRunningMessage("release-gate")
	if !strings.Contains(msg, "release-gate") {
		t.Fatalf("message = %q, want the profile name", msg)
	}
	if !strings.Contains(msg, "already running or starting") {
		t.Fatalf("message = %q, want the already-running wording", msg)
	}
}
