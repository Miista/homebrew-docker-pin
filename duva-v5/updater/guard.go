package updater

import (
	"errors"
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/Miista/homebrew-docker-pin/compose"
	"github.com/Miista/homebrew-docker-pin/dockerapi"
	"github.com/Miista/homebrew-docker-pin/duva-v5/internal/update"
	"github.com/Miista/homebrew-docker-pin/internal/pin"
)

// Verifying an update, and undoing one that fails. See
// docs/duva-v5-snapshot-verify.md.
//
// The rest of this package's "no rollback" is about a failed *recreate*, where
// one error covers worlds this cannot tell apart. This is the other case: the
// replacement was created and started, and its own healthcheck then says it
// does not work. duva holds the old container's configuration and its image,
// so going back is a known step, not a guess. Only for a service that opts in
// with a snapshot label (and has a healthcheck to be judged by); every other
// service, a healthcheck or not, is applied exactly as before.

// The labels a service opts into snapshots and a verify window with.
const (
	labelSnapshotFiles   = "duva.snapshot.files"
	labelSnapshotTake    = "duva.snapshot.take"
	labelSnapshotRestore = "duva.snapshot.restore"
	labelVerifyWindow    = "duva.verify.window"
)

// renamedLabels are names the commands had in the design, before any duva
// read them, refused so that one written from it is not silently ignored.
var renamedLabels = map[string]string{
	"duva.snapshot.cmd": labelSnapshotTake,
	"duva.restore.cmd":  labelSnapshotRestore,
}

// cmdDir is where a command snapshot keeps what its commands write, under
// the snapshot, and where they see it.
const (
	cmdDir         = "cmd"
	cmdMount       = "/snapshot"
	commandTimeout = 10 * time.Minute
)

// defaultVerifyWindow is how long a replacement must stay healthy when its
// service does not say.
const defaultVerifyWindow = 5 * time.Minute

// reachGrace is added to what the healthcheck itself needs to first report:
// start_period + interval × retries is when the daemon would call it
// unhealthy, and a minute more is for a slow start that is still a start.
const reachGrace = time.Minute

// progressEvery is how often the stream says how long the replacement has
// been healthy.
const progressEvery = 30 * time.Second

// Verify is what verifying an update and undoing it needs. A Docker with none
// verifies nothing, which is how duva's own container is replaced (the
// self-update helper is given none) and how the fakes of every test written
// before this existed still run.
type Verify struct {
	// Inspect reads the service's container before anything is done.
	Inspect func(service string) (dockerapi.Container, error)
	// The replacement in steps, because something happens between them.
	Stop, Remove, Start func(id string) error
	Create              func(c dockerapi.Container, image string) (string, error)
	State               func(id string) (dockerapi.State, error)
	// EnsureImage is for the previous image, pulled by digest if it was
	// pruned in the meantime.
	EnsureImage func(ref string) error
	// Command runs a label's command line through `sh -c` in a helper
	// container made from duva's own image, as root, with the mounts of the
	// container id, and the snapshot's cmd/ directory (rel, under the
	// snapshot root bind) at /snapshot. A non-zero exit, or running past
	// commandTimeout, is an error.
	Command func(id, command, bind, rel string) error
	// HelperImage is the image helpers run, by id, for the manifest.
	HelperImage func() (string, error)

	// Snapshots is where the snapshot directory is in this process, and
	// SnapshotsBind is how a helper container binds it ("" when duva has no
	// such mount). Free is how much room it has.
	Snapshots     string
	SnapshotsBind func() (string, error)
	Free          func(dir string) (uint64, error)
	// Measure, Archive and Restore copy a container's files, through a
	// helper: the size of each path, a tar of them written to archive (a
	// path under the snapshot directory), and that tar put back over a
	// container's mounts.
	Measure func(id string, paths []string) (map[string]int64, error)
	Archive func(id string, paths []string, bind, archive string) error
	Restore func(id string, paths []string, bind, archive string) error
	// Purge removes a snapshot this process cannot: a command running as
	// root can leave directories only root may empty. Nil: none.
	Purge func(bind, rel string) error

	// Now, Sleep and Poll are the verification's clock.
	Now   func() time.Time
	Sleep func(time.Duration)
	Poll  time.Duration
}

