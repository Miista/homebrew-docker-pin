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
// version runs on the data it migrated, no snapshot is left, and the previous
// image is kept for a rollback by hand -- while an older image of the same
// repository, which nothing uses, is swept.
func TestV5AReleaseThatStaysHealthyIsCommittedAndLeavesNoSnapshot(t *testing.T) {
	s := upVerify(t, "migrate")
	// Older than anything the service runs, and outside duva.include, so
	// it is never a candidate: only an image the host still holds.
	s.Push("guarded-app", "0.9.0")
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
	// That it was verified, not only applied: duva's log says so, step by
	// step.
	logs := s.Logs("duva")
	for _, want := range []string{"app: snapshot taken: ", "app: verifying: waiting up to",
		"app: verifying: passed, healthy for 5s", "app: cleaning up: snapshot "} {
		if !strings.Contains(logs, want) {
			t.Errorf("duva's log does not say %q:\n%s", want, logs)
		}
	}
	if !imageExists(registryHost + "/guarded-app:1.0.0") {
		t.Error("the previous image was removed; it is kept for a rollback by hand")
	}
	if imageExists(registryHost + "/guarded-app:0.9.0") {
		t.Error("the older, unused image of the repository was not swept")
	}
	if got := s.Notifications(); len(got) != 0 {
		t.Errorf("announced:\n  %v", got)
	}
}

// keptSnapshots is what a failed rollback, an interrupted run and another
// service left in the snapshot directory, seeded rather than caused: what
// the cleanup holds is what it does with them, not how they came to be.
type keptSnapshots struct {
	kept, other string
	// stale is a .partial- there before duva started, which its startup
	// sweep removes; partial is one that appears while it runs, which the
	// cleanup after an update must leave alone.
	stale, partial string
}

// seedSnapshot lays one snapshot out under the scenario's /snapshots, the
// way duva writes them: a manifest and an archive in
// <project>/<service>/<name>/.
func (s *Scenario) seedSnapshot(service, name string) string {
	s.t.Helper()
	dir := filepath.Join(s.Dir, "snapshots", projectName, service, name)
	s.writeFile(filepath.Join(dir, "manifest.json"), `{"service":"`+service+`"}`+"\n")
	s.writeFile(filepath.Join(dir, "files.tar.gz"), "not really a tar\n")
	return dir
}

// startSeeded is Start with the snapshot directory seeded around duva
// coming up: what a failed rollback of app kept, another service's, and an
// interrupted one before it starts; another .partial- once it is up and has
// swept, and before it is asked to check.
func (s *Scenario) startSeeded() keptSnapshots {
	s.t.Helper()
	k := keptSnapshots{
		kept:  s.seedSnapshot("app", "20261201T100000Z-0123456789ab"),
		other: s.seedSnapshot("other", "20261201T100000Z-0123456789ab"),
		stale: s.seedSnapshot("app", ".partial-20261218T095900Z"),
	}
	s.composeUp("duva")
	s.WaitForLine("duva", "serving on")
	k.partial = s.seedSnapshot("app", ".partial-20261219T095900Z")
	s.askForCheck("duva")
	s.waitFor("a check by duva", 60*time.Second,
		func() bool { return s.checksDone("duva") > 0 },
		func() string { return s.Logs("duva") })
	s.settled("duva")
	return k
}

func dirExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

// finished is the service's finished snapshots: what is under its directory
// but a .partial- one.
func finished(serviceDir string) []string {
	entries, _ := os.ReadDir(serviceDir)
	var out []string
	for _, e := range entries {
		if e.IsDir() && !strings.HasPrefix(e.Name(), ".partial-") {
			out = append(out, e.Name())
		}
	}
	return out
}

// A successful update puts the service in a known good state, so the
// snapshot an earlier failed rollback of it kept is deleted -- and only
// that: a snapshot still being written and another service's are left, and
// this update's own snapshot is gone too. A .partial- left from before duva
// started is its startup sweep's, and is gone as well.
func TestV5ASuccessfulUpdateDeletesTheSnapshotAFailedRollbackKept(t *testing.T) {
	s := upVerify(t, "migrate")
	k := s.startSeeded()

	s.waitFor("the update to be committed", 2*time.Minute,
		func() bool { return strings.Contains(s.Log(), "pin app to 1.0.1") },
		func() string { return s.Logs("duva") })
	s.settled("duva")

	if got := s.RunningImage("guarded-app"); !strings.Contains(got, "1.0.1") {
		t.Errorf("running %q, want 1.0.1", got)
	}
	if dirExists(k.kept) {
		t.Errorf("the kept snapshot %s outlived a successful update", k.kept)
	}
	if !dirExists(k.partial) {
		t.Errorf("the snapshot being written, %s, was removed", k.partial)
	}
	if !dirExists(k.other) {
		t.Errorf("another service's snapshot, %s, was removed", k.other)
	}
	if dirExists(k.stale) {
		t.Errorf("%s, interrupted before duva started, outlived its startup sweep", k.stale)
	}
	if left := finished(filepath.Dir(k.kept)); len(left) != 0 {
		t.Errorf("app still has snapshots: %v", left)
	}
}

// The converse: a rolled-back update is not a known good state of the new
// version, so what the earlier failed rollback kept stays.
func TestV5ARolledBackUpdateLeavesTheSnapshotAFailedRollbackKept(t *testing.T) {
	s := upVerify(t, "unhealthy migrate")
	k := s.startSeeded()
	s.waitForNotice("rolled back", 2*time.Minute)
	s.settled("duva")

	if !dirExists(k.kept) {
		t.Errorf("the kept snapshot %s was removed by a rolled-back update", k.kept)
	}
	if left := finished(filepath.Dir(k.kept)); len(left) != 1 {
		t.Errorf("app has snapshots %v, want only the kept one: this update's own is cleaned up", left)
	}
}

// waitForNotice waits for a notification containing want.
func (s *Scenario) waitForNotice(want string, within time.Duration) {
	s.t.Helper()
	s.waitFor("a notification saying "+want, within,
		func() bool {
			for _, n := range s.Notifications() {
				if strings.Contains(n, want) {
					return true
				}
			}
			return false
		},
		func() string { return s.Logs("duva") })
}
