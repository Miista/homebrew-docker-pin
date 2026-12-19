package gate

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/Miista/homebrew-docker-pin/duva-v5/internal/queue"
	"github.com/Miista/homebrew-docker-pin/duva-v5/internal/update"
)

// stubActor stands in for the updater, answering the same contract the real
// one does in-process: Apply starts work, Watch follows it to its terminal
// line.
type stubActor struct {
	mu sync.Mutex
	// lines are streamed for each apply, with a pause between them so a
	// watcher has a chance to attach mid-flight.
	lines []string
	pause time.Duration
	// applies counts how many were started.
	applies int
	// inFlight is how many are running at once, and peak the most ever.
	inFlight, peak int
}

var _ update.Updater = (*stubActor)(nil)

func (s *stubActor) Apply(context.Context, update.Request) (update.Accepted, error) {
	s.mu.Lock()
	s.applies++
	s.mu.Unlock()
	return update.Accepted{Stream: "/v1/stream/x"}, nil
}

// Watch plays the lines. Overlap is counted only up to the terminal line:
// the applier stops at it, so anything after is not work it is still doing.
func (s *stubActor) Watch(_ context.Context, _ string, tee io.Writer) (update.Status, string, error) {
	s.mu.Lock()
	s.inFlight++
	if s.inFlight > s.peak {
		s.peak = s.inFlight
	}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.inFlight--
		s.mu.Unlock()
	}()

	for _, line := range s.lines {
		if tee != nil {
			fmt.Fprintln(tee, line)
		}
		if status, reason, terminal := update.ParseTerminal(line); terminal {
			return status, reason, nil
		}
		if s.pause > 0 {
			time.Sleep(s.pause)
		}
	}
	return update.Failed, "the stream ended without a status", nil
}

func (s *stubActor) Ready(context.Context) update.Readiness { return update.Readiness{Ready: true} }

func (s *stubActor) Applicable(context.Context, string) update.Applicable {
	return update.Applicable{Applicable: true}
}

func newTestApplier(t *testing.T, s *stubActor) *applier {
	t.Helper()
	return newTestApplierOver(t, s, queue.NewPending())
}

func newTestApplierOver(t *testing.T, s *stubActor, q *queue.Pending) *applier {
	t.Helper()
	// A logger writing nowhere: these tests assert on behaviour, not output.
	return newApplier(s, 10*time.Second, zerolog.Nop(), q)
}

func entryFor(service string) queue.Entry {
	return queue.Entry{Service: service, From: "1.0.0", To: "1.0.1", Tag: "1.0.1"}
}

// waitIdle waits for every apply to finish.
func waitIdle(t *testing.T, a *applier) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		a.watchers.Lock()
		n := len(a.running)
		a.watchers.Unlock()
		if n == 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("applies did not finish")
}

func TestStartRunsTheApply(t *testing.T) {
	s := &stubActor{lines: []string{"pulling", update.Terminal(update.Completed, "")}}
	a := newTestApplier(t, s)

	if err := a.Start(entryFor("app")); err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitIdle(t, a)

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.applies != 1 {
		t.Errorf("applies = %d, want 1", s.applies)
	}
}

// Start returns before the work finishes: an apply can take minutes, and a
// caller holding an HTTP request open for one would time out first.
func TestStartReturnsBeforeTheWorkEnds(t *testing.T) {
	s := &stubActor{
		lines: []string{"pulling", "recreating", update.Terminal(update.Completed, "")},
		pause: 200 * time.Millisecond,
	}
	a := newTestApplier(t, s)

	began := time.Now()
	if err := a.Start(entryFor("app")); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(began); took > 150*time.Millisecond {
		t.Errorf("Start blocked for %v; it should return once the actor accepts", took)
	}
	waitIdle(t, a)
}

// One service cannot be applied twice at once.
func TestStartRefusesASecondApplyForTheSameService(t *testing.T) {
	s := &stubActor{lines: []string{update.Terminal(update.Completed, "")}, pause: 300 * time.Millisecond}
	a := newTestApplier(t, s)

	if err := a.Start(entryFor("app")); err != nil {
		t.Fatal(err)
	}
	err := a.Start(entryFor("app"))
	if err == nil {
		t.Fatal("a second apply for the same service was accepted")
	}
	if !strings.Contains(err.Error(), "already") {
		t.Errorf("error = %v, want it to say why", err)
	}
	waitIdle(t, a)
}

