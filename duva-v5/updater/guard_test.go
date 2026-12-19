package updater

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Miista/homebrew-docker-pin/dockerapi"
	"github.com/Miista/homebrew-docker-pin/duva-v5/internal/update"
)

// guardWorld is world with a service that has a healthcheck, and fakes for
// everything verifying, snapshotting and rolling back touches. Its clock only
// moves when the verification sleeps.
type guardWorld struct {
	*world
	t *testing.T

	c         dockerapi.Container
	snapshots string
	bind      string
	free      uint64
	sizes     map[string]int64
	now       time.Time

	// newStates is what the replacement reports, one per poll; the last is
	// repeated. The previous version, recreated by a rollback, is healthy.
	newStates  []dockerapi.State
	newImageID string

	calls         []string
	created       int
	imageOf       map[string]string // container id -> image ref
	polls         map[string]int
	dump          string
	restored      string
	removedImages []string

	measureErr, archiveErr, restoreErr, dumpErr, removeImageErr error
	// loadFailures is how many restore commands fail before one succeeds;
	// negative is all of them.
	loadFailures int
	// duringVerify runs at the first poll of the replacement, when the
	// snapshot is complete and the update not yet decided.
	duringVerify func()
}

const (
	oldImageID = "sha256:oldimg"
	newImageID = "sha256:newimg"
	newRaw     = "example.com/app:1.1.0@sha256:newdigest"
)

func healthy() dockerapi.State {
	return dockerapi.State{Running: true, Health: "healthy", StartedAt: "t0"}
}

func newGuardWorld(t *testing.T, labels map[string]string) *guardWorld {
	t.Helper()
	w := &guardWorld{
		world:      newWorld(t, versionPin),
		t:          t,
		snapshots:  t.TempDir(),
		bind:       "/srv/snapshots",
		free:       1 << 40,
		sizes:      map[string]int64{"/data": 1000},
		now:        time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC),
		newStates:  []dockerapi.State{healthy()},
		newImageID: newImageID,
		imageOf:    map[string]string{},
		polls:      map[string]int{},
		dump:       "PGDMP the old database",
	}
	if labels == nil {
		labels = map[string]string{}
	}
	w.c = dockerapi.Container{
		ID: "old", Name: "the-app", Image: "example.com/app:1.0.0@sha256:olddigest", ImageID: oldImageID,
		Project: "proj", Labels: labels, Running: true,
		Health: &dockerapi.Healthcheck{Test: []string{"CMD", "true"}, Interval: 10 * time.Second,
			Timeout: 5 * time.Second, Retries: 3},
		Mounts: []dockerapi.Mount{{Type: "bind", Source: "/srv/app/data", Destination: "/data", RW: true}},
	}
	w.imageOf["old"] = w.c.Image
	return w
}

