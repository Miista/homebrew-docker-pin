package updater

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"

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
	removedImages []string
	// images is the local images by repository, and used the ids any
	// container uses, for the sweep after a successful update.
	images map[string][]string
	used   map[string]bool

	measureErr, archiveErr, restoreErr, removeImageErr error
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
		images:     map[string][]string{"example.com/app": {oldImageID, newImageID}},
		used:       map[string]bool{newImageID: true},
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
	// Keyed by the name the daemon lists a repository under, and matched the
	// way dockerapi.RepoImages matches it.
	d.RepoImages = func(repo string) ([]string, error) {
		var ids []string
		for listed, of := range w.images {
			if dockerapi.SameRepository(listed, repo) {
				ids = append(ids, of...)
			}
		}
		return ids, nil
	}
	d.UsedImages = func() (map[string]bool, error) { return w.used, nil }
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
				st := healthy()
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
		EnsureImage:   func(ref string) error { w.calls = append(w.calls, "ensure "+ref); return nil },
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
// With nothing of its repository but the two images it keeps, the cleanup
// after it only says which previous image it kept.
func TestV5AServiceWithoutAHealthcheckIsAppliedAsBefore(t *testing.T) {
	w := newGuardWorld(t, nil)
	w.c.Health = nil
	status, reason, lines := w.run()
	if status != update.Completed || reason != "" {
		t.Fatalf("status = %s %q\n%v", status, reason, lines)
	}
	want := []string{"pulling new image", "pinning image", "recreating", "committing",
		"cleaning up: keeping sha256:oldimg, the previous image, for a rollback by hand"}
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

// --- the sweep after a successful update --------------------------------------

const olderImageID = "sha256:olderimg"

// A successful update keeps the image that runs now and the one it
// replaced, for a quick rollback by hand, and removes the repository's
// other images nothing uses -- verified or not.
func TestV5ASuccessfulUpdateKeepsTheCurrentAndPreviousImagesAndSweepsOlderOnes(t *testing.T) {
	for name, labels := range map[string]map[string]string{
		"verified":     {labelSnapshotFiles: "/data"},
		"not verified": nil,
	} {
		t.Run(name, func(t *testing.T) {
			w := newGuardWorld(t, labels)
			w.images["example.com/app"] = []string{olderImageID, oldImageID, newImageID}
			if status, reason, lines := w.run(); status != update.Completed {
				t.Fatalf("status = %s %q\n%v", status, reason, lines)
			}
			if len(w.removedImages) != 1 || w.removedImages[0] != olderImageID {
				t.Errorf("removed %v, want only the older image: current and previous are kept", w.removedImages)
			}
		})
	}
}

// A Hub image written in full in the compose file, as the happier relay's
// is, is swept all the same: the daemon lists it without docker.io/.
func TestV5AHubImageWrittenInFullIsSweptAllTheSame(t *testing.T) {
	w := newGuardWorld(t, nil)
	const pinned = `
services:
  app:
    image: docker.io/happierdev/relay-server:1.0.0@sha256:olddigest
    container_name: the-app
`
	if err := os.WriteFile(w.file, []byte(pinned), 0o644); err != nil {
		t.Fatal(err)
	}
	w.images = map[string][]string{"happierdev/relay-server": {olderImageID, oldImageID, newImageID}}
	req := versionRequest()
	req.Image = "docker.io/happierdev/relay-server"
	step, lines := steps()
	if status, reason := transaction(req, step, w.docker(), w.git(), false, ""); status != update.Completed {
		t.Fatalf("status = %s %q\n%v", status, reason, *lines)
	}
	if len(w.removedImages) != 1 || w.removedImages[0] != olderImageID {
		t.Errorf("removed %v, want the older image of happierdev/relay-server", w.removedImages)
	}
}

// An image of the repository that a container uses -- stopped ones count --
// is not even tried.
func TestV5AnImageAStoppedContainerUsesIsNotSwept(t *testing.T) {
	w := newGuardWorld(t, nil)
	w.images["example.com/app"] = []string{olderImageID, oldImageID, newImageID}
	w.used[olderImageID] = true
	w.run()
	if w.called("remove image " + olderImageID) {
		t.Errorf("tried to remove an image a container uses: %v", w.calls)
	}
}

// The sweep is the updated service's repository and no other.
func TestV5AnotherRepositorysImagesAreNeverSwept(t *testing.T) {
	w := newGuardWorld(t, nil)
	w.images["example.com/other"] = []string{"sha256:otherimg"}
	w.run()
	if len(w.removedImages) != 0 {
		t.Errorf("removed %v, want nothing: no image of example.com/app is unused", w.removedImages)
	}
}

// duva's own container is replaced by the self-update helper, which applies
// with realDocker: it must carry nothing that verifies, snapshots or cleans up.
func TestV5DuvasOwnContainerIsNeverVerifiedOrCleanedUpAfter(t *testing.T) {
	if realDocker.Verify != nil || realDocker.RemoveImage != nil || realDocker.Replace != nil || realDocker.RepoImages != nil {
		t.Error("realDocker verifies or cleans up, so a self-update would too")
	}
	d := serviceDocker(nil)
	if d.Verify == nil || d.RemoveImage == nil || d.Replace == nil || d.RepoImages == nil || d.UsedImages == nil {
		t.Error("an ordinary service is not verified or cleaned up after")
	}
}

// --- passing ----------------------------------------------------------------

// Healthy for the whole window: committed, the snapshot gone, the previous
// image kept. Before the verdict the snapshot was whole, renamed from partial,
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
	if len(w.removedImages) != 0 {
		t.Errorf("removed %v, want the previous image kept", w.removedImages)
	}
	if !containsLine(lines, "verifying: passed, healthy for 1m") {
		t.Errorf("the stream does not say how long it was healthy:\n%v", lines)
	}
	// The files were copied between the stop and the remove.
	order := strings.Join(w.calls, "|")
	if !strings.Contains(order, "stop old|archive old|remove old|create "+newRaw) {
		t.Errorf("calls = %v, want stop, archive, remove, create", w.calls)
	}
}