func (v *Verify) now() time.Time {
	if v.Now != nil {
		return v.Now()
	}
	return time.Now()
}

func (v *Verify) sleep() {
	d := v.Poll
	if d == 0 {
		d = 2 * time.Second
	}
	if v.Sleep != nil {
		v.Sleep(d)
		return
	}
	time.Sleep(d)
}

// plan is what a service asked for: how its update is verified, and what is
// snapshotted first.
type plan struct {
	health      dockerapi.Healthcheck
	window      time.Duration
	files       []string
	snapshotCmd string // duva.snapshot.take
	restoreCmd  string // duva.snapshot.restore
}

func (p *plan) snapshots() bool { return len(p.files) > 0 || p.snapshotCmd != "" }

// planFor reads a container's healthcheck and duva.snapshot.* labels. Nil
// with no error is a service that asked for nothing: it is applied as it
// always was.
//
// A service is verified if and only if it asks for a snapshot
// (duva.snapshot.files or duva.snapshot.take). A healthcheck alone opts into
// nothing: most come with the image, nobody chose them as a verdict on an
// update, and dozens of services on these hosts have one.
//
// A label that would do nothing, or something other than what was written,
// is refused by name rather than ignored: a take command nothing can restore
// from, a restore command or verify window with no snapshot, a path that is
// under none of the container's mounts (a typo would snapshot nothing and
// restore nothing, silently), a snapshot asked for on a service with no
// healthcheck, which could never be verified and so never restored, and the
// commands' names from the design.
func planFor(c dockerapi.Container) (*plan, error) {
	l := c.Labels
	set := func(k string) bool { return strings.TrimSpace(l[k]) != "" }
	for old, now := range renamedLabels {
		if set(old) {
			return nil, fmt.Errorf("%s is not supported; it is %s now", old, now)
		}
	}
	if set(labelSnapshotFiles) && (set(labelSnapshotTake) || set(labelSnapshotRestore)) {
		return nil, fmt.Errorf("%s and %s/%s are both set on %s: a service is snapshotted one way; "+
			"pick one -- a command can copy files itself", labelSnapshotFiles, labelSnapshotTake, labelSnapshotRestore, c.Name)
	}
	if !set(labelSnapshotFiles) && !set(labelSnapshotTake) {
		for _, k := range []string{labelSnapshotRestore, labelVerifyWindow} {
			if set(k) {
				return nil, fmt.Errorf("%s is set on %s without %s or %s: an update is verified, and so "+
					"restored, only for a service that is snapshotted; add one or remove %s",
					k, c.Name, labelSnapshotFiles, labelSnapshotTake, k)
			}
		}
		return nil, nil
	}
	if c.Health == nil {
		return nil, fmt.Errorf("%s asks for a snapshot, but it has no healthcheck: an update is verified by the "+
			"container's own healthcheck, so without one nothing would ever be checked or restored; "+
			"add a healthcheck or remove the snapshot label", c.Name)
	}

	p := &plan{
		health:      *c.Health,
		window:      defaultVerifyWindow,
		snapshotCmd: strings.TrimSpace(l[labelSnapshotTake]),
		restoreCmd:  strings.TrimSpace(l[labelSnapshotRestore]),
	}
	if raw := strings.TrimSpace(l[labelVerifyWindow]); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil || d <= 0 {
			return nil, fmt.Errorf("%s %q is not a Go duration above zero, such as 5m", labelVerifyWindow, raw)
		}
		p.window = d
	}
	switch {
	case p.snapshotCmd != "" && p.restoreCmd == "":
		return nil, fmt.Errorf("%s is set without %s: a snapshot nothing can restore from is not one; "+
			"add %s or remove %s", labelSnapshotTake, labelSnapshotRestore, labelSnapshotRestore, labelSnapshotTake)
	case p.restoreCmd != "" && p.snapshotCmd == "":
		return nil, fmt.Errorf("%s is set without %s: there would be nothing to restore; "+
			"add %s or remove %s", labelSnapshotRestore, labelSnapshotTake, labelSnapshotTake, labelSnapshotRestore)
	}
	for _, raw := range strings.Split(l[labelSnapshotFiles], ",") {
		p0 := strings.TrimSpace(raw)
		if p0 == "" {
			continue
		}
		if !strings.HasPrefix(p0, "/") {
			return nil, fmt.Errorf("%s: %q is not an absolute path in the container", labelSnapshotFiles, p0)
		}
		clean := path.Clean(p0)
		if mountOf(c.Mounts, clean) == nil {
			return nil, fmt.Errorf("%s: %s is not under any of %s's mounts, so there is nothing there to "+
				"keep -- a snapshot of it would be empty and a restore would do nothing", labelSnapshotFiles, clean, c.Name)
		}
		p.files = append(p.files, clean)
	}
	return p, nil
}