// Applying replaces a container and rewrites a file. Two at once on one host
// is a way to lose both, so the lock serialises across services too.
func TestAppliesAreSerialisedAcrossServices(t *testing.T) {
	s := &stubActor{
		lines: []string{"working", update.Terminal(update.Completed, "")},
		pause: 100 * time.Millisecond,
	}
	a := newTestApplier(t, s)

	for _, name := range []string{"one", "two", "three"} {
		if err := a.Start(entryFor(name)); err != nil {
			t.Fatalf("Start(%s): %v", name, err)
		}
	}
	waitIdle(t, a)

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.peak > 1 {
		t.Errorf("%d applies ran at once; they must be serialised", s.peak)
	}
	if s.applies != 3 {
		t.Errorf("applies = %d, want all 3 to have run", s.applies)
	}
}

// --- watching ----------------------------------------------------------------

func TestStreamRelaysAnInFlightApply(t *testing.T) {
	s := &stubActor{
		lines: []string{"pulling", "recreating", update.Terminal(update.Completed, "")},
		pause: 80 * time.Millisecond,
	}
	a := newTestApplier(t, s)

	if err := a.Start(entryFor("app")); err != nil {
		t.Fatal(err)
	}
	// Let the first line land so there is something in flight to watch.
	time.Sleep(120 * time.Millisecond)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v1/stream/app", nil)
	a.Stream("app", rec, req)

	body := rec.Body.String()
	if !strings.Contains(body, "pulling") {
		t.Errorf("the backlog was not replayed:\n%s", body)
	}
	if !strings.Contains(body, "status: completed") {
		t.Errorf("the stream did not carry the end:\n%s", body)
	}
	waitIdle(t, a)
}

// A watcher arriving mid-apply sees how it got there, rather than joining a
// conversation in progress.
func TestStreamReplaysTheBacklog(t *testing.T) {
	s := &stubActor{
		lines: []string{"first", "second", "third", update.Terminal(update.Completed, "")},
		pause: 60 * time.Millisecond,
	}
	a := newTestApplier(t, s)

	if err := a.Start(entryFor("app")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(150 * time.Millisecond) // two lines in by now

	rec := httptest.NewRecorder()
	a.Stream("app", rec, httptest.NewRequest(http.MethodGet, "/v1/stream/app", nil))

	for _, want := range []string{"first", "second"} {
		if !strings.Contains(rec.Body.String(), want) {
			t.Errorf("missing %q from the backlog:\n%s", want, rec.Body.String())
		}
	}
	waitIdle(t, a)
}

// Nothing running means nothing to say. That is the whole of this endpoint's
// error handling.
func TestStreamIsEmptyWhenNothingIsRunning(t *testing.T) {
	a := newTestApplier(t, &stubActor{})
	rec := httptest.NewRecorder()
	a.Stream("idle", rec, httptest.NewRequest(http.MethodGet, "/v1/stream/idle", nil))
	if rec.Body.Len() != 0 {
		t.Errorf("got %q, want nothing", rec.Body.String())
	}
}

// Several watchers see the same apply.
func TestSeveralWatchersEachSeeTheStream(t *testing.T) {
	s := &stubActor{
		lines: []string{"a", "b", update.Terminal(update.Completed, "")},
		pause: 80 * time.Millisecond,
	}
	a := newTestApplier(t, s)

	if err := a.Start(entryFor("app")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)

	var wg sync.WaitGroup
	bodies := make([]string, 3)
	for i := range bodies {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			rec := httptest.NewRecorder()
			a.Stream("app", rec, httptest.NewRequest(http.MethodGet, "/v1/stream/app", nil))
			bodies[i] = rec.Body.String()
		}(i)
	}
	wg.Wait()

	for i, body := range bodies {
		if !strings.Contains(body, "status: completed") {
			t.Errorf("watcher %d did not see the end:\n%s", i, body)
		}
	}
	waitIdle(t, a)
}

// A watcher leaving must not affect the apply.
func TestApplyContinuesAfterAWatcherLeaves(t *testing.T) {
	s := &stubActor{
		lines: []string{"a", "b", "c", update.Terminal(update.Completed, "")},
		pause: 60 * time.Millisecond,
	}
	a := newTestApplier(t, s)

	if err := a.Start(entryFor("app")); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodGet, "/v1/stream/app", nil).WithContext(ctx)
	go func() {
		time.Sleep(80 * time.Millisecond)
		cancel()
	}()
	a.Stream("app", httptest.NewRecorder(), req)

	// The apply should still finish.
	waitIdle(t, a)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.applies != 1 {
		t.Errorf("applies = %d", s.applies)
	}
}

// --- line splitting ----------------------------------------------------------