// A digest move can land on the very image that runs: there is then one
// image to keep, and the sweep still clears the rest.
func TestV5TheSameImageOldAndNewIsNotRemoved(t *testing.T) {
	w := newGuardWorld(t, nil)
	w.newImageID = oldImageID
	w.used = map[string]bool{oldImageID: true}
	w.images["example.com/app"] = []string{olderImageID, oldImageID}
	if status, reason, lines := w.run(); status != update.Completed {
		t.Fatalf("status = %s %q\n%v", status, reason, lines)
	}
	if w.called("remove image "+oldImageID) || len(w.removedImages) != 1 || w.removedImages[0] != olderImageID {
		t.Errorf("calls = %v, want only the older image removed", w.calls)
	}
}

// Docker refusing to remove an image -- another tag points at it, say -- is
// said and changes nothing about the outcome.
func TestV5AnImageDockerWillNotRemoveDoesNotChangeTheOutcome(t *testing.T) {
	w := newGuardWorld(t, nil)
	w.images["example.com/app"] = []string{olderImageID, oldImageID, newImageID}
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
// put back byte for byte, nothing is committed, and the new image is removed
// -- and nothing else of the repository: a rollback does not sweep.
func TestV5AnUnhealthyReplacementIsRolledBack(t *testing.T) {
	w := newGuardWorld(t, map[string]string{labelSnapshotFiles: "/data"})
	w.images["example.com/app"] = []string{olderImageID, oldImageID, newImageID}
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
		t.Errorf("removed %v, want the new image and nothing older", w.removedImages)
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

// A verify window with no snapshot to go with it would do nothing, so it is
// refused rather than ignored.
func TestV5AVerifyWindowWithoutASnapshotIsRefused(t *testing.T) {
	w := newGuardWorld(t, map[string]string{labelVerifyWindow: "5m"})
	status, reason, _ := w.run()
	if status != update.Failed || !strings.Contains(reason, labelVerifyWindow) || !strings.Contains(reason, labelSnapshotFiles) {
		t.Errorf("status = %s %q, want refused by name", status, reason)
	}
	if len(w.pulled) != 0 {
		t.Errorf("pulled %v before refusing", w.pulled)
	}
}

// --- the verify window --------------------------------------------------------

// Without duva.verify.window, a replacement must stay healthy for its own
// healthcheck's interval × retries once it first is -- how long Docker takes
// to call a failing one unhealthy -- and the stream and log say so.
func TestV5TheDefaultWindowIsTheHealthchecksIntervalTimesRetries(t *testing.T) {
	w := newGuardWorld(t, map[string]string{labelSnapshotFiles: "/data"}) // 10s × 3
	began := w.now
	status, reason, lines := w.run()
	if status != update.Completed {
		t.Fatalf("status = %s %q\n%v", status, reason, lines)
	}
	if !containsLine(lines, "verifying: waiting up to 1m30s for it to be healthy, then 30s of staying healthy") ||
		!containsLine(lines, "verifying: passed, healthy for 30s") {
		t.Errorf("the window is not 10s × 3:\n%v", lines)
	}
	if waited := w.now.Sub(began); waited != 30*time.Second {
		t.Errorf("watched for %s, want 30s", waited)
	}
}

// A healthcheck that leaves interval and retries out runs on Docker's
// defaults, 30s and 3 (filled in by dockerapi.Inspect), so its window is 90s.
func TestV5TheDefaultWindowUsesDockersDefaultsWhenTheHealthcheckLeavesThemOut(t *testing.T) {
	c := dockerapi.Container{Name: "relay", Labels: map[string]string{labelSnapshotFiles: "/data"},
		Health: &dockerapi.Healthcheck{Test: []string{"CMD", "true"}, Interval: 30 * time.Second,
			Timeout: 30 * time.Second, Retries: 3},
		Mounts: []dockerapi.Mount{{Type: "volume", Name: "relay-data", Destination: "/data"}}}
	p, err := planFor(c)
	if err != nil {
		t.Fatal(err)
	}
	if p.window != 90*time.Second {
		t.Errorf("window = %s, want 30s × 3 = 90s", p.window)
	}
}

// duva.verify.window is the override, as it always was.
func TestV5AVerifyWindowLabelOverridesTheDefault(t *testing.T) {
	w := newGuardWorld(t, map[string]string{labelSnapshotFiles: "/data", labelVerifyWindow: "2m"})
	status, reason, lines := w.run()
	if status != update.Completed {
		t.Fatalf("status = %s %q\n%v", status, reason, lines)
	}
	if !containsLine(lines, "then 2m of staying healthy") || !containsLine(lines, "verifying: passed, healthy for 2m") {
		t.Errorf("the label did not set the window:\n%v", lines)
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

// Copying the files failing (the disk filling mid-tar, say) puts the old
// container back as it was -- started again, its pin written back -- and
// holds the update.
func TestV5AFailingFileSnapshotIsHeld(t *testing.T) {
	w := newGuardWorld(t, map[string]string{labelSnapshotFiles: "/data"})
	w.archiveErr = errors.New("tar exited 1: write error: No space left on device")
	before := fileBytes(t, w.file)

	status, reason, _ := w.run()
	if status != update.Held || !strings.Contains(reason, "No space left") {
		t.Fatalf("status = %s %q, want held with tar's reason", status, reason)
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

// Snapshot commands are not run: a container carrying any of their labels is
// refused by name, so one written expecting them is not silently ignored.
func TestV5SnapshotCommandLabelsAreRefused(t *testing.T) {
	for _, k := range unsupportedLabels {
		w := newGuardWorld(t, map[string]string{labelSnapshotFiles: "/data", k: "pg_dump app"})
		status, reason, _ := w.run()
		if status != update.Failed || !strings.Contains(reason, k) || !strings.Contains(reason, "only "+labelSnapshotFiles) {
			t.Errorf("%s: status = %s %q, want refused by name", k, status, reason)
		}
		if len(w.pulled) != 0 {
			t.Errorf("%s: pulled %v before refusing", k, w.pulled)
		}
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

// --- the log ------------------------------------------------------------------

// lockedBuffer is a log an apply writes to from its own goroutine.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// applyLogged runs the world's transaction through a Server, the way duva
// does, with its log at info, and returns what it logged.
func (w *guardWorld) applyLogged() string {
	w.t.Helper()
	var log lockedBuffer
	s := &Server{Version: "test", Log: zerolog.New(&log).Level(zerolog.InfoLevel),
		Apply: func(req update.Request, step func(string, ...any)) (update.Status, string) {
			return transaction(req, step, w.docker(), w.git(), false, "")
		}}
	acc, err := s.Start(versionRequest())
	if err != nil {
		w.t.Fatal(err)
	}
	if _, _, err := s.Local().Watch(context.Background(), acc.Stream, nil); err != nil {
		w.t.Fatal(err)
	}
	// The outcome line follows the terminal one.
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline) && !strings.Contains(log.String(), "app: rolled_back"); {
		time.Sleep(10 * time.Millisecond)
	}
	return log.String()
}

// `docker logs duva` says what an update did, not only how it ended: every
// step goes to the log as well as the stream, prefixed with the service. A
// rolled-back apply logs its snapshot, the failed verdict with what the
// healthcheck said, each rollback step and the cleanup; progress ticks are
// below info.
func TestV5ARolledBackApplyLogsWhatItDid(t *testing.T) {
	w := newGuardWorld(t, map[string]string{labelSnapshotFiles: "/data"})
	w.newStates = []dockerapi.State{healthy(), healthy(),
		{Running: true, Health: "unhealthy", StartedAt: "t0", HealthOutput: "curl: (7) Failed to connect"}}
	log := w.applyLogged()
	for _, want := range []string{
		`"service":"app"`,
		"app: snapshot taken: /srv/snapshots/proj/app/",
		"app: verifying: waiting up to",
		"app: verification failed: it is unhealthy; the healthcheck said: curl: (7) Failed to connect",
		"app: rolling back",
		"app: restoring /data",
		"app: starting the previous version",
		"app: rolled back to",
		"app: cleaning up: snapshot /srv/snapshots/proj/app/",
		"app: cleaning up: removing sha256:newimg",
	} {
		if !strings.Contains(log, want) {
			t.Errorf("the log does not say %q:\n%s", want, log)
		}
	}
	if strings.Contains(log, "verifying: healthy for") {
		t.Errorf("a progress tick was logged at info:\n%s", log)
	}
}

// --- snapshots kept by a rollback that failed ----------------------------------

// keep leaves a snapshot under the world's snapshot root, as a failed
// rollback of service would have, and returns its directory.
func (w *guardWorld) keep(service, name string) string {
	w.t.Helper()
	dir := filepath.Join(w.snapshots, "proj", service, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		w.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, archiveName), []byte("tar"), 0o644); err != nil {
		w.t.Fatal(err)
	}
	return dir
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// A successful update of a service puts it in a known good state, so what an
// earlier failed rollback of it kept is obsolete -- whether or not this
// update was verified, and whether or not the service still has
// duva.snapshot.files. A snapshot still being written is the startup
// sweep's, and another service's is not this update's business.
func TestV5AKeptSnapshotIsDeletedByTheNextSuccessfulUpdate(t *testing.T) {
	for name, labels := range map[string]map[string]string{
		"verified":     {labelSnapshotFiles: "/data"},
		"not verified": nil,
	} {
		t.Run(name, func(t *testing.T) {
			w := newGuardWorld(t, labels)
			kept := w.keep("app", "20261201T100000Z-0123456789ab")
			partial := w.keep("app", partialMark+"20261219T095900Z")
			other := w.keep("other", "20261201T100000Z-0123456789ab")

			status, reason, lines := w.run()
			if status != update.Completed {
				t.Fatalf("status = %s %q\n%v", status, reason, lines)
			}
			if exists(kept) {
				t.Errorf("the kept snapshot outlived a successful update:\n%v", lines)
			}
			if !exists(partial) {
				t.Error("a snapshot still being written was removed")
			}
			if !exists(other) {
				t.Error("another service's kept snapshot was removed")
			}
		})
	}
}

// Only success clears it: a rollback is not a known good state of the new
// version, and what the operator was left to look at stays.
func TestV5AKeptSnapshotSurvivesARolledBackUpdate(t *testing.T) {
	w := newGuardWorld(t, map[string]string{labelSnapshotFiles: "/data"})
	w.newStates = []dockerapi.State{{Running: true, Health: "unhealthy", StartedAt: "t0"}}
	kept := w.keep("app", "20261201T100000Z-0123456789ab")
	if status, reason, _ := w.run(); status != update.RolledBack {
		t.Fatalf("status = %s %q", status, reason)
	}
	if !exists(kept) {
		t.Error("the kept snapshot was removed by a rolled-back update")
	}
}

// Without a /snapshots mount there is nothing duva keeps, so nothing to clear.
func TestV5NoSnapshotsMountClearsNothing(t *testing.T) {
	w := newGuardWorld(t, nil)
	w.bind = ""
	kept := w.keep("app", "20261201T100000Z-0123456789ab")
	if status, reason, _ := w.run(); status != update.Completed {
		t.Fatalf("status = %s %q", status, reason)
	}
	if !exists(kept) {
		t.Error("removed a snapshot with no /snapshots mount")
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
	removePartials(root)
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