// mountOf is the mount a container path is on: the deepest one at or above it.
func mountOf(mounts []dockerapi.Mount, p string) *dockerapi.Mount {
	var best *dockerapi.Mount
	for i, m := range mounts {
		if m.Type == "tmpfs" || m.Destination == "" {
			continue
		}
		if p == m.Destination || strings.HasPrefix(p, strings.TrimSuffix(m.Destination, "/")+"/") {
			if best == nil || len(m.Destination) > len(best.Destination) {
				best = &mounts[i]
			}
		}
	}
	return best
}

// guarded is the apply for a service with a healthcheck: from the pin onward,
// the same as the plain one, with a snapshot before it, the recreate in
// steps, a verification after it, and a rollback when that fails. Called
// after the pull and the blocklist, which are the same for both.
func guarded(req update.Request, step func(string, ...any), d Docker, g Git, push bool, tmpl,
	file, dir string, pinApart bool, c dockerapi.Container, p *plan) (update.Status, string) {
	v := d.Verify

	// Computed, not written: a snapshot is taken before the pin is written,
	// and none is wanted for an update that turns out to be nothing.
	out, err := computePin(req, file, req.Image+":"+req.Tag, d)
	if err != nil {
		return update.Failed, fmt.Sprintf("writing the pin: %v", err)
	}
	if !out.Changed {
		step("already pinned, nothing to do")
		return update.Completed, ""
	}

	var snap *snapshot
	if p.snapshots() {
		var status update.Status
		var reason string
		if snap, status, reason = begin(step, v, req, c, p, out); snap == nil {
			return status, reason
		}
	}

	if err := pin.Apply(file, req.Service, out); err != nil {
		snap.discard()
		return update.Failed, fmt.Sprintf("writing the pin: %v", err)
	}
	step("pinning image")

	step("recreating")
	if err := v.Stop(c.ID); err != nil {
		snap.discard()
		reason := fmt.Sprintf("recreating %s: stopping it: %v"+
			" — the compose file still records %s and the repository is now dirty,"+
			" so no further update can be applied to %s until that is resolved."+
			" Check whether %s is running before deciding which way to resolve it",
			c.Name, err, out.NewRaw, req.Service, c.Name)
		step("%s", reason)
		return update.Failed, reason
	}

	// Between the stop and the remove: the container is not running, so its
	// files are consistent, and it still exists, so a helper can mount
	// exactly what it mounts.
	if snap != nil {
		if len(p.files) > 0 {
			step("snapshotting %s", strings.Join(p.files, ", "))
		}
		if p.snapshotCmd != "" {
			step("snapshotting with %s", labelSnapshotTake)
		}
		if err := snap.finish(v, c, p); err != nil {
			snap.discard()
			return putBack(step, v, file, req, c, out, update.Held,
				fmt.Sprintf("the snapshot of %s could not be taken, so nothing was changed: %v", req.Service, err))
		}
	}

	if err := v.Remove(c.ID); err != nil {
		snap.remove()
		return putBack(step, v, file, req, c, out, update.Failed,
			fmt.Sprintf("removing the old %s failed, so nothing was changed: %v", c.Name, err))
	}
	newID, err := v.Create(c, out.NewRaw)
	if err != nil {
		return rollback(step, d, file, req, c, p, snap, out, "", fmt.Sprintf("the replacement could not be created: %v", err))
	}
	if err := v.Start(newID); err != nil {
		return rollback(step, d, file, req, c, p, snap, out, newID, fmt.Sprintf("the replacement would not start: %v", err))
	}

	if why, ok := watch(step, v, newID, p.health, p.window); !ok {
		return rollback(step, d, file, req, c, p, snap, out, newID, why)
	}

	// Passed: the new version is what runs. Commit, then clean up after it.
	newImage := imageRun(v, newID)
	status, reason := record(req, step, g, push, tmpl, dir, file, out, pinApart)
	cleanup(step, d, snap, c.ImageID, newImage)
	return status, reason
}