func TestSplitLines(t *testing.T) {
	for in, want := range map[string][]string{
		"one\ntwo\n":     {"one", "two"},
		"one\ntwo":       {"one", "two"},
		"one\r\ntwo\r\n": {"one", "two"},
		"single":         {"single"},
		"":               nil,
	} {
		got := splitLines([]byte(in))
		if len(got) != len(want) {
			t.Errorf("splitLines(%q) = %v, want %v", in, got, want)
			continue
		}
		for i := range got {
			if got[i] != want[i] {
				t.Errorf("splitLines(%q)[%d] = %q, want %q", in, i, got[i], want[i])
			}
		}
	}
}

// A trailing newline must not produce an empty final line, which would show
// as a blank row in the UI on every write.
func TestSplitLinesDropsTheTrailingEmpty(t *testing.T) {
	if got := splitLines([]byte("done\n")); len(got) != 1 {
		t.Errorf("got %v, want one line", got)
	}
}

// A successful auto-apply tells nobody.
//
// That is the policy working exactly as configured, and a notification per
// routine patch is how a topic becomes something nobody reads. This is the
// assertion that keeps it that way.
func TestASuccessfulApplyNotifiesNobody(t *testing.T) {
	s := &stubActor{lines: []string{"pulling", update.Terminal(update.Completed, "")}}
	a := newTestApplier(t, s)

	var told []string
	a.onFailure = func(e queue.Entry, reason string) { told = append(told, e.Service) }

	if err := a.Start(entryFor("app")); err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitIdle(t, a)

	if len(told) != 0 {
		t.Errorf("notified %v about an apply that succeeded", told)
	}
}

// A failed one does, and carries the updater's reason rather than a sentence
// composed here.
func TestAFailedApplyNotifiesWithTheActorsReason(t *testing.T) {
	s := &stubActor{lines: []string{"pulling", update.Terminal(update.Failed, "recreating app: exit status 1")}}
	a := newTestApplier(t, s)

	var gotService, gotReason string
	a.onFailure = func(e queue.Entry, reason string) { gotService, gotReason = e.Service, reason }

	if err := a.Start(entryFor("app")); err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitIdle(t, a)

	if gotService != "app" {
		t.Errorf("notified about %q, want app", gotService)
	}
	if gotReason != "recreating app: exit status 1" {
		t.Errorf("reason = %q, want the actor's own words", gotReason)
	}
}

// A completed apply is the only thing that removes the entry: this is the
// retry path when nothing else notices a failed one, so it must not fire
// early.
func TestApplierRemovesFromQueueOnlyOnSuccess(t *testing.T) {
	q := queue.NewPending()
	e, _ := q.PutEntry(entryFor("app"), time.Now())

	s := &stubActor{lines: []string{"pulling", update.Terminal(update.Completed, "")}}
	a := newTestApplierOver(t, s, q)

	if err := a.Start(e); err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitIdle(t, a)

	if q.Len() != 0 {
		t.Errorf("a completed apply left the entry queued: %+v", q.List())
	}
}

// A failed apply must leave the entry queued -- it is the only record left
// that the service still needs the update, since the watcher will not
// re-report a digest move it already handed on successfully.
func TestApplierLeavesEntryQueuedOnFailure(t *testing.T) {
	q := queue.NewPending()
	e, _ := q.PutEntry(entryFor("app"), time.Now())

	s := &stubActor{lines: []string{"pulling", update.Terminal(update.Failed, "boom")}}
	a := newTestApplierOver(t, s, q)

	if err := a.Start(e); err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitIdle(t, a)

	if q.Len() != 1 {
		t.Errorf("a failed apply dropped the entry: %+v", q.List())
	}
}

// An applier with nobody listening still applies.
func TestNoFailureListenerIsNotFatal(t *testing.T) {
	s := &stubActor{lines: []string{update.Terminal(update.Failed, "boom")}}
	a := newTestApplier(t, s)
	a.onFailure = nil

	if err := a.Start(entryFor("app")); err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitIdle(t, a)
	// Reaching here without a panic is the assertion.
}

// applyCount reads how many applies the stub has been asked to start.
func (s *stubActor) applyCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.applies
}

// waitApplies waits for the stub to have started at least n applies.
func waitApplies(t *testing.T, s *stubActor, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if s.applyCount() >= n {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("applies = %d, want at least %d", s.applyCount(), n)
}

// A deferral is not a failure: nobody is told, however it was started.
func TestDeferredIsNotReportedAsAFailure(t *testing.T) {
	s := &stubActor{lines: []string{update.Terminal(update.Deferred, "the repository has uncommitted changes")}}
	a := newTestApplier(t, s)
	told := 0
	a.onFailure = func(queue.Entry, string) { told++ }

	if err := a.Start(entryFor("app")); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, a)

	if told != 0 {
		t.Errorf("onFailure called %d times for a deferral", told)
	}
}

