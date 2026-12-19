//go:build integration

package integration

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Verifying an update with the container's own healthcheck, and undoing one
// that fails: docs/duva-v5-snapshot-verify.md, against a real daemon.

// upVerify stands the verify scenario up, with a snapshot directory duva can
// write, and publishes the 1.0.1 a test is about.
func upVerify(t *testing.T, words string) *Scenario {
	t.Helper()
	s := Up(t, "duva-v5/verify")
	if err := os.MkdirAll(filepath.Join(s.Dir, "snapshots"), 0o777); err != nil {
		t.Fatal(err)
	}
	os.Chmod(filepath.Join(s.Dir, "snapshots"), 0o777)
	// Unique per run, so the release is new to the watcher whatever an
	// earlier run built.
	s.Push("guarded-app", "1.0.1", fmt.Sprintf("1.0.1 %s %d", words, time.Now().UnixNano()))
	s.Pin("app")
	return s
}

// dataFile reads a file from the service's volume, or "" if there is none.
func (s *Scenario) dataFile(name string) string {
	out, err := exec.Command("docker", "run", "--rm", "-v", projectName+"_guarded-data:/d",
		"busybox", "cat", "/d/"+name).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// snapshotsLeft is every snapshot under the scenario's snapshot directory.
func (s *Scenario) snapshotsLeft() []string {
	dirs, _ := filepath.Glob(filepath.Join(s.Dir, "snapshots", "*", "*", "*"))
	return dirs
}

func imageExists(ref string) bool {
	return exec.Command("docker", "image", "inspect", ref).Run() == nil
}

// A release whose healthcheck fails is rolled back: the old image runs again
// on the data it had -- the migrated file back as it was, the new version's
// extra file gone -- the pin is as it was, the release is blocked, someone is
// told, and the new image is removed.
func TestV5AReleaseThatFailsItsHealthcheckIsRolledBack(t *testing.T) {
	s := upVerify(t, "unhealthy migrate")
	if got := s.dataFile("state.txt"); got != "written by 1.0.0" {
		t.Fatalf("before the update, state.txt = %q", got)
	}
	before := s.Image("app")
	s.Start()

	s.waitFor("the rollback to be announced", 2*time.Minute,
		func() bool {
			for _, n := range s.Notifications() {
				if strings.Contains(n, "rolled back") {
					return true
				}
			}
			return false
		},
		func() string { return s.Logs("duva") })
	s.settled("duva")

	t.Run("the old version runs again", func(t *testing.T) {
		if got := s.RunningImage("guarded-app"); !strings.Contains(got, "1.0.0") || !s.runningContainer("guarded-app") {
			t.Errorf("running %q (up: %v), want 1.0.0\n%s", got, s.runningContainer("guarded-app"), s.Logs("duva"))
		}
	})
	t.Run("on the data it had", func(t *testing.T) {
		if got := s.dataFile("state.txt"); got != "written by 1.0.0" {
			t.Errorf("state.txt = %q, want the old content restored", got)
		}
		if got := s.dataFile("extra.txt"); got != "" {
			t.Errorf("extra.txt = %q, want it gone with the new version", got)
		}
	})
	t.Run("the pin is as it was, and nothing was committed", func(t *testing.T) {
		if got := s.Image("app"); got != before {
			t.Errorf("pin = %s, want %s", got, before)
		}
		if got := s.Status(); got != "" {
			t.Errorf("the repository is dirty:\n%s", got)
		}
		if got := s.Log(); strings.Contains(got, "1.0.1") {
			t.Errorf("committed: %s", got)
		}
	})
	t.Run("the release is blocked and nothing waits", func(t *testing.T) {
		if !strings.Contains(s.Logs("duva"), "rolled back") {
			t.Errorf("no rollback in the log:\n%s", s.Logs("duva"))
		}
		if got := s.Queued(); len(got) != 0 {
			t.Errorf("queue = %v, want it settled", got)
		}
	})
	t.Run("the snapshot and the new image are cleaned up", func(t *testing.T) {
		if left := s.snapshotsLeft(); len(left) != 0 {
			t.Errorf("snapshots left: %v", left)
		}
		if imageExists(registryHost + "/guarded-app:1.0.1") {
			t.Error("the new image is still here")
		}
	})
}

// The same release with a passing healthcheck completes: committed, the new
// version runs on the data it migrated, no snapshot is left, and the old image
// is removed.
func TestV5AReleaseThatStaysHealthyIsCommittedAndLeavesNoSnapshot(t *testing.T) {
	s := upVerify(t, "migrate")
	s.Start()

	s.waitFor("the update to be committed", 2*time.Minute,
		func() bool { return strings.Contains(s.Log(), "pin app to 1.0.1") },
		func() string { return s.Logs("duva") })
	s.settled("duva")

	if got := s.RunningImage("guarded-app"); !strings.Contains(got, "1.0.1") {
		t.Errorf("running %q, want 1.0.1", got)
	}
	if got := s.dataFile("state.txt"); got != "migrated by 1.0.1" {
		t.Errorf("state.txt = %q", got)
	}
	if left := s.snapshotsLeft(); len(left) != 0 {
		t.Errorf("snapshots left: %v", left)
	}
	if imageExists(registryHost + "/guarded-app:1.0.0") {
		t.Error("the old image is still here")
	}
	if got := s.Notifications(); len(got) != 0 {
		t.Errorf("announced:\n  %v", got)
	}
}