// imageRun is the image a container runs, by id, or "" if it cannot be read.
func imageRun(v *Verify, id string) string {
	st, err := v.State(id)
	if err != nil {
		return ""
	}
	return st.ImageID
}

// cleanup removes what the host no longer needs, once it is settled which
// version runs: the snapshot, whose lifetime was this update, and the image
// that no longer runs (gone; kept is the one that does).
//
// Best effort. The update, or its rollback, has already happened, so a
// failure here is said on the stream and changes nothing about how it ended.
// The image is removed by id and never forced: the daemon refuses one that
// another container uses or that carries another tag, which keeps any image
// duva did not put there safe. Nothing is removed when the two ids are the
// same: a digest move can resolve to the same image on this architecture.
func cleanup(step func(string, ...any), d Docker, snap *snapshot, gone, kept string) {
	if snap != nil {
		if err := snap.remove(); err != nil {
			step("cleaning up: the snapshot could not be removed: %v", err)
		}
	}
	if d.RemoveImage == nil || gone == "" || gone == kept {
		return
	}
	step("cleaning up: removing the image that no longer runs")
	if err := d.RemoveImage(gone); err != nil {
		step("cleaning up: %s was not removed: %v", displayOf(gone), err)
	}
}

// begin checks, while the old container still runs, that the snapshot can be
// taken: somewhere to keep it, and room for the files. It starts the
// snapshot's directory. Nil with a
// status when the update is not to go ahead; nothing has been changed then.
func begin(step func(string, ...any), v *Verify, req update.Request, c dockerapi.Container, p *plan, out pin.Outcome) (*snapshot, update.Status, string) {
	bind := ""
	if v.SnapshotsBind != nil {
		var err error
		if bind, err = v.SnapshotsBind(); err != nil {
			return nil, update.Failed, fmt.Sprintf("finding where /snapshots is on the host: %v", err)
		}
	}
	if bind == "" {
		return nil, update.Held, fmt.Sprintf("%s asks for a snapshot, and duva has nothing mounted at %s to keep it in; "+
			"mount a directory there and this is tried again", req.Service, v.Snapshots)
	}

	var sizes map[string]int64
	if len(p.files) > 0 {
		step("measuring %s", strings.Join(p.files, ", "))
		var err error
		if sizes, err = v.Measure(c.ID, p.files); err != nil {
			return nil, update.Failed, fmt.Sprintf("measuring %s: %v", strings.Join(p.files, ", "), err)
		}
		var total int64
		for _, n := range sizes {
			total += n
		}
		need := uint64(total) + uint64(total)/10
		free, err := v.Free(v.Snapshots)
		if err != nil {
			return nil, update.Failed, fmt.Sprintf("reading the free space on %s: %v", v.Snapshots, err)
		}
		if need > free {
			return nil, update.Held, fmt.Sprintf("not enough space on %s for %s's snapshot: it needs %s (%s and 10%%), and %s is free",
				v.Snapshots, req.Service, humanBytes(need), humanBytes(uint64(total)), humanBytes(free))
		}
	}

	snap, err := newSnapshot(v, bind, req, c, p, out, sizes)
	if err != nil {
		return nil, update.Held, fmt.Sprintf("the snapshot of %s could not be started, so nothing was changed: %v", req.Service, err)
	}
	return snap, "", ""
}