// What the queue decided on its own is offered again once the repository may
// have been cleaned up.
func TestAnUnattendedDeferralIsRetried(t *testing.T) {
	s := &stubActor{lines: []string{update.Terminal(update.Deferred, "the repository has uncommitted changes")}}
	q := queue.NewPending()
	a := newTestApplierOver(t, s, q)
	a.retryAfter = 20 * time.Millisecond
	e, _ := q.PutEntry(entryFor("app"), time.Now())

	if err := a.StartUnattended(e); err != nil {
		t.Fatal(err)
	}
	waitApplies(t, s, 3)

	// Removing the entry ends the chain.
	q.Remove("app")
	waitIdle(t, a)
	time.Sleep(100 * time.Millisecond)
	waitIdle(t, a)
	settled := s.applyCount()
	time.Sleep(100 * time.Millisecond)
	if got := s.applyCount(); got != settled {
		t.Errorf("applies went %d -> %d after the entry was removed", settled, got)
	}
}

// Nobody is watching an unattended apply, so what put it off is said on the
// entry's row, and is gone once the next attempt begins.
func TestADeferralIsSaidOnTheEntry(t *testing.T) {
	reason := "media.yaml has uncommitted changes; will try again once they are committed"
	s := &stubActor{lines: []string{update.Terminal(update.Deferred, reason)}}
	q := queue.NewPending()
	a := newTestApplierOver(t, s, q)
	e, _ := q.PutEntry(entryFor("app"), time.Now())

	if err := a.Start(e); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, a)

	got, ok := q.Get("app")
	if !ok || got.Note != reason {
		t.Fatalf("note = %q (queued %v), want %q", got.Note, ok, reason)
	}

	// The next attempt clears it before it does anything else.
	s.lines = []string{update.Terminal(update.Completed, "")}
	if err := a.Start(got); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, a)
	if again, ok := q.Get("app"); ok && again.Note != "" {
		t.Errorf("note = %q after the next attempt, want it cleared", again.Note)
	}
}

// A person who clicked is watching, and clicks again when ready. Retrying
// behind their back would apply something they may since have decided against.
func TestAManualDeferralIsNotRetried(t *testing.T) {
	s := &stubActor{lines: []string{update.Terminal(update.Deferred, "the repository has uncommitted changes")}}
	q := queue.NewPending()
	a := newTestApplierOver(t, s, q)
	a.retryAfter = 20 * time.Millisecond
	e, _ := q.PutEntry(entryFor("app"), time.Now())

	if err := a.Start(e); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, a)
	time.Sleep(200 * time.Millisecond)

	if got := s.applyCount(); got != 1 {
		t.Errorf("applies = %d, want 1: a manual apply must not retry", got)
	}
	if _, ok := q.Get("app"); !ok {
		t.Error("the entry was dropped; a deferral must leave it queued")
	}
}

// The wait doubles with each deferral and stops growing at the ceiling.
func TestRetryDelayBacksOffToACeiling(t *testing.T) {
	a := &applier{retryAfter: time.Minute, retryMax: 10 * time.Minute}
	want := []time.Duration{1, 2, 4, 8, 10, 10, 10}
	for attempt, w := range want {
		if got := a.retryDelay(attempt); got != w*time.Minute {
			t.Errorf("attempt %d: delay = %v, want %v", attempt, got, w*time.Minute)
		}
	}
	// A long-dirty repository must not overflow the doubling.
	if got := a.retryDelay(10_000); got != 10*time.Minute {
		t.Errorf("attempt 10000: delay = %v, want the ceiling", got)
	}
}

func TestRetryDelayDefaults(t *testing.T) {
	a := &applier{}
	if got := a.retryDelay(0); got != defaultRetryAfter {
		t.Errorf("first delay = %v, want %v", got, defaultRetryAfter)
	}
	if got := a.retryDelay(50); got != defaultRetryMax {
		t.Errorf("late delay = %v, want %v", got, defaultRetryMax)
	}
}

// The updater refusing a blocked release settles the entry as blocked, and
// tells nobody: a person blocked it, and knows.
func TestABlockedApplyIsSettledNotAnnounced(t *testing.T) {
	q := queue.NewPending()
	e, _ := q.PutEntry(entryFor("app"), time.Now())
	s := &stubActor{lines: []string{update.Terminal(update.Blocked, "missing migrations")}}
	a := newTestApplierOver(t, s, q)
	told := 0
	a.onFailure = func(queue.Entry, string) { told++ }

	if err := a.StartUnattended(e); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, a)

	if _, ok := q.Get("app"); ok {
		t.Error("a blocked entry is still waiting")
	}
	if told != 0 {
		t.Errorf("announced %d failure(s) for a blocked release", told)
	}
	if s.applyCount() != 1 {
		t.Errorf("tried %d times; a block is not retried", s.applyCount())
	}
}