func (w *guardWorld) docker() Docker {
	d := w.world.docker()
	d.RemoveImage = func(id string) error {
		w.calls = append(w.calls, "remove image "+id)
		if w.removeImageErr != nil {
			return w.removeImageErr
		}
		w.removedImages = append(w.removedImages, id)
		return nil
	}
	d.Replace = func(file, service string) (string, string, error) {
		w.recreated = append(w.recreated, service)
		return oldImageID, w.newImageID, w.recreateErr
	}
	d.Verify = &Verify{
		Inspect: func(string) (dockerapi.Container, error) { return w.c, nil },
		Stop:    func(id string) error { w.calls = append(w.calls, "stop "+id); return nil },
		Remove:  func(id string) error { w.calls = append(w.calls, "remove "+id); return nil },
		Start:   func(id string) error { w.calls = append(w.calls, "start "+id); return nil },
		Create: func(c dockerapi.Container, image string) (string, error) {
			w.created++
			id := "c" + string(rune('0'+w.created))
			w.imageOf[id] = image
			w.calls = append(w.calls, "create "+image)
			return id, nil
		},
		State: func(id string) (dockerapi.State, error) {
			n := w.polls[id]
			w.polls[id]++
			if w.imageOf[id] != newRaw {
				// The previous version, on what the failed one left: not
				// healthy until its own data is back.
				st := healthy()
				if w.c.Labels[labelSnapshotTake] != "" && w.restored == "" {
					st.Health = "unhealthy"
				}
				st.ImageID = oldImageID
				return st, nil
			}
			if n == 0 && w.duringVerify != nil {
				w.duringVerify()
			}
			st := w.newStates[min(n, len(w.newStates)-1)]
			st.ImageID = w.newImageID
			return st, nil
		},
		EnsureImage: func(ref string) error { w.calls = append(w.calls, "ensure "+ref); return nil },
		// The commands see the snapshot's cmd/ as /snapshot: take writes a
		// dump there, restore reads it back.
		Command: func(id, command, bind, rel string) error {
			dump := filepath.Join(w.snapshots, rel, "dump")
			if command == w.c.Labels[labelSnapshotTake] {
				w.calls = append(w.calls, "take over "+id)
				if w.dumpErr != nil || w.dump == "" {
					return w.dumpErr
				}
				return os.WriteFile(dump, []byte(w.dump), 0o644)
			}
			w.calls = append(w.calls, "restore over "+id)
			if w.loadFailures != 0 {
				w.loadFailures--
				return errors.New("sh exited 2: no such file")
			}
			b, err := os.ReadFile(dump)
			w.restored = string(b)
			return err
		},
		HelperImage:   func() (string, error) { return "sha256:duva", nil },
		Snapshots:     w.snapshots,
		SnapshotsBind: func() (string, error) { return w.bind, nil },
		Free:          func(string) (uint64, error) { return w.free, nil },
		Measure: func(id string, paths []string) (map[string]int64, error) {
			w.calls = append(w.calls, "measure "+id)
			return w.sizes, w.measureErr
		},
		Archive: func(id string, paths []string, bind, rel string) error {
			w.calls = append(w.calls, "archive "+id)
			if w.archiveErr != nil {
				return w.archiveErr
			}
			return os.WriteFile(filepath.Join(w.snapshots, rel), []byte("tar of "+strings.Join(paths, ",")), 0o644)
		},
		Restore: func(id string, paths []string, bind, rel string) error {
			w.calls = append(w.calls, "restore files over "+id)
			if w.restoreErr != nil {
				return w.restoreErr
			}
			if _, err := os.Stat(filepath.Join(w.snapshots, rel)); err != nil {
				return err
			}
			return nil
		},
		Now:   func() time.Time { return w.now },
		Sleep: func(d time.Duration) { w.now = w.now.Add(d) },
		Poll:  10 * time.Second,
	}
	return d
}

func (w *guardWorld) run() (update.Status, string, []string) {
	w.t.Helper()
	step, lines := steps()
	status, reason := transaction(versionRequest(), step, w.docker(), w.git(), false, "")
	return status, reason, *lines
}

// snapshotsLeft is every snapshot directory under the snapshot root.
func (w *guardWorld) snapshotsLeft() []string {
	dirs, _ := filepath.Glob(filepath.Join(w.snapshots, "*", "*", "*"))
	return dirs
}

func (w *guardWorld) called(want string) bool {
	for _, c := range w.calls {
		if c == want {
			return true
		}
	}
	return false
}

