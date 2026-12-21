package updater

import (
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/Miista/homebrew-docker-pin/compose"
	"github.com/Miista/homebrew-docker-pin/dockerapi"
	"github.com/Miista/homebrew-docker-pin/duva-v5/internal/settings"
	"github.com/Miista/homebrew-docker-pin/duva-v5/internal/update"
	"github.com/Miista/homebrew-docker-pin/internal/pin"
)

// Applying is five steps: pull the image, write the digest into the compose
// file, recreate the container, commit, push.
//
// There is no rollback. Not as an omission -- as the design.
//
// Once a recreate has been attempted, this process cannot know what state the
// container is in. Recreating stops and removes the old container before
// creating the replacement, so a single error covers four different worlds:
// the old one still running, the old one stopped but present, nothing at all,
// or a new container that exists and would not start. Undoing the file is
// right in the first two and actively wrong in the last two, where it would
// make the file disagree with the container that actually exists.
//
// An earlier version did restore the pin on a failed recreate, under the
// claim "the container refused the new image". That described only the
// last of those four, and was the case the restore suited least.
//
// So the file is left saying what was decided, the repository is left dirty,
// and the reason says so. IsClean then refuses the next apply until a person
// looks -- which is the same handling every failure after the container
// already gets, and the only one that does not assert something unverified.
// Watchtower reaches the same answer from the other side: it has no file to
// put back and still accepts an outage on failure rather than undoing.
//
// The seams -- docker, git -- are struct fields so tests can fake them. What
// they cannot fake is whether the container really ends up running the image
// that was pinned, which is what an integration suite is for.

// Docker is the docker access applying needs.
type Docker struct {
	Pull      func(ref string) error
	GetDigest func(ref string) (string, error)
	Recreate  func(composeFile, service string) error
	// Exists reports whether the service has a container to replace, without
	// touching it. Nil skips the check.
	Exists        func(service string) error
	ContainerName func(service string) string
	// Blocked reports whether a release is on the blocklist, by image and
	// index digest, and why. Asked after the pull: a version change's digest
	// is not known until then. Nil blocks nothing.
	Blocked func(image, digest string) (reason string, blocked bool)

	// Replace is Recreate, reporting the image the old container ran and the
	// one its replacement runs, by id. Used instead of Recreate when set, so
	// the image that no longer runs can be removed afterwards.
	Replace func(composeFile, service string) (oldImage, newImage string, err error)
	// RemoveImage removes an image by id, unforced. Nil removes nothing.
	RemoveImage func(id string) error
	// RepoImages lists the ids of a repository's local images, and
	// UsedImages the ids of the images any container uses, for the sweep
	// after a successful update. Either nil sweeps nothing.
	RepoImages func(repo string) ([]string, error)
	UsedImages func() (map[string]bool, error)
	// Verify is what verifying an update and undoing it needs (guard.go).
	// Nil verifies nothing.
	Verify *Verify
}

// Git is the git access applying needs.
type Git struct {
	Add         func(dir, file string) error
	Commit      func(dir, file, message string) error
	PullRebase  func(dir string) error
	RebaseAbort func(dir string) error
	Push        func(dir string) error
	// IsClean reports whether one file has no uncommitted change. Only the
	// file being rewritten: an edit somewhere else in the repository is
	// somebody's, and is neither committed with this nor in its way.
	IsClean func(dir, file string) (bool, error)
	// ServiceUntouched and CommitPin let a service be updated in a file that
	// has an edit to some other service. The first says whether the edit
	// leaves this service alone (its image line, the rest of its block, and
	// the files it reads), and what is wrong if not; the second commits only
	// the new image line, built from HEAD. Both nil: a dirty file is refused
	// whole.
	ServiceUntouched func(dir, file, service string) (ok bool, why string, err error)
	CommitPin        func(dir, file, service, newRaw, message string) error
}

var realDocker = Docker{
	Pull:          dockerapi.Pull,
	GetDigest:     dockerapi.Digest,
	Recreate:      dockerapi.Recreate,
	Exists:        dockerapi.Exists,
	ContainerName: dockerapi.ContainerName,
}