// putBack undoes an update that stopped between the old container's stop and
// its removal: the old container is started again and its pin written back.
// What it returns is the given status, or failed if putting back did not work.
func putBack(step func(string, ...any), v *Verify, file string, req update.Request, c dockerapi.Container,
	out pin.Outcome, status update.Status, reason string) (update.Status, string) {
	if err := v.Start(c.ID); err != nil {
		r := fmt.Sprintf("%s; and starting %s again failed: %v — the compose file still records %s, uncommitted, "+
			"so %s is not updated again until that is resolved", reason, c.Name, err, out.NewRaw, req.Service)
		step("%s", r)
		return update.Failed, r
	}
	if err := compose.PinImage(file, req.Service, out.OldRaw); err != nil {
		r := fmt.Sprintf("%s; %s is running again, but its pin could not be written back: %v", reason, c.Name, err)
		step("%s", r)
		return update.Failed, r
	}
	step("%s", reason)
	return status, reason
}

// watch follows a container's state until it has been healthy for window, and
// says why not when it was not: unhealthy, stopped, restarted, or not healthy
// within what its healthcheck needs to first report. A restart fails it
// whatever caused it -- the restart policy, autoheal, a person: a container
// that did not run the whole time did not pass.
//
// A window of zero is "until it is first healthy".
func watch(step func(string, ...any), v *Verify, id string, h dockerapi.Healthcheck, window time.Duration) (string, bool) {
	within := reach(h)
	began := v.now()
	if window > 0 {
		step("verifying: waiting up to %s for it to be healthy, then %s of staying healthy", short(within), short(window))
	}
	var first *dockerapi.State
	var since time.Time
	said := time.Duration(-1)
	for {
		st, err := v.State(id)
		if err != nil {
			return fmt.Sprintf("reading the state of the replacement: %v", err), false
		}
		if first == nil {
			s := st
			first = &s
		}
		switch {
		case !st.Running:
			return withOutput(fmt.Sprintf("it stopped (exit code %d)", st.ExitCode), st), false
		case st.RestartCount != first.RestartCount || st.StartedAt != first.StartedAt:
			return withOutput("it restarted while it was being verified", st), false
		case st.Health == "unhealthy":
			return withOutput("it is unhealthy", st), false
		case st.Health == "healthy":
			now := v.now()
			if since.IsZero() {
				since = now
			}
			up := now.Sub(since)
			if up >= window {
				if window > 0 {
					step("verifying: healthy for %s of %s", short(window), short(window))
				}
				return "", true
			}
			if at := up.Truncate(progressEvery); at != said {
				said = at
				step("verifying: healthy for %s of %s", short(at), short(window))
			}
		default:
			since = time.Time{}
			if v.now().Sub(began) > within {
				return withOutput(fmt.Sprintf("it was not healthy within %s", short(within)), st), false
			}
		}
		v.sleep()
	}
}

// withOutput adds what the healthcheck last said, on one line.
func withOutput(why string, st dockerapi.State) string {
	out := strings.Join(strings.Fields(st.HealthOutput), " ")
	if out == "" {
		return why
	}
	if len(out) > 300 {
		out = out[:300] + "…"
	}
	return why + "; the healthcheck said: " + out
}

