// Package updater is the contract between a queue and whatever applies its
// decisions.
//
// It holds no implementation. What lives here is the shape of the request, the
// shape of the stream, and the terminal statuses — the whole of what the two
// sides must agree on. The reference updater that pulls an image, rewrites a
// pin, replaces a container and commits is one implementation of it; an updater
// that opens a pull request, or hands the work to Ansible, is another, and the
// queue cannot tell which it has.
//
// That constraint is the point, so it is worth stating what the queue is
// therefore not allowed to know:
//
//   - That applying involves a registry, a container, or git. An updater that
//     opens a pull request touches none of them.
//   - That the compose file ends up saying anything in particular. Completion
//     is the updater having done its job, not the host running a new image —
//     a pull request updater completes when the pull request exists.
//   - Anything about failure beyond that it happened and a reason to show.
//
// Completion is reported through the same stream the UI watches, rather than
// a second endpoint: there is one thing happening, and one place to read about
// it. The queue watches for the terminal line and relays everything else
// verbatim.
//
// # Versioning
//
// Because this is the only thing the two sides share, it is also the only
// thing with a compatibility obligation — which is what lets the queue and
// the updater be released independently rather than in lockstep.
//
// The `/v1` in the endpoint paths is therefore load-bearing rather than
// decorative. Adding a field here is backwards compatible: an older updater
// ignores what it does not recognise, and an older queue ignores what it is
// sent. Renaming or removing one is not, and means a `/v2` served alongside
// `/v1` until both sides have moved.
//
// So: add freely, never rename in place.
package update

import (
	"fmt"
	"strings"
)

// Request is what a queue asks an updater to do.
//
// Deliberately says *what should become true*, not how. Service and File name
// the thing; From and To are what the queue decided. An updater reads these
// and does whatever applying means to it.
type Request struct {
	// Service is the compose service name.
	Service string `json:"service"`
	// File was the compose file the service is declared in. It is gone: the
	// path was rooted where the queue mounted the project, and an updater
	// mounts it somewhere else -- it holds the repository, at the path the
	// host has, because it commits and because a relative bind it hands the
	// daemon has to resolve there. A path across that difference means
	// nothing.
	//
	// An updater answers the question itself, from the service name, which is
	// the same on both sides. That it can is not an assumption: it has the
	// project mounted, since it has to write to it.
	// Image is the base reference, without tag or digest.
	Image string `json:"image"`
	// From and To are the change. For a version change these are tags; for a
	// moving tag whose digest moved they are digests.
	From string `json:"from"`
	To   string `json:"to"`
	// Tag is the tag to follow once this is applied. The tag is an
	// instruction, not a description of what is pinned, so it is carried
	// separately from To: a digest move leaves it alone, a version change
	// sets it.
	Tag string `json:"tag"`
	// Digest is the digest to end up on, when the queue knows it. Empty for
	// a version change, where the updater resolves it by pulling the tag.
	Digest string `json:"digest,omitempty"`
}

// Accepted is what an updater returns when it has taken the work.
type Accepted struct {
	// Stream is where to read progress from, absolute or relative to the
	// updater's base. The queue follows it and does not construct it.
	Stream string `json:"stream"`
}

// Status is how a piece of work ended.
type Status string

const (
	// InProgress: the updater is working. Not a terminal status, and never
	// appears on the wire — it is the absence of a terminal line.
	InProgress Status = "in-progress"
	// Completed: the updater did its job. Not "the host is running the new
	// image": a pull request updater completes when the pull request exists.
	Completed Status = "completed"
	// Failed: it did not, and the reason follows.
	Failed Status = "failed"
	// Deferred: it did nothing, because the precondition for doing it does
	// not hold *yet* -- a repository with uncommitted changes, say. Not a
	// failure: nothing was touched, nobody need be told, and the caller
	// should offer the work again later.
	Deferred Status = "deferred"
	// Blocked: it did nothing, because the release is on the blocklist --
	// announced as bad, by a person. Not a failure and not to be retried:
	// nothing was touched, and the same release will be refused every time
	// until it is unblocked. The reason is the block's.
	Blocked Status = "blocked"
	// RolledBack: it did the work, the result failed its verification, and
	// it was undone -- the previous version is running again and nothing is
	// recorded. The reason says why it failed. The release is bad on this
	// host as far as the updater can tell: the caller blocks it, settles the
	// entry and tells a person.
	RolledBack Status = "rolled_back"
	// Held: it did nothing, because a precondition only a person can fix
	// does not hold -- no room for the snapshot the service asks for, say.
	// Offered again later like Deferred, but unlike Deferred somebody must
	// hear about it, once.
	Held Status = "held"
)