var realGit = Git{
	Add: func(dir, file string) error { return runGit(gitCmd(dir, "add", file)) },
	Commit: func(dir, file, message string) error {
		// No -c identity. The repository being committed to is bind-mounted
		// in, and its .git/config comes with it -- so whatever identity the
		// repository already uses is the one it gets, which is the right
		// answer and not this program's to overrule.
		//
		// A repository with no identity configured anywhere will fail the
		// commit and say so, which is a better outcome than every commit
		// being authored by a name nobody recognises.
		//
		// Only the file: `-- <file>` commits that path whatever else a person
		// has staged, so their half-finished work is not swept into this.
		return runGit(gitCmd(dir, "commit", "-m", message, "--", file))
	},
	PullRebase:  pullRebase,
	RebaseAbort: func(dir string) error { return runGit(gitCmd(dir, "rebase", "--abort")) },
	Push:        func(dir string) error { return runGit(gitCmd(dir, "push")) },

	ServiceUntouched: serviceUntouched,
	CommitPin:        commitPinOnly,

	IsClean: func(dir, file string) (bool, error) {
		cmd := gitCmd(dir, "status", "--porcelain", "--", file)
		var stderr strings.Builder
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			if isRepoBusy(stderr.String()) {
				return false, errRepoBusy
			}
			return false, fmt.Errorf("%w: %s", err, strings.TrimSpace(stderr.String()))
		}
		return strings.TrimSpace(string(out)) == "", nil
	},
}

// errRepoBusy is git declining to answer because the index is locked. Not a
// failure: someone is committing, and the next attempt will find it quiet.
var errRepoBusy = errors.New("the repository is busy")

func isRepoBusy(stderr string) bool {
	return strings.Contains(stderr, "index.lock") ||
		strings.Contains(stderr, "Another git process seems to be running")
}

func gitCmd(dir string, args ...string) *exec.Cmd {
	// The compose directory is a mounted volume, so its files belong to
	// whoever owns them on the host rather than to the user this runs as.
	//
	// Housekeeping in the foreground. After a commit, pull or rebase git starts
	// `git maintenance run --auto --detach`, which forks, leaves its session
	// and is handed to PID 1. In the image that is duva, which waits only for
	// the commands it started, so every commit left a zombie git behind. Not
	// detaching keeps the maintenance inside the command duva waits for.
	// gc.autoDetach is what older git reads instead. Held by
	// TestV5ACommitLeavesNoZombieBehind.
	full := append([]string{"-C", dir, "-c", "safe.directory=" + dir,
		"-c", "maintenance.autoDetach=false", "-c", "gc.autoDetach=false"}, args...)
	return exec.Command("git", full...)
}

// pullRebase brings the repository level with origin before a push, around
// whatever a person has left uncommitted. hemma's deploy does the same.
//
// Edits are carried across with --autostash only when origin's new commits
// change none of the same files: then putting them back cannot conflict. When
// one does, nothing is touched and the files are named, because merging
// someone's unfinished edit is not this process's to do.
func pullRebase(dir string) error {
	if err := runGit(gitCmd(dir, "fetch")); err != nil {
		return err
	}
	status, err := gitCmd(dir, "status", "--porcelain").Output()
	if err != nil {
		return err
	}
	args := []string{"pull", "--rebase"}
	if dirty := porcelainPaths(string(status)); len(dirty) > 0 {
		incoming, err := gitCmd(dir, "diff", "--name-only", "HEAD...@{u}").Output()
		if err != nil {
			return err
		}
		if overlap := intersect(dirty, strings.Fields(string(incoming))); len(overlap) > 0 {
			return fmt.Errorf("uncommitted edits to %s, which origin's new commits also change; nothing was pulled",
				strings.Join(overlap, ", "))
		}
		args = append(args, "--autostash")
	}
	return runGit(gitCmd(dir, args...))
}

// porcelainPaths is the paths `git status --porcelain` names, both sides of a
// rename included.
func porcelainPaths(status string) []string {
	var paths []string
	for _, line := range strings.Split(status, "\n") {
		if len(line) < 4 {
			continue
		}
		for _, p := range strings.Split(line[3:], " -> ") {
			paths = append(paths, strings.Trim(p, `"`))
		}
	}
	return paths
}