// rollback puts back what the update replaced, in order: the replacement
// gone; a container from the old configuration on the old image, created and
// not started; the snapshot's files, then its restore command, put back onto
// that container's mounts; the container started and healthy; and the old
// pin. Nothing is committed, so the file ends as it was.
//
// When a step fails it stops there: the snapshot is kept, the pin stays
// written and uncommitted -- which blocks this service and no other -- and
// the reason names where the snapshot is.
func rollback(step func(string, ...any), d Docker, file string, req update.Request, c dockerapi.Container,
	p *plan, snap *snapshot, out pin.Outcome, newID, why string) (update.Status, string) {
	v := d.Verify
	step("verification failed: %s", why)
	step("rolling back")
	fail := func(what string, err error) (update.Status, string) {
		kept := "there was no snapshot"
		if snap != nil {
			kept = "the snapshot is kept at " + snap.hostPath()
		}
		reason := fmt.Sprintf("the update failed verification (%s), and rolling it back failed %s: %v"+
			" — %s; the compose file still records %s, uncommitted, so %s is not updated again until that is resolved",
			why, what, err, kept, out.NewRaw, req.Service)
		step("%s", reason)
		return update.Failed, reason
	}

	// Read before the replacement goes: once it is removed nothing says which
	// image it ran.
	newImage := ""
	if newID != "" {
		newImage = imageRun(v, newID)
		if err := v.Stop(newID); err != nil {
			return fail("stopping the replacement", err)
		}
		if err := v.Remove(newID); err != nil {
			return fail("removing the replacement", err)
		}
	}
	// Created and not started: what the snapshot puts back goes onto its
	// mounts before it ever runs on what the failed version left.
	if err := v.EnsureImage(c.Image); err != nil {
		return fail("finding the previous image "+c.Image, err)
	}
	oldID, err := v.Create(c, c.Image)
	if err != nil {
		return fail("creating the previous version", err)
	}
	if snap != nil && len(p.files) > 0 {
		step("restoring %s", strings.Join(p.files, ", "))
		if err := snap.restoreFiles(v, oldID, p); err != nil {
			return fail("restoring "+strings.Join(p.files, ", "), err)
		}
	}
	if snap != nil && p.restoreCmd != "" {
		step("restoring with %s", labelSnapshotRestore)
		if err := snap.command(v, oldID, p.restoreCmd); err != nil {
			return fail("restoring with "+labelSnapshotRestore, err)
		}
	}
	step("starting the previous version")
	if err := v.Start(oldID); err != nil {
		return fail("starting the previous version", err)
	}
	if why, ok := watch(step, v, oldID, p.health, 0); !ok {
		return fail("waiting for the previous version to be healthy", errors.New(why))
	}
	if err := compose.PinImage(file, req.Service, out.OldRaw); err != nil {
		return fail("writing the previous pin back", err)
	}
	step("rolled back to %s", displayOf(compose.DigestOf(out.OldRaw)))
	// The new image no longer runs, and its release is about to be blocked,
	// so nothing pulls it again.
	cleanup(step, d, snap, newImage, c.ImageID)
	return update.RolledBack, why
}

// reach is how long a container's healthcheck needs to first report, and a
// minute more: start_period + interval × retries is when the daemon would
// call it unhealthy.
func reach(h dockerapi.Healthcheck) time.Duration {
	return h.StartPeriod + h.Interval*time.Duration(h.Retries) + reachGrace
}

// short writes a duration the way a person would: 5m, 90s, 1m30s.
func short(d time.Duration) string {
	d = d.Round(time.Second)
	switch {
	case d == 0:
		return "0s"
	case d%time.Hour == 0:
		return fmt.Sprintf("%dh", d/time.Hour)
	case d%time.Minute == 0:
		return fmt.Sprintf("%dm", d/time.Minute)
	}
	return strings.Replace(d.String(), "m0s", "m", 1)
}

func humanBytes(n uint64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := uint64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}
