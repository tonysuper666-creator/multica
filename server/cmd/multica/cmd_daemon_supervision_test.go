package main

import (
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

// clearSupervisionEnv puts the test process into a neutral environment: no
// supervisor, no daemon task, no Desktop app. The suite runs inside agent
// tasks that carry some of these markers themselves, so every case has to
// state the environment it means.
func clearSupervisionEnv(t *testing.T) {
	t.Helper()
	for _, key := range []string{
		"XPC_SERVICE_NAME",
		"MULTICA_LAUNCHED_BY",
		"MULTICA_DAEMON_HANDOFF",
		"MULTICA_DAEMON_PORT",
		"MULTICA_AGENT_ID",
		"MULTICA_TASK_ID",
	} {
		t.Setenv(key, "")
	}
}

// A launchd job announces itself through XPC_SERVICE_NAME; the Desktop app
// marks its own spawns with MULTICA_LAUNCHED_BY. Only the matching Multica
// LaunchAgent label may turn "the daemon is already running" into a success.
func TestSupervisedDaemonStartNeedsLaunchdJobEnvironment(t *testing.T) {
	const profile = "release-gate"
	for _, tc := range []struct {
		name  string
		label string
		want  bool
	}{
		{name: "legacy matching label", label: "com.multica.release-gate", want: true},
		{name: "current matching label", label: "ai.multica.daemon.release-gate", want: true},
		{name: "empty", label: ""},
		{name: "terminal inherited zero", label: "0"},
		{name: "unrelated application", label: "com.apple.Terminal"},
		{name: "other legacy profile", label: "com.multica.other"},
		{name: "other current profile", label: "ai.multica.daemon.other"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearSupervisionEnv(t)
			t.Setenv("XPC_SERVICE_NAME", tc.label)
			if got := supervisedDaemonStart(profile); got != tc.want {
				t.Fatalf("supervisedDaemonStart(%q) with label %q = %v, want %v", profile, tc.label, got, tc.want)
			}
		})
	}

	for _, label := range []string{"com.multica.daemon", "ai.multica.daemon"} {
		t.Run("default profile "+label, func(t *testing.T) {
			clearSupervisionEnv(t)
			t.Setenv("XPC_SERVICE_NAME", label)
			if !supervisedDaemonStart("") {
				t.Fatalf("default profile with label %q must be supervised", label)
			}
		})
	}

	t.Run("desktop app", func(t *testing.T) {
		clearSupervisionEnv(t)
		t.Setenv("MULTICA_LAUNCHED_BY", "desktop")
		t.Setenv("XPC_SERVICE_NAME", "com.multica.release-gate")
		if supervisedDaemonStart(profile) {
			t.Fatal("a Desktop-app start keeps the interactive semantics")
		}
	})
}

// The daemon's own update handoff re-runs the foreground start while its
// predecessor still holds the profile lock. The successor has to wait for
// that lock and take over, so it keeps the error behaviour even though it
// inherits the launchd job label from the daemon it replaces.
func TestSupervisedDaemonStartIgnoresDaemonHandoffSuccessor(t *testing.T) {
	clearSupervisionEnv(t)
	t.Setenv("XPC_SERVICE_NAME", "com.multica.daemon")
	t.Setenv("MULTICA_DAEMON_HANDOFF", "1")
	if supervisedDaemonStart("") {
		t.Fatal("the daemon's update handoff is not a supervised start")
	}
}

// A daemon-injected task environment belongs to a process the daemon
// started, not to a supervisor.
func TestSupervisedDaemonStartIgnoresDaemonTaskEnvironment(t *testing.T) {
	clearSupervisionEnv(t)
	t.Setenv("XPC_SERVICE_NAME", "com.multica.daemon")
	t.Setenv("MULTICA_DAEMON_PORT", "19681")
	if supervisedDaemonStart("") {
		t.Fatal("a daemon-injected task environment is not a supervised start")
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

	clearSupervisionEnv(t)
	t.Setenv("XPC_SERVICE_NAME", "ai.multica.daemon."+profile)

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

	clearSupervisionEnv(t)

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

	clearSupervisionEnv(t)
	t.Setenv("XPC_SERVICE_NAME", "com.multica."+profile)

	var lock *os.File
	out, err := captureStdout(t, func() error {
		var startErr error
		lock, startErr = startDaemonUnderLock(profile, false)
		return startErr
	})
	if err != nil {
		t.Fatalf("supervised start against a locked profile = %v, want success", err)
	}
	if lock != nil {
		lock.Close()
		t.Fatal("a supervised start must not take the profile lock")
	}
	if !strings.Contains(out, daemonAlreadyRunningMessage(profile)) {
		t.Fatalf("stdout = %q, want the already-running notice", out)
	}
}

// The daemon's update handoff must keep waiting for the profile lock even
// when it runs under a launchd job label: it is the successor that has to
// take over, not a supervisor that re-runs a finished job.
func TestDaemonHandoffSuccessorKeepsTheConflict(t *testing.T) {
	const profile = "handoff-locked"
	mkProfiles(t, profile)

	held, err := acquireDaemonProfileLock(profile, false)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()

	clearSupervisionEnv(t)
	t.Setenv("XPC_SERVICE_NAME", "com.multica."+profile)
	t.Setenv("MULTICA_DAEMON_HANDOFF", "1")

	if _, err := startDaemonUnderLock(profile, true); err == nil {
		t.Fatal("the update handoff must still report the lock conflict")
	}
}

// A profile with no daemon at all must still start one, supervised or not.
func TestSupervisedStartWithIdleProfileAcquiresLock(t *testing.T) {
	const profile = "supervised-idle"
	mkProfiles(t, profile)

	clearSupervisionEnv(t)
	t.Setenv("XPC_SERVICE_NAME", "com.multica."+profile)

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