func intersect(a, b []string) []string {
	in := map[string]bool{}
	for _, x := range b {
		in[x] = true
	}
	var both []string
	for _, x := range a {
		if in[x] {
			both = append(both, x)
		}
	}
	return both
}

func runGit(cmd *exec.Cmd) error {
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// resolveFile is which compose file declares a service, looked up against this
// stage's own project.
//
// A seam, so a test can point it at a temporary project rather than at the
// mount a container would have. The production one is projectFile plus
// compose.ResolveServiceIn.
var resolveFile = func(service string) (string, error) {
	root, err := projectFile()
	if err != nil {
		return "", fmt.Errorf("finding the compose project: %w", err)
	}
	file, err := compose.ResolveServiceIn(root, service)
	if err != nil {
		return "", fmt.Errorf("finding %s: %w", service, err)
	}
	return file, nil
}

// transaction carries out one request.
//
// The signature is the updater contract's, not duva's: what comes in says what
// should become true, and what goes out is a status and a reason. Nothing
// about duva's Finding, its policy, or its queue appears here.
func transaction(req update.Request, step func(string, ...any), d Docker, g Git, push bool, tmpl string) (update.Status, string) {
	// Which file declares this service is answered here, not taken from the
	// request.
	//
	// The queue sends a path, and that path is rooted where the QUEUE mounted
	// the project -- which is not where this stage mounts it, and cannot be:
	// this one holds the repository, at the path the host has, because it
	// commits and because a relative bind it hands the daemon has to resolve
	// there. A path from the other side of that difference means nothing here.
	//
	// The service name does mean the same thing on both sides, and the project
	// is mounted, so the file is a lookup rather than something to be told.
	// `include:` is followed, which is the only reason the file was ever worth
	// carrying: a service can live in one.

	// Refused before anything is touched, for the same reason the queue does
	// not offer it: recreating a stopped container starts it, and a service
	// coming back on its own is not something an image update should do.
	//
	// Checked here as well as in the queue, because the queue's check gates
	// what is OFFERED and this gates what is DONE. An entry queued before the
	// container was stopped, or an approval clicked on a page loaded before
	// it, reaches this point without the queue having asked anything recent.
	if a := applicable(req.Service); !a.Applicable {
		return update.Failed, a.Reason
	}

	file, err := resolveFile(req.Service)
	if err != nil {
		return update.Failed, err.Error()
	}

	dir := dirOf(file)

	// A clean file is a precondition, not a setting: this rewrites and commits
	// it, and doing that on top of someone's half-finished edit is never
	// wanted. Only this file: an edit to another one is not in the way.
	pinApart := false
	if g.IsClean != nil {
		clean, err := g.IsClean(dir, file)
		if errors.Is(err, errRepoBusy) {
			// Not a failure. The queue will be told again and the next
			// attempt finds the repository quiet.
			return update.Deferred, "the repository was busy; will try again"
		}
		if err != nil {
			return update.Failed, fmt.Sprintf("checking the repository: %v", err)
		}
		if !clean && (g.ServiceUntouched == nil || g.CommitPin == nil) {
			return update.Deferred, fmt.Sprintf("%s has uncommitted changes; will try again once they are committed", filepath.Base(file))
		}
		// An edit somewhere else in the file is not in this service's way, and
		// is left exactly as it is: the pin is committed on its own. An edit to
		// the service itself, or to a file it reads, waits. That is asked even
		// when the compose file is clean, because an env_file edit does not
		// make it dirty.
		if g.ServiceUntouched != nil {
			ok, why, err := g.ServiceUntouched(dir, file, req.Service)
			if errors.Is(err, errRepoBusy) {
				return update.Deferred, "the repository was busy; will try again"
			}
			if err != nil {
				return update.Failed, fmt.Sprintf("checking the repository: %v", err)
			}
			if !ok {
				return update.Deferred, fmt.Sprintf("%s has uncommitted changes, and %s %s; will try again once they are committed",
					filepath.Base(file), req.Service, why)
			}
			pinApart = !clean
		}
	}

	ref := candidateRef(req)
	container := req.Service
	if d.ContainerName != nil {
		if name := d.ContainerName(req.Service); name != "" {
			container = name
		}
	}

	// Everything answerable, answered before anything is done.
	//
	// The principle: do not start what cannot finish. Every one of these used
	// to fail *after* a pull, and some after a pin was written -- leaving a
	// compose file claiming an image nothing runs. None of them can be
	// answered by trying and undoing, because undoing is what this design
	// refuses to do once a container is involved.
	//
	// What cannot be pre-checked is the pull and the recreate: pulling is its
	// own test, and whether a container will accept an image is only knowable
	// by giving it one. A failed pull has written nothing. A failed recreate
	// is the one outcome this cannot clean up after, which is why so much is
	// answered here instead.
	if err := precheck(req, file, d, tmpl); err != nil {
		return update.Failed, err.Error()
	}

	// Whether this service asked to be verified, and what to snapshot:
	// read from its running container, like the rest of its policy, and
	// refused here, before the pull, when a label cannot mean what it says.
	var c dockerapi.Container
	var p *plan
	if d.Verify != nil {
		var err error
		if c, err = d.Verify.Inspect(req.Service); err != nil {
			return update.Failed, fmt.Sprintf("reading the container of %s: %v", req.Service, err)
		}
		if p, err = planFor(c); err != nil {
			return update.Failed, err.Error()
		}
		if !c.Running {
			// Never started by an update, so never verified by one.
			p = nil
		}
	}

	// The steps name the act and nothing else. Every one of them used to
	// carry the container and the full pinned line, and a digest is 71
	// characters -- so the panel was mostly a restatement of the row it sits
	// inside, which already says which service and which version. Failures
	// still carry the detail, because there the detail is the explanation.
	//
	// Pull first: the cheapest failure is the one before anything is
	// written.
	step("pulling new image")
	if err := d.Pull(ref); err != nil {
		if rateLimited(err) {
			return update.Deferred, fmt.Sprintf("the registry is rate limiting pulls; will try again: %v", err)
		}
		return update.Failed, fmt.Sprintf("pulling %s: %v", ref, err)
	}

	// The blocklist, now that the digest is known. A digest move carried its
	// digest from the start; a version change's is only certain once pulled,
	// and a release blocked after it was queued -- or approved -- must still
	// not go through. Nothing has been written, so refusing touches nothing.
	if d.Blocked != nil {
		digest, err := d.GetDigest(ref)
		if err != nil {
			return update.Failed, fmt.Sprintf("reading what %s pulled as: %v", ref, err)
		}
		if reason, blocked := d.Blocked(req.Image, digest); blocked {
			step("%s is blocked: %s", displayOf(digest), reason)
			return update.Blocked, reason
		}
	}

	if p != nil {
		return guarded(req, step, d, g, push, tmpl, file, dir, pinApart, c, p)
	}

	// pin.Compute derives the tag by stripping the base image from the ref it
	// is given, so it is handed the tag form -- `image:tag` -- whatever was
	// pulled. For a digest move that tag is unchanged and the digest is what
	// moved; for a version change the tag is the new one. Either way the
	// digest comes from the image that was just pulled.
	out, err := writePin(req, file, req.Image+":"+req.Tag, d)
	if err != nil {
		return update.Failed, fmt.Sprintf("writing the pin: %v", err)
	}
	if !out.Changed {
		// The file already says what was asked for. Under a protocol that
		// re-notifies until something is done, this is how being told twice
		// produces one commit rather than two.
		step("already pinned, nothing to do")
		return update.Completed, ""
	}
	step("pinning image")

	step("recreating")
	var oldImage, newImage string
	replace := func() error { return d.Recreate(file, req.Service) }
	if d.Replace != nil {
		replace = func() (err error) {
			oldImage, newImage, err = d.Replace(file, req.Service)
			return err
		}
	}
	if err := replace(); err != nil {
		// Left as it is, deliberately. See the note at the top of this file:
		// what happened to the container is not knowable from here, so the
		// file is not touched and the state is handed to a person instead.
		reason := fmt.Sprintf("recreating %s: %v"+
			" — the compose file still records %s and the repository is now dirty,"+
			" so no further update can be applied on this host until that is resolved."+
			" Check whether %s is running before deciding which way to resolve it",
			container, err, out.NewRaw, container)
		step("%s", reason)
		return update.Failed, reason
	}

	// From here the update is true whatever else happens: the container is
	// running the new image, and the rest is record-keeping -- the commit,
	// then the cleanup after it. With no verification the outcome was
	// settled by the recreate, so the repository's older images are swept,
	// keeping this one and the one it replaced.
	status, reason := record(req, step, g, push, tmpl, dir, file, out, pinApart)
	settle(step, d, nil, req.Image, oldImage, newImage)
	if d.Verify != nil {
		pruneKept(step, d.Verify, c.Project, req.Service)
	}
	return status, reason
}

// record commits and pushes an update that is live: the container runs the
// new image. Every outcome is Completed, with a reason when something here
// did not finish.
func record(req update.Request, step func(string, ...any), g Git, push bool, tmpl, dir, file string,
	out pin.Outcome, pinApart bool) (update.Status, string) {
	// From and To are tags for a version change and digests for a digest move
	// -- see the contract. Split here so a template can say "1.0 -> 1.1"
	// without the digest fields lying about it, and so a digest move reads as
	// the same tag rather than as a version that did not change.
	fields := commitFields{
		Host:       settings.HostName(),
		Container:  req.Service,
		Image:      req.Image,
		OldVersion: req.Tag,
		NewVersion: req.Tag,
	}
	if isDigest(req.From) || isDigest(req.To) {
		fields.OldDigest, fields.NewDigest = displayOf(req.From), displayOf(req.To)
	} else {
		fields.OldVersion, fields.NewVersion = req.From, req.To
		fields.NewDigest = displayOf(req.Digest)
	}
	msg, err := commitSubject(tmpl, fields)
	if err != nil {
		// Completed with a reason, never a bare Completed: the container is
		// running the new image, so the update is true -- but the record of it
		// was not written, and that must reach a log rather than only a stream
		// somebody had to be watching.
		return done(step, "the change is live but the commit message could not be built: %v", err)
	}
	step("committing")
	// With somebody else's edit in the file the commit is built from HEAD and
	// holds the pin alone, so there is nothing to stage: the real index is not
	// what it commits.
	commit := func() error { return g.CommitPin(dir, file, req.Service, out.NewRaw, msg) }
	if !pinApart {
		if err := g.Add(dir, file); err != nil {
			return done(step, "the change is live but could not be staged: %v", err)
		}
		commit = func() error { return g.Commit(dir, file, msg) }
	}
	if err := commit(); errors.Is(err, errIndexBehind) {
		// The commit exists; only the repository's own index is behind it.
		// Not "could not be committed", which would send somebody looking for
		// a commit that is there.
		return done(step, "%v -- run `git reset -- <file>` once nothing else is using the repository", err)
	} else if err != nil {
		// Not undone, and deliberately not tidied either.
		//
		// The container is running the new image, so a rollback would tear
		// down a healthy service over a commit message. But unstaging does not
		// help either, and an earlier version of this did it: `git restore
		// --staged` turns "M " into " M", which `git status --porcelain` still
		// reports, so IsClean still refuses and the next apply of this
		// service is blocked exactly as before. It moved the problem from the
		// index to the worktree and read like a safeguard.
		//
		// The repository *is* dirty, and correctly so: the compose file records
		// an update nobody committed. The next apply refusing is right. What
		// matters is that this is loud enough for a person to see it, because
		// only a person can resolve it.
		return done(step, "the change is live but could not be committed: %v"+
			" — the compose file records it and the repository is now dirty,"+
			" so no further update can be applied on this host until that is resolved", err)
	}

	if push {
		step("pushing")
		if err := g.PullRebase(dir); err != nil {
			// A rebase that conflicts is never this process's to resolve.
			if g.RebaseAbort != nil {
				g.RebaseAbort(dir)
			}
			return done(step, "committed locally, but could not rebase before pushing: %v", err)
		}
		if err := g.Push(dir); err != nil {
			// A commit that did not reach the remote rides along with the next
			// push. Worth saying, not worth failing over -- but said with a
			// reason, so it reaches the log and not only the stream.
			return done(step, "committed locally but not pushed: %v", err)
		}
	}
	return update.Completed, ""
}

// writePin rewrites the image line.
//
// pin.Compute does the work, so the updater and `docker pin` cannot disagree
// about what a pinned line looks like -- which is the reason that package
// exists at all.
//
// It used to also return the line as it stood before, for the rollback. There
// is no rollback, so there is nothing to hold it for.
func writePin(req update.Request, file, tagRef string, d Docker) (out pin.Outcome, err error) {
	out, err = computePin(req, file, tagRef, d)
	if err != nil {
		return pin.Outcome{}, err
	}
	if !out.Changed {
		return out, nil
	}
	if err := pin.Apply(file, req.Service, out); err != nil {
		return pin.Outcome{}, err
	}
	return out, nil
}

// computePin is what writePin would write, without writing it.
func computePin(req update.Request, file, tagRef string, d Docker) (pin.Outcome, error) {
	// The digest of what was pulled, not of the tag: a digest move pulled a
	// specific digest, and asking about the tag again could answer with
	// whatever it points at now rather than what was decided about.
	getDigest := d.GetDigest
	if req.Digest != "" {
		getDigest = func(string) (string, error) { return req.Digest, nil }
	}
	out, err := pin.Compute(file, req.Service, tagRef, pin.Docker{
		GetDigest: getDigest,
		Pull:      d.Pull,
	})
	if err != nil {
		return pin.Outcome{}, err
	}
	if out.Built {
		// A locally built image has no registry digest, so pinning it would
		// write a reference no other host can pull.
		return pin.Outcome{}, fmt.Errorf("%s is built locally, so there is nothing to pin", req.Service)
	}
	return out, nil
}

// candidateRef is what to pull.
//
// A version change pulls the tag; a digest move pulls the digest, because the
// tag has not changed and pulling it again would fetch whatever it points at
// now rather than what was decided about.
func candidateRef(req update.Request) string {
	if req.Digest != "" {
		return req.Image + "@" + req.Digest
	}
	return req.Image + ":" + req.Tag
}

// rateLimited reports whether a pull failed because the registry was rate
// limiting, which says nothing about the image and passes on its own.
//
// It matches text because there is nothing else to match. The daemon answers
// a registry's 429 with a 500, the same status it gives "denied" and a host
// that does not resolve, and both of those are worth telling someone about
// rather than retrying forever. What it keeps is the registry's message:
// ghcr's "retry-after: ..., allowed: 44000/minute", Docker Hub's
// "toomanyrequests: ...".
func rateLimited(err error) bool {
	msg := strings.ToLower(err.Error())
	for _, s := range []string{"toomanyrequests", "too many requests", "retry-after"} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return false
}

// displayOf shortens a digest for a commit subject. Seventy-one characters of
// hex tells a reader nothing the first twelve do not.
func displayOf(s string) string {
	if strings.HasPrefix(s, "sha256:") && len(s) > 19 {
		return s[:19]
	}
	return s
}

func dirOf(composeFile string) string { return filepath.Dir(composeFile) }

// isDigest says whether a reference is a digest rather than a tag.
func isDigest(s string) bool { return strings.HasPrefix(s, "sha256:") }

// done reports work that finished with the container running the new image
// but something after it unfinished.
//
// Completed, because the update is true: the host is running what was asked
// for, and no amount of bookkeeping trouble makes that untrue. With a reason,
// because "completed" alone is what let a staged, uncommitted change sit
// unnoticed -- the reason goes into the terminal line, which the queue
// relays and the updater logs.
//
// Said once here rather than at each call site, so a new step after the
// container cannot quietly return a bare Completed.
func done(step func(string, ...any), format string, args ...any) (update.Status, string) {
	reason := fmt.Sprintf(format, args...)
	step("%s", reason)
	return update.Completed, reason
}

// precheck answers everything that can be answered before anything is done.
//
// Ordered cheapest-and-most-likely first, and every failure is reported with
// nothing yet changed -- which is the whole point. A refusal here is a queue
// entry that stays queued and a person who can fix the cause; a failure two
// steps later is a compose file recording an image that nothing runs.
//
// The compose file is checked by computing the pin rather than writing it:
// pin.Compute is the same function the write uses, so a file it cannot parse,
// a service it cannot find, or an image line it cannot rewrite is discovered
// here rather than after a pull.
func precheck(req update.Request, file string, d Docker, tmpl string) error {
	// Is there a container to replace? A service in the compose file with
	// nothing running is the failure that leaves a pin claiming an image that
	// does not run anywhere.
	if d.Exists != nil {
		if err := d.Exists(req.Service); err != nil {
			return fmt.Errorf("%s has no container to replace: %w", req.Service, err)
		}
	}

	// Would the write succeed? Asked by doing the write's own computation,
	// not by reimplementing its checks.
	//
	// pin.Compute is exactly what `docker pin --dry-run` runs: it is the half
	// of the write that decides what the line should become, and pin.Apply is
	// the half that writes it. So everything the real write would refuse --
	// a built image whose digest is local to this daemon, a file it cannot
	// parse, an image line it cannot rewrite, a digest already there that is
	// malformed -- is refused here, with nothing yet done.
	//
	// An earlier version of this hand-rolled IsBuilt and HasUnexpandedVariable
	// beside it, which was a second implementation of a question this already
	// answers, and one that would drift.
	//
	// The digest is the one the queue decided on rather than the daemon's,
	// so this needs no pull: the point is to answer before pulling. For a
	// version change the queue has no digest yet, and the only honest answer
	// is a placeholder -- everything except the digest itself is still checked,
	// which is everything that can fail before the pull.

	// An unexpanded variable is the one question the engine does not answer.
	// Every caller checks it around Compute rather than inside it -- `docker
	// pin`, duva, the queue and the watcher all do -- because `${TAG}` is a
	// compose-file question, not a pinning one. Left to Compute it would be
	// pulled as a literal and fail at the registry, describing a tag nobody
	// wrote. Checked first because it is the cheapest and reads the same file.
	if raw, err := compose.RawImage(file, req.Service); err == nil &&
		compose.HasUnexpandedVariable(raw) {
		return fmt.Errorf(
			"%s in %s still has an unexpanded variable (%s), so there is nothing to pin",
			req.Service, file, raw)
	}

	probeDigest := req.Digest
	if probeDigest == "" {
		probeDigest = "sha256:" + strings.Repeat("0", 64)
	}
	out, err := pin.Compute(file, req.Service, req.Image+":"+req.Tag, pin.Docker{
		GetDigest: func(string) (string, error) { return probeDigest, nil },
		Pull:      func(string) error { return nil }, // not reached: the digest is given
	})
	if err != nil {
		return fmt.Errorf("%s cannot be pinned in %s: %w", req.Service, file, err)
	}
	// Built is not an error from Compute -- it is a successful outcome saying
	// there is nothing to pin, which the caller is expected to act on. Checked
	// here rather than only in writePin, where it would be found after a pull.
	//
	// It does reach here: the watcher and the queue both skip unexpanded
	// variables, but neither looks at `build:`, so a service carrying both a
	// `build:` and a pinned `image:` arrives with nothing having filtered it.
	// Its digest is local to this daemon, so pinning one would write a
	// reference no other host could pull, into a file that is committed.
	if out.Built {
		return fmt.Errorf("%s is built locally (build:), so its digest is local to this "+
			"daemon and no other host could pull what would be written", req.Service)
	}

	// Would the commit be accepted? The same question readiness asks, asked
	// again with this service's real values -- readiness uses a representative
	// message, and a template that renders differently for a real service
	// would otherwise be found out after the container was replaced.
	if err := checkMessageAccepted(dirOf(file), tmpl); err != nil {
		return err
	}
	return nil
}
