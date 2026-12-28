package gate

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"

	q "github.com/Miista/homebrew-docker-pin/duva-v5/internal/queue"
	"github.com/Miista/homebrew-docker-pin/duva-v5/internal/update"
	ociversion "github.com/Miista/homebrew-docker-pin/oci/version"
)

// orphaned queues a patch for a service and releases it, the way the process
// before a restart did just before it stopped.
func orphaned(t *testing.T, queue *q.Pending, service string, auto q.Auto) q.Entry {
	t.Helper()
	e, _ := queue.PutEntry(q.Entry{Service: service, Image: "example.com/" + service, From: "1.0.0", To: "1.0.1",
		Tag: "1.0.1", Kind: ociversion.KindPatch, Auto: auto,
		ReleaseAt: soakNow.Add(-time.Hour).Format(time.RFC3339)}, soakNow.Add(-2*time.Hour))
	got, ok := queue.Release(e, soakNow.Add(-time.Hour))
	if !ok {
		t.Fatalf("%s was not released", service)
	}
	return got
}

// prowlarr, 2026-12-26: released, never applied, and nothing ever made it due
// again. The first release after the restart hands it back.
func TestTheFirstReleaseAfterARestartResumesAnOrphan(t *testing.T) {
	queue, app := q.NewPending(), &startRecorder{}
	orphaned(t, queue, "prowlarr", q.AutoPatch)

	r := releaserOver(queue, app)
	summary, _ := r.release()

	if app.count() != 1 || app.started[0].Service != "prowlarr" {
		t.Fatalf("started = %+v, want prowlarr resumed", app.started)
	}
	if want := "0 applied, 0 now waiting for you, 1 resumed from before the restart"; summary != want {
		t.Errorf("summary = %q, want %q", summary, want)
	}

	// Once: later in this process's life an entry in that state is one this
	// process is still seeing through.
	r.release()
	if app.count() != 1 {
		t.Errorf("started %d times, want once", app.count())
	}
}

// Found later in the process's life, the same state is an apply this process
// is still seeing through -- a deferral waiting for its retry -- not an orphan.
func TestAnEntryReleasedAfterTheFirstTickIsNotResumed(t *testing.T) {
	queue, app := q.NewPending(), &startRecorder{}
	r := releaserOver(queue, app)
	r.release()

	orphaned(t, queue, "app", q.AutoPatch)
	r.release()

	if app.count() != 0 {
		t.Errorf("started = %+v, want nothing: this process released it", app.started)
	}
}

// An orphan its policy no longer covers waits for a person.
func TestAnOrphanItsPolicyNoLongerCoversIsNotResumed(t *testing.T) {
	queue, app := q.NewPending(), &startRecorder{}
	orphaned(t, queue, "app", q.AutoNone)

	releaserOver(queue, app).release()

	if app.count() != 0 {
		t.Errorf("started = %+v, want nothing", app.started)
	}
}

// A service not applicable at the first tick -- its container stopped -- is
// resumed the first tick after it is back, as a due entry would be.
func TestAnOrphanWaitsForItsServiceToBeApplicable(t *testing.T) {
	queue, app := q.NewPending(), &startRecorder{}
	orphaned(t, queue, "app", q.AutoPatch)
	up := false
	r := releaserOver(queue, app)
	r.applicable = func(string) (bool, string) { return up, "its container is stopped" }

	r.release()
	if app.count() != 0 {
		t.Fatalf("started = %+v while not applicable", app.started)
	}

	up = true
	r.release()
	if app.count() != 1 {
		t.Errorf("started = %+v, want it resumed once applicable", app.started)
	}
}

func TestAnOrphanThatCouldNotStartCountsAsFailed(t *testing.T) {
	queue, app := q.NewPending(), &startRecorder{err: errors.New("busy")}
	orphaned(t, queue, "app", q.AutoPatch)

	summary, failed := releaserOver(queue, app).release()

	if !failed {
		t.Errorf("summary = %q, want the run marked failed", summary)
	}
}

// orderedActor records which services it was asked to apply, in order, and
// knows one of them as duva's own container.
type orderedActor struct {
	*stubActor
	self  string
	mu    sync.Mutex
	order []string
}

func (o *orderedActor) Apply(ctx context.Context, r update.Request) (update.Accepted, error) {
	o.mu.Lock()
	o.order = append(o.order, r.Service)
	o.mu.Unlock()
	return o.stubActor.Apply(ctx, r)
}

func (o *orderedActor) IsSelf(service string) bool { return service == o.self }

// duva's update and prowlarr's were released in the same run on 2026-12-26.
// duva's took the lock first, replaced the process, and prowlarr's apply died
// waiting. duva's own update now waits for every other apply.
func TestDuvasOwnUpdateIsAppliedLast(t *testing.T) {
	o := &orderedActor{self: "duva", stubActor: &stubActor{
		lines: []string{"working", update.Terminal(update.Completed, "")},
		pause: 50 * time.Millisecond,
	}}
	a := newApplier(o, 10*time.Second, zerolog.Nop(), q.NewPending())
	a.selfWait = 10 * time.Millisecond

	// "first" holds the lock while duva and prowlarr both wait for it.
	for _, s := range []string{"first", "duva", "prowlarr"} {
		if err := a.StartUnattended(entryFor(s)); err != nil {
			t.Fatalf("Start(%s): %v", s, err)
		}
		time.Sleep(5 * time.Millisecond)
	}
	waitIdle(t, a)

	o.mu.Lock()
	defer o.mu.Unlock()
	if len(o.order) != 3 || o.order[2] != "duva" {
		t.Errorf("applied in order %v, want duva last", o.order)
	}
}

// Alone, duva's own update does not wait for anything.
func TestDuvasOwnUpdateAloneGoesStraightAway(t *testing.T) {
	o := &orderedActor{self: "duva", stubActor: &stubActor{
		lines: []string{update.Terminal(update.Completed, "")},
	}}
	a := newApplier(o, 10*time.Second, zerolog.Nop(), q.NewPending())
	a.selfWait = time.Hour // would hang the test if it waited at all

	if err := a.StartUnattended(entryFor("duva")); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, a)
}

// A failed apply is recorded, so a restart does not take it for an orphan.
func TestAFailedApplyIsNotResumedAfterARestart(t *testing.T) {
	queue := q.NewPending()
	e := orphaned(t, queue, "app", q.AutoPatch)
	s := &stubActor{lines: []string{update.Terminal(update.Failed, "the pull failed")}}
	a := newTestApplierOver(t, s, queue)

	if err := a.StartUnattended(e); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, a)

	if got := queue.Orphans(); len(got) != 0 {
		t.Errorf("orphans = %+v, want none: its apply failed", got)
	}
}