// --- verification -------------------------------------------------------------

func rolledBackEntry() queue.Entry {
	e := entryFor("relay")
	e.Image = "example.com/relay"
	return e
}

// A rollback blocks the release -- by duva, with the reason -- settles the
// entry, and tells somebody; it is not announced as a failure as well.
func TestV5ARolledBackApplyBlocksTheReleaseAndNotifies(t *testing.T) {
	q := queue.NewPending()
	e, _ := q.PutEntry(rolledBackEntry(), time.Now())
	s := &stubActor{lines: []string{"verifying", update.Terminal(update.RolledBack, "it is unhealthy")}}
	a := newTestApplierOver(t, s, q)
	a.resolve = func(image, tag string) (string, error) {
		if image != "example.com/relay" || tag != "1.0.1" {
			t.Errorf("resolved %s:%s", image, tag)
		}
		return "sha256:bad", nil
	}
	var told []string
	failures := 0
	a.onRolledBack = func(e queue.Entry, reason string) { told = append(told, e.Service+": "+reason) }
	a.onFailure = func(queue.Entry, string) { failures++ }

	if err := a.StartUnattended(e); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, a)

	if _, ok := q.Get("relay"); ok {
		t.Error("the rolled-back entry is still waiting")
	}
	if reason, blocked := q.IsBlocked("example.com/relay", "sha256:bad"); !blocked || reason != "it is unhealthy" {
		t.Errorf("blocked = %v (%q), want the release blocked with the reason", blocked, reason)
	}
	if b := q.Blocks(); len(b) != 1 || b[0].By != "duva" {
		t.Errorf("blocks = %+v, want one by duva", b)
	}
	if len(told) != 1 || told[0] != "relay: it is unhealthy" || failures != 0 {
		t.Errorf("told %v and %d failure(s), want one rollback notice", told, failures)
	}
	if s.applyCount() != 1 {
		t.Errorf("applied %d times; a rollback is not retried", s.applyCount())
	}
}

// A digest move carries the digest to block; nothing is resolved.
func TestV5ARolledBackDigestMoveBlocksItsOwnDigest(t *testing.T) {
	q := queue.NewPending()
	in := rolledBackEntry()
	in.From, in.To, in.Tag, in.Digest = "sha256:old", "sha256:moved", "latest", "sha256:moved"
	e, _ := q.PutEntry(in, time.Now())
	s := &stubActor{lines: []string{update.Terminal(update.RolledBack, "it restarted")}}
	a := newTestApplierOver(t, s, q)
	a.resolve = func(string, string) (string, error) { t.Error("resolved a digest the entry carries"); return "", nil }

	if err := a.Start(e); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, a)
	if _, blocked := q.IsBlocked("example.com/relay", "sha256:moved"); !blocked {
		t.Error("the moved digest is not blocked")
	}
}

// Held: nothing done, offered again like a deferral, and announced -- once
// per entry, however many times it is held.
func TestV5AHeldApplyNotifiesOnceAndIsRetried(t *testing.T) {
	q := queue.NewPending()
	e, _ := q.PutEntry(rolledBackEntry(), time.Now())
	s := &stubActor{lines: []string{update.Terminal(update.Held, "not enough space on /snapshots")}}
	a := newTestApplierOver(t, s, q)
	a.retryAfter = 20 * time.Millisecond
	var mu sync.Mutex
	told, failures := 0, 0
	a.onHeld = func(queue.Entry, string) { mu.Lock(); told++; mu.Unlock() }
	a.onFailure = func(queue.Entry, string) { failures++ }

	if err := a.StartUnattended(e); err != nil {
		t.Fatal(err)
	}
	waitApplies(t, s, 3)
	got, ok := q.Get("relay")
	if !ok || got.Note != "not enough space on /snapshots" {
		t.Errorf("entry = %+v (queued %v), want it waiting with the reason on its row", got, ok)
	}
	q.Remove("relay")
	waitIdle(t, a)
	time.Sleep(100 * time.Millisecond)
	waitIdle(t, a)

	mu.Lock()
	defer mu.Unlock()
	if told != 1 || failures != 0 {
		t.Errorf("announced %d hold(s) and %d failure(s), want one hold", told, failures)
	}
}