// TerminalPrefix marks the last line of a stream.
//
// A line prefix rather than a typed event or a separate result endpoint,
// because the stream is read by two things with different needs: the queue,
// which must recognise the end, and a person watching the UI, who should see
// something they can read. A prefix satisfies both and costs nothing —
// everything before it is relayed verbatim and the queue does not parse it.
const TerminalPrefix = "status: "

// Terminal renders the last line of a stream.
//
//	status: completed
//	status: failed: the container refused the image
func Terminal(s Status, reason string) string {
	if reason == "" {
		return TerminalPrefix + string(s)
	}
	return fmt.Sprintf("%s%s: %s", TerminalPrefix, s, reason)
}

// ParseTerminal reads a line, reporting whether it ends the stream.
//
// Anything that is not a terminal line is progress, and progress is none of
// the queue's business — so this answers only "is this the end, and how did
// it go".
func ParseTerminal(line string) (s Status, reason string, ok bool) {
	line = strings.TrimRight(line, "\r\n")
	rest, found := strings.CutPrefix(line, TerminalPrefix)
	if !found {
		return "", "", false
	}
	word, reason, _ := strings.Cut(rest, ": ")
	switch Status(word) {
	case Completed, Failed, Deferred, Blocked, RolledBack, Held:
		return Status(word), reason, true
	default:
		// A status nobody defined is not a terminal line. Treating an
		// unrecognised one as the end would let a typo in an updater look like
		// success; leaving it as progress means the queue waits, and its
		// timeout catches it.
		return "", "", false
	}
}

// Readiness is whether an updater would accept work right now, and why not.
//
// Part of the contract because a UI that offers a button for work the updater
// would refuse is worse than one that greys it: the person has already
// decided by the time they find out. The same reasoning as reporting whether
// a queue has an updater at all.
//
// Deliberately not "is the repository clean". That is *this* updater's reason,
// and the contract must not learn it -- an updater that opens a pull request
// has no working tree to be dirty, and one that writes to a config service
// has neither. What every updater can answer is whether it would take work, and
// a sentence a person can read when it would not.
type Readiness struct {
	// Ready is whether work offered now would be attempted.
	Ready bool `json:"ready"`
	// Reason is why not, in words meant for a person. Empty when ready.
	Reason string `json:"reason,omitempty"`
}

// Applicable is whether an updater would act on one service right now.
//
// Readiness asks whether this updater would take work at all; this asks about
// one service. A host can be perfectly ready and still have a service nothing
// should be done to.
//
// Phrased as "would you act on it" rather than "is the container running",
// because the contract must not learn what applying involves. A container is
// this updater's answer -- an updater that opens a pull request has no
// containers, and would answer yes for every service. What every updater can
// say is whether it would act, and a sentence explaining why not.
//
// The case it exists for: a service stopped deliberately. The compose file
// still declares it, so the watcher still checks it and the queue still sizes
// the change -- but a container somebody stopped is not one to update, and an
// update that recreated it would start it again, which is the service coming
// back on its own.
type Applicable struct {
	// Applicable is whether work on this service would be attempted.
	Applicable bool `json:"applicable"`
	// Reason is why not, in words meant for a person. Empty when applicable.
	Reason string `json:"reason,omitempty"`
}