func fileBytes(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// --- no healthcheck: as before ----------------------------------------------

// A service without a healthcheck is applied exactly as it always was: the
// same steps, the same one-call recreate, nothing verified or snapshotted.
// The cleanup after it is the only new thing.
func TestV5AServiceWithoutAHealthcheckIsAppliedAsBefore(t *testing.T) {
	w := newGuardWorld(t, nil)
	w.c.Health = nil
	status, reason, lines := w.run()
	if status != update.Completed || reason != "" {
		t.Fatalf("status = %s %q\n%v", status, reason, lines)
	}
	want := []string{"pulling new image", "pinning image", "recreating", "committing",
		"cleaning up: removing the image that no longer runs"}
	if strings.Join(lines, "|") != strings.Join(want, "|") {
		t.Errorf("steps = %v, want %v", lines, want)
	}
	if len(w.recreated) != 1 || w.created != 0 || len(w.polls) != 0 {
		t.Errorf("recreated %v, created %d, polled %v: want the one-call recreate and nothing else", w.recreated, w.created, w.polls)
	}
	if len(w.snapshotsLeft()) != 0 {
		t.Errorf("a snapshot was taken: %v", w.snapshotsLeft())
	}
}

// Its outcome was settled by the recreate, so once committed the image it
// ran is no longer needed.
func TestV5AServiceWithoutAHealthcheckLosesItsOldImageAfterTheCommit(t *testing.T) {
	w := newGuardWorld(t, nil)
	w.c.Health = nil
	w.run()
	if len(w.committed) != 1 {
		t.Fatalf("committed %v", w.committed)
	}
	if len(w.removedImages) != 1 || w.removedImages[0] != oldImageID {
		t.Errorf("removed %v, want the old image", w.removedImages)
	}
}

// duva's own container is replaced by the self-update helper, which applies
// with realDocker: it must carry nothing that verifies, snapshots or cleans up.
func TestV5DuvasOwnContainerIsNeverVerifiedOrCleanedUpAfter(t *testing.T) {
	if realDocker.Verify != nil || realDocker.RemoveImage != nil || realDocker.Replace != nil {
		t.Error("realDocker verifies or cleans up, so a self-update would too")
	}
	d := serviceDocker(nil)
	if d.Verify == nil || d.RemoveImage == nil || d.Replace == nil {
		t.Error("an ordinary service is not verified or cleaned up after")
	}
}

// --- passing ----------------------------------------------------------------

// Healthy for the whole window: committed, the snapshot gone, the old image
// removed. Before the verdict the snapshot was whole, renamed from partial,
// with a manifest a person could restore from.
func TestV5AHealthyWindowCompletesAndCommits(t *testing.T) {
	w := newGuardWorld(t, map[string]string{labelSnapshotFiles: "/data", labelVerifyWindow: "1m"})
	w.newStates = []dockerapi.State{{Running: true, Health: "starting", StartedAt: "t0"}, healthy()}
	var during []string
	var m manifest
	w.duringVerify = func() {
		during = w.snapshotsLeft()
		if len(during) == 1 {
			json.Unmarshal([]byte(fileBytes(t, filepath.Join(during[0], manifestName))), &m)
		}
	}

	status, reason, lines := w.run()
	if status != update.Completed || reason != "" {
		t.Fatalf("status = %s %q\n%v", status, reason, lines)
	}
	if len(w.committed) != 1 {
		t.Errorf("committed %v, want one commit", w.committed)
	}
	if got := w.image(t); got != newRaw {
		t.Errorf("pin = %s", got)
	}

	if len(during) != 1 || !strings.HasSuffix(during[0], "-olddigest") || strings.Contains(during[0], partialMark) {
		t.Fatalf("while verifying, snapshots = %v, want one, named after the old digest", during)
	}
	if !strings.HasPrefix(filepath.Base(during[0]), "20261219T100000Z") ||
		filepath.Base(filepath.Dir(during[0])) != "app" || filepath.Base(filepath.Dir(filepath.Dir(during[0]))) != "proj" {
		t.Errorf("snapshot at %s, want proj/app/<UTC time>-<digest>", during[0])
	}
	if m.Service != "app" || m.From.Digest != "sha256:olddigest" || m.To.Image != newRaw ||
		m.Archive != archiveName || len(m.ArchiveSHA) != 64 ||
		len(m.Files) != 1 || m.Files[0].Source != "/srv/app/data" || m.Files[0].Size != 1000 ||
		m.Labels[labelSnapshotFiles] != "/data" {
		t.Errorf("manifest = %+v", m)
	}

	if left := w.snapshotsLeft(); len(left) != 0 {
		t.Errorf("the snapshot outlived the update: %v", left)
	}
	if len(w.removedImages) != 1 || w.removedImages[0] != oldImageID {
		t.Errorf("removed %v, want the old image", w.removedImages)
	}
	if !containsLine(lines, "verifying: healthy for 1m of 1m") {
		t.Errorf("the stream does not say how long it was healthy:\n%v", lines)
	}
	// The files were copied between the stop and the remove.
	order := strings.Join(w.calls, "|")
	if !strings.Contains(order, "stop old|archive old|remove old|create "+newRaw) {
		t.Errorf("calls = %v, want stop, archive, remove, create", w.calls)
	}
}

// A digest move can land on the very image that runs; removing it would
// remove what runs, and the daemon would refuse anyway.
func TestV5TheSameImageOldAndNewIsNotRemoved(t *testing.T) {
	w := newGuardWorld(t, nil)
	w.newImageID = oldImageID
	if status, reason, lines := w.run(); status != update.Completed {
		t.Fatalf("status = %s %q\n%v", status, reason, lines)
	}
	if len(w.removedImages) != 0 || w.called("remove image "+oldImageID) {
		t.Errorf("removed %v, want nothing", w.calls)
	}
}

// Docker refusing to remove an image -- another container uses it, another
// tag points at it -- is said and changes nothing about the outcome.
func TestV5AnImageDockerWillNotRemoveDoesNotChangeTheOutcome(t *testing.T) {
	w := newGuardWorld(t, nil)
	w.removeImageErr = errors.New("conflict: unable to delete (image is being used by stopped container)")
	status, reason, lines := w.run()
	if status != update.Completed || reason != "" {
		t.Errorf("status = %s %q, want completed with nothing to say", status, reason)
	}
	if !containsLine(lines, "was not removed: conflict") {
		t.Errorf("the refusal never reached the stream:\n%v", lines)
	}
}

// --- failing ----------------------------------------------------------------

// Unhealthy: the replacement goes, the snapshot is restored onto the old
// mounts, the old image runs again from the old configuration, the pin is
// put back byte for byte, nothing is committed, and the new image is removed.
func TestV5AnUnhealthyReplacementIsRolledBack(t *testing.T) {
	w := newGuardWorld(t, map[string]string{labelSnapshotFiles: "/data"})
	w.newStates = []dockerapi.State{{Running: true, Health: "starting", StartedAt: "t0"},
		{Running: true, Health: "unhealthy", StartedAt: "t0", HealthOutput: "curl: (7) Failed to connect\n"}}
	before := fileBytes(t, w.file)

	status, reason, lines := w.run()
	if status != update.RolledBack {
		t.Fatalf("status = %s %q\n%v", status, reason, lines)
	}
	if !strings.Contains(reason, "unhealthy") || !strings.Contains(reason, "curl: (7) Failed to connect") {
		t.Errorf("reason = %q, want the healthcheck's last words", reason)
	}
	if got := fileBytes(t, w.file); got != before {
		t.Errorf("the compose file is not as it was:\n%s", got)
	}
	if len(w.committed) != 0 {
		t.Errorf("committed %v", w.committed)
	}
	want := "stop c1|remove c1|ensure " + w.c.Image + "|create " + w.c.Image + "|restore files over c2|start c2"
	if !strings.Contains(strings.Join(w.calls, "|"), want) {
		t.Errorf("calls = %v, want the rollback in order: %s", w.calls, want)
	}
	if left := w.snapshotsLeft(); len(left) != 0 {
		t.Errorf("the snapshot outlived the rollback: %v", left)
	}
	if len(w.removedImages) != 1 || w.removedImages[0] != newImageID {
		t.Errorf("removed %v, want the new image", w.removedImages)
	}
}

// A healthcheck alone opts into nothing. Most come with the image, and
// dozens of services have one: they are applied exactly as before -- the
// one-call recreate, completed at once, never polled, and never rolled back
// however unhealthy the replacement later is.
func TestV5AHealthcheckWithoutASnapshotLabelIsNotVerified(t *testing.T) {
	w := newGuardWorld(t, nil)
	w.newStates = []dockerapi.State{{Running: true, Health: "unhealthy", StartedAt: "t0"}}
	began := w.now
	status, reason, lines := w.run()
	if status != update.Completed || reason != "" {
		t.Fatalf("status = %s %q, want completed as before\n%v", status, reason, lines)
	}
	if len(w.recreated) != 1 || w.created != 0 || len(w.polls) != 0 || w.now != began {
		t.Errorf("recreated %v, created %d, polled %v, waited %v: want the plain recreate and no verification",
			w.recreated, w.created, w.polls, w.now.Sub(began))
	}
	if len(w.committed) != 1 {
		t.Errorf("committed %v, want the commit right after the recreate", w.committed)
	}
	if containsLine(lines, "verifying") || containsLine(lines, "rolling back") {
		t.Errorf("verified anyway:\n%v", lines)
	}
}

// A restore command or a verify window with no snapshot to go with it would
// do nothing, so it is refused rather than ignored.
func TestV5AVerifyLabelWithoutASnapshotIsRefused(t *testing.T) {
	for _, k := range []string{labelSnapshotRestore, labelVerifyWindow} {
		w := newGuardWorld(t, map[string]string{k: "5m"})
		status, reason, _ := w.run()
		if status != update.Failed || !strings.Contains(reason, k) || !strings.Contains(reason, labelSnapshotFiles) {
			t.Errorf("%s: status = %s %q, want refused by name", k, status, reason)
		}
		if len(w.pulled) != 0 {
			t.Errorf("%s: pulled %v before refusing", k, w.pulled)
		}
	}
}

// A restart fails it whatever caused it: healthy before and after is not a
// container that ran the whole time.
func TestV5ARestartInsideTheWindowFailsIt(t *testing.T) {
	w := newGuardWorld(t, map[string]string{labelSnapshotFiles: "/data"})
	restarted := healthy()
	restarted.RestartCount, restarted.StartedAt = 1, "t1"
	w.newStates = []dockerapi.State{healthy(), healthy(), restarted}
	status, reason, _ := w.run()
	if status != update.RolledBack || !strings.Contains(reason, "restarted") {
		t.Errorf("status = %s %q, want rolled back for the restart", status, reason)
	}
}

// Never healthy within what its own healthcheck needs to report, plus a
// minute: rolled back.
func TestV5AReplacementThatNeverBecomesHealthyIsRolledBack(t *testing.T) {
	w := newGuardWorld(t, map[string]string{labelSnapshotFiles: "/data"})
	w.newStates = []dockerapi.State{{Running: true, Health: "starting", StartedAt: "t0"}}
	status, reason, _ := w.run()
	if status != update.RolledBack || !strings.Contains(reason, "not healthy within 1m30s") {
		t.Errorf("status = %s %q, want rolled back after 3×10s + 1m", status, reason)
	}
}

const (
	takeCmd    = "cp -a /var/lib/app/. /snapshot/"
	restoreCmd = "rm -rf /var/lib/app/* && cp -a /snapshot/. /var/lib/app/"
)

func cmdLabels() map[string]string {
	return map[string]string{labelSnapshotTake: takeCmd, labelSnapshotRestore: restoreCmd}
}

// The commands run while the service is stopped: take between the stop and
// the remove, over the old container's mounts; restore over the previous
// version created and not yet started, so it never runs on what the failed
// version left. It is healthy after. The manifest says what take left.
func TestV5ACommandSnapshotIsTakenStoppedAndRestoredBeforeTheStart(t *testing.T) {
	w := newGuardWorld(t, cmdLabels())
	w.newStates = []dockerapi.State{{Running: true, Health: "unhealthy", StartedAt: "t0"}}
	var m manifest
	w.duringVerify = func() {
		if left := w.snapshotsLeft(); len(left) == 1 {
			json.Unmarshal([]byte(fileBytes(t, filepath.Join(left[0], manifestName))), &m)
		}
	}
	status, reason, _ := w.run()
	if status != update.RolledBack {
		t.Fatalf("status = %s %q\n%v", status, reason, w.calls)
	}
	if m.Command == nil || m.Command.Take != takeCmd || m.Command.Files != 1 || m.Command.Size != int64(len(w.dump)) ||
		m.Command.Image != "sha256:duva" || m.Archive != "" {
		t.Errorf("manifest command = %+v, archive %q", m.Command, m.Archive)
	}
	order := strings.Join(w.calls, "|")
	for _, want := range []string{
		"stop old|take over old|remove old",
		"create " + w.c.Image + "|restore over c2|start c2",
	} {
		if !strings.Contains(order, want) {
			t.Errorf("calls = %v, want %s in that order", w.calls, want)
		}
	}
	if w.restored != w.dump {
		t.Errorf("restored %q, want what take wrote, %q", w.restored, w.dump)
	}
	if w.polls["c2"] == 0 {
		t.Error("the previous version was not asked to be healthy after the restore")
	}
}

// A service is snapshotted one way: files and commands together are refused.
func TestV5FilesAndCommandsTogetherAreRefused(t *testing.T) {
	labels := cmdLabels()
	labels[labelSnapshotFiles] = "/data"
	w := newGuardWorld(t, labels)
	status, reason, _ := w.run()
	if status != update.Failed || !strings.Contains(reason, "pick one") || !strings.Contains(reason, labelSnapshotFiles) {
		t.Errorf("status = %s %q, want refused, saying to pick one", status, reason)
	}
	if len(w.pulled) != 0 {
		t.Errorf("pulled %v before refusing", w.pulled)
	}
}

// take exiting 0 with nothing in /snapshot has snapshotted nothing: the old
// container is put back and the update held.
func TestV5ATakeCommandThatLeavesNothingIsHeld(t *testing.T) {
	w := newGuardWorld(t, cmdLabels())
	w.dump = ""
	before := fileBytes(t, w.file)
	status, reason, _ := w.run()
	if status != update.Held || !strings.Contains(reason, "left nothing in /snapshot") {
		t.Fatalf("status = %s %q, want held for an empty snapshot", status, reason)
	}
	if fileBytes(t, w.file) != before || !w.called("start old") || w.called("remove old") {
		t.Errorf("calls = %v: want the old container put back and its pin written back", w.calls)
	}
	if left := w.snapshotsLeft(); len(left) != 0 {
		t.Errorf("snapshots left: %v", left)
	}
}

// The command names from the design are refused by name, pointing at the
// ones read now.
func TestV5TheCommandLabelsDesignNamesAreRefused(t *testing.T) {
	for old, now := range renamedLabels {
		w := newGuardWorld(t, map[string]string{labelSnapshotFiles: "/data", old: "true"})
		status, reason, _ := w.run()
		if status != update.Failed || !strings.Contains(reason, old+" is not supported") || !strings.Contains(reason, now) {
			t.Errorf("%s: status = %s %q, want refused naming %s", old, status, reason, now)
		}
		if len(w.pulled) != 0 {
			t.Errorf("%s: pulled %v before refusing", old, w.pulled)
		}
	}
}

// A restore command that fails is a rollback that failed: nothing cleaned
// up, the snapshot kept and named, the previous version never started.
func TestV5ARestoreCommandThatFailsFailsTheRollback(t *testing.T) {
	w := newGuardWorld(t, cmdLabels())
	w.newStates = []dockerapi.State{{Running: true, Health: "unhealthy", StartedAt: "t0"}}
	w.loadFailures = -1
	status, reason, _ := w.run()
	if status != update.Failed || !strings.Contains(reason, "restoring with "+labelSnapshotRestore) {
		t.Fatalf("status = %s %q, want the rollback failed at the restore", status, reason)
	}
	if w.called("start c2") {
		t.Errorf("the previous version was started without its data: %v", w.calls)
	}
	left := w.snapshotsLeft()
	if len(left) != 1 || !strings.Contains(reason, filepath.Base(left[0])) {
		t.Errorf("snapshots %v, reason %q: want the snapshot kept and named", left, reason)
	}
	if len(w.removedImages) != 0 || len(w.committed) != 0 {
		t.Errorf("removed %v, committed %v: a failed rollback cleans up nothing", w.removedImages, w.committed)
	}
}

// --- held: nothing done, somebody told --------------------------------------

func TestV5NotEnoughSpaceIsHeld(t *testing.T) {
	w := newGuardWorld(t, map[string]string{labelSnapshotFiles: "/data"})
	w.sizes = map[string]int64{"/data": 1000}
	w.free = 1050 // the size fits, the 10% does not
	before := fileBytes(t, w.file)

	status, reason, _ := w.run()
	if status != update.Held || !strings.Contains(reason, "not enough space") {
		t.Fatalf("status = %s %q, want held for space", status, reason)
	}
	if fileBytes(t, w.file) != before {
		t.Error("the pin was written")
	}
	if w.called("stop old") || w.created != 0 || len(w.snapshotsLeft()) != 0 {
		t.Errorf("something was touched: %v, snapshots %v", w.calls, w.snapshotsLeft())
	}
}

// A take command that fails puts the old container back as it was -- started
// again, its pin written back -- and holds the update.
func TestV5AFailingTakeCommandIsHeld(t *testing.T) {
	w := newGuardWorld(t, cmdLabels())
	w.dumpErr = errors.New("sh exited 1: cp: can't stat '/var/lib/app/.'")
	before := fileBytes(t, w.file)

	status, reason, _ := w.run()
	if status != update.Held || !strings.Contains(reason, labelSnapshotTake) || !strings.Contains(reason, "can't stat") {
		t.Fatalf("status = %s %q, want held naming the command", status, reason)
	}
	if fileBytes(t, w.file) != before {
		t.Error("the pin was not written back")
	}
	if !w.called("start old") || w.called("remove old") || w.created != 0 {
		t.Errorf("calls = %v, want the old container started again and nothing replaced", w.calls)
	}
	if left, _ := filepath.Glob(filepath.Join(w.snapshots, "*", "*", "*")); len(left) != 0 {
		t.Errorf("the partial snapshot was left: %v", left)
	}
}

// No /snapshots mount: nowhere to keep what the service asked to keep.
func TestV5NoSnapshotsMountIsHeld(t *testing.T) {
	w := newGuardWorld(t, map[string]string{labelSnapshotFiles: "/data"})
	w.bind = ""
	status, reason, _ := w.run()
	if status != update.Held || !strings.Contains(reason, "nothing mounted") {
		t.Errorf("status = %s %q, want held for the missing mount", status, reason)
	}
}

// --- a rollback that fails --------------------------------------------------

// A rollback step failing stops there: failed, the snapshot kept and named,
// the pin left written, and nothing cleaned up -- both images stay for the
// operator.
func TestV5AFailedRollbackStepFailsAndKeepsEverything(t *testing.T) {
	w := newGuardWorld(t, map[string]string{labelSnapshotFiles: "/data"})
	w.newStates = []dockerapi.State{{Running: true, Health: "unhealthy", StartedAt: "t0"}}
	w.restoreErr = errors.New("tar: short read")

	status, reason, _ := w.run()
	if status != update.Failed {
		t.Fatalf("status = %s %q, want failed", status, reason)
	}
	left := w.snapshotsLeft()
	if len(left) != 1 {
		t.Fatalf("snapshots = %v, want the one kept", left)
	}
	if !strings.Contains(reason, filepath.Join(w.bind, "proj", "app", filepath.Base(left[0]))) {
		t.Errorf("reason = %q, want it to name the snapshot on the host", reason)
	}
	if got := w.image(t); got != newRaw {
		t.Errorf("pin = %s, want it left written", got)
	}
	if len(w.committed) != 0 || len(w.removedImages) != 0 || w.called("remove image "+oldImageID) || w.called("remove image "+newImageID) {
		t.Errorf("committed %v, removed %v: a failed rollback cleans up nothing", w.committed, w.removedImages)
	}
}

// --- refused by name --------------------------------------------------------

func TestV5ASnapshotCommandWithoutARestoreCommandIsRefused(t *testing.T) {
	w := newGuardWorld(t, map[string]string{labelSnapshotTake: "pg_dump app"})
	status, reason, _ := w.run()
	if status != update.Failed || !strings.Contains(reason, labelSnapshotTake) || !strings.Contains(reason, labelSnapshotRestore) {
		t.Errorf("status = %s %q, want refused naming both labels", status, reason)
	}
	if len(w.pulled) != 0 {
		t.Errorf("pulled %v before refusing", w.pulled)
	}
}

func TestV5AListedPathUnderNoMountIsRefused(t *testing.T) {
	w := newGuardWorld(t, map[string]string{labelSnapshotFiles: "/data, /config"})
	status, reason, _ := w.run()
	if status != update.Failed || !strings.Contains(reason, "/config is not under any") || !strings.Contains(reason, labelSnapshotFiles) {
		t.Errorf("status = %s %q, want /config refused by name", status, reason)
	}
	if len(w.pulled) != 0 {
		t.Errorf("pulled %v before refusing", w.pulled)
	}
}

// A snapshot nothing verifies is a snapshot nothing restores.
func TestV5ASnapshotLabelWithoutAHealthcheckIsRefused(t *testing.T) {
	w := newGuardWorld(t, map[string]string{labelSnapshotFiles: "/data"})
	w.c.Health = nil
	status, reason, _ := w.run()
	if status != update.Failed || !strings.Contains(reason, "no healthcheck") {
		t.Errorf("status = %s %q, want refused for the missing healthcheck", status, reason)
	}
}

func TestV5AVerifyWindowThatIsNotADurationIsRefused(t *testing.T) {
	w := newGuardWorld(t, map[string]string{labelSnapshotFiles: "/data", labelVerifyWindow: "5 minutes"})
	status, reason, _ := w.run()
	if status != update.Failed || !strings.Contains(reason, "not a Go duration") {
		t.Errorf("status = %s %q, want refused by name", status, reason)
	}
}

// --- leftovers ----------------------------------------------------------------

func TestV5LeftoverPartialSnapshotsAreRemovedAtStart(t *testing.T) {
	root := t.TempDir()
	partial := filepath.Join(root, "proj", "app", partialMark+"20261219T100000Z")
	whole := filepath.Join(root, "proj", "app", "20261218T100000Z-0123456789ab")
	for _, d := range []string{partial, whole} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	removePartials(root, nil)
	if _, err := os.Stat(partial); !os.IsNotExist(err) {
		t.Error("the partial snapshot is still there")
	}
	if _, err := os.Stat(whole); err != nil {
		t.Error("a whole snapshot, kept after a failed rollback, was removed")
	}
}

func TestShortWritesDurationsAsAPersonWould(t *testing.T) {
	for d, want := range map[time.Duration]string{0: "0s", 5 * time.Minute: "5m", 90 * time.Second: "1m30s", 2 * time.Hour: "2h", 45 * time.Second: "45s"} {
		if got := short(d); got != want {
			t.Errorf("short(%v) = %q, want %q", d, got, want)
		}
	}
}
