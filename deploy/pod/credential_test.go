// Package pod_test checks the pod image's scripts in deploy/pod.
package pod_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The credential helper answers the daemon, which has no task token, with
// the token of the task the pod runs now: never with that of a process a
// finished task left behind, such as a dev server that inherited it.
func TestTheCredentialHelperAnswersTheRunningTasksToken(t *testing.T) {
	if _, err := exec.LookPath("flock"); err != nil {
		t.Skip("flock is not installed")
	}
	helper, err := filepath.Abs("git-credential-multica-task")
	if err != nil {
		t.Fatal(err)
	}
	get := func() string {
		cmd := exec.Command("sh", helper, "get")
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "MULTICA_TASK_TOKEN_WAIT=0"}
		cmd.Stdin = strings.NewReader("protocol=http\nhost=gateway\n\n")
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("the helper failed: %v", err)
		}
		return string(out)
	}
	run := func(env []string, args ...string) {
		cmd := exec.Command(args[0], args[1:]...)
		cmd.Env = append([]string{"PATH=" + os.Getenv("PATH")}, env...)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	}

	// The previous task's leftover: the daemon removed its TMPDIR as the
	// task ended.
	ended := filepath.Join(t.TempDir(), "multica-task-ended")
	leftover := []string{"MULTICA_TOKEN=mat_previous", "TMPDIR=" + ended}
	run(leftover, "sleep", "60")
	if got := get(); got != "" {
		t.Fatalf("before the next task's agent started, the helper answered %q; want nothing", got)
	}

	// The task running now: the daemon holds the lock in its TMPDIR.
	live := filepath.Join(t.TempDir(), "multica-task-live")
	if err := os.Mkdir(live, 0o700); err != nil {
		t.Fatal(err)
	}
	lock := filepath.Join(live, ".task_lock")
	run([]string{"MULTICA_TOKEN=mat_current", "TMPDIR=" + live}, "flock", lock, "sleep", "60")
	deadline := time.Now().Add(5 * time.Second)
	for exec.Command("flock", "-n", lock, "true").Run() == nil {
		if time.Now().After(deadline) {
			t.Fatal("the task's lock was not taken")
		}
		time.Sleep(10 * time.Millisecond)
	}
	// The leftover starts another process, newer than the agent.
	run(leftover, "sleep", "60")
	if got := get(); got != "username=task\npassword=mat_current\n" {
		t.Fatalf("the helper answered %q; want the running task's token", got)
	}
}
