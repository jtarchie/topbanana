package build

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/jtarchie/topbanana/internal/events"
)

// A slug is reusable, so work that read a site and writes later must not land in the next owner's site.

// ponytail: process-local run table and epoch, fine on one machine; scale-out needs an incarnation id on the sidecar.

// ErrBusy is Start's refusal when a run already owns the slug.
var ErrBusy = errors.New("a build is already in progress for this site")

// ErrRetired refuses a run on a deleted slug: the delete's own sweep and index rebuild are not done, so its old collaborators still pass access checks.
var ErrRetired = errors.New("this site has been deleted")

// ErrTooManyRuns caps one user's concurrent runs: each is its own model loop, and nothing else bounds a burst of POST /build across fresh slugs.
var ErrTooManyRuns = errors.New("too many builds in progress for your account; wait for one to finish")

// MaxRunsPerUser is the concurrent-run cap per initiating user.
// ponytail: a flat constant, and no token/dollar budget at all; a per-user spend budget needs a product call on limits and billing, upgrade path is a quotas field checked here beside the count.
const MaxRunsPerUser = 3

// retireWait bounds Retire; a run past it still cannot write, since its ctx is cancelled and its epoch is stale.
const retireWait = 10 * time.Second

type siteRun struct {
	user   string
	cancel context.CancelFunc
	done   chan struct{}
}

// claimRun reserves slug atomically, because a status read before Start let concurrent edits both pass.
func (svc *Service) claimRun(slug, user string) (context.Context, uint64, func(), error) {
	for attempt := 0; ; attempt++ {
		ctx, epoch, release, prev, err := svc.tryClaimRun(slug, user)
		if err != nil {
			return nil, 0, nil, err
		}
		if release != nil {
			return ctx, epoch, release, nil
		}
		if prev == nil {
			return nil, 0, nil, ErrRetired
		}
		// A run that already emitted its terminal status is only unwinding; a caller who saw "completed" should not get a 409.
		st := svc.events.Get(slug)
		if attempt > 0 || st == nil || !events.IsTerminal(st.Status) {
			return nil, 0, nil, ErrBusy
		}
		select {
		case <-prev.done:
		case <-time.After(time.Second):
		}
	}
}

func (svc *Service) tryClaimRun(slug, user string) (context.Context, uint64, func(), *siteRun, error) {
	svc.lifeMu.Lock()
	defer svc.lifeMu.Unlock()
	if svc.tombs[slug] {
		return nil, 0, nil, nil, nil
	}
	if prev := svc.runs[slug]; prev != nil {
		return nil, 0, nil, prev, nil
	}
	if svc.runsByLocked(user) >= MaxRunsPerUser {
		return nil, 0, nil, nil, ErrTooManyRuns
	}
	if svc.runs == nil {
		svc.runs = map[string]*siteRun{}
	}
	ctx, cancel := context.WithCancel(context.Background())
	r := &siteRun{user: user, cancel: cancel, done: make(chan struct{})}
	svc.runs[slug] = r
	release := func() {
		cancel()
		svc.lifeMu.Lock()
		// Compare-and-delete: a retired run unwinding late must not evict the next owner's run.
		if svc.runs[slug] == r {
			delete(svc.runs, slug)
		}
		svc.lifeMu.Unlock()
		close(r.done)
	}
	return ctx, svc.epochs[slug], release, nil, nil
}

// CheckRunCap lets a caller refuse before it mints anything, e.g. /build before claimSlug; Start re-checks under the lock.
func (svc *Service) CheckRunCap(user string) error {
	svc.lifeMu.Lock()
	defer svc.lifeMu.Unlock()
	if svc.runsByLocked(user) >= MaxRunsPerUser {
		return ErrTooManyRuns
	}
	return nil
}

// runsByLocked counts user's runs; an empty user (auth off) is never capped.
func (svc *Service) runsByLocked(user string) int {
	if user == "" {
		return 0
	}
	n := 0
	for _, r := range svc.runs {
		if r.user == user {
			n++
		}
	}
	return n
}

// Epoch names the slug's incarnation; a change between read and write-back means the site was deleted.
func (svc *Service) Epoch(slug string) uint64 {
	svc.lifeMu.Lock()
	defer svc.lifeMu.Unlock()
	return svc.epochs[slug]
}

// Live reports whether work that captured epoch may still write: same incarnation, not deleted since.
func (svc *Service) Live(slug string, epoch uint64) bool {
	svc.lifeMu.Lock()
	defer svc.lifeMu.Unlock()
	return !svc.tombs[slug] && svc.epochs[slug] == epoch
}

// Revive opens a new incarnation once a creator has won the slug; the epoch bump stales anything captured while it lay deleted.
func (svc *Service) Revive(slug string) {
	svc.lifeMu.Lock()
	defer svc.lifeMu.Unlock()
	if svc.epochs == nil {
		svc.epochs = map[string]uint64{}
	}
	delete(svc.tombs, slug)
	svc.epochs[slug]++
}

// Retire runs before deleteApp's sweep and tombstones the slug until Revive, so nothing old or newly started writes after it.
func (svc *Service) Retire(slug string) {
	svc.lifeMu.Lock()
	if svc.epochs == nil {
		svc.epochs = map[string]uint64{}
	}
	if svc.tombs == nil {
		svc.tombs = map[string]bool{}
	}
	svc.tombs[slug] = true
	svc.epochs[slug]++
	r := svc.runs[slug]
	svc.lifeMu.Unlock()
	if r != nil {
		stopRun(slug, r)
	}
}

// CancelUserRuns stops every run user started, without retiring the slug: the site lives on, but a disabled or signed-out user must not keep spending model calls and writing to it.
func (svc *Service) CancelUserRuns(user string) {
	if user == "" {
		return
	}
	svc.lifeMu.Lock()
	var mine map[string]*siteRun
	for slug, r := range svc.runs {
		if r.user == user {
			if mine == nil {
				mine = map[string]*siteRun{}
			}
			mine[slug] = r
		}
	}
	svc.lifeMu.Unlock()
	for slug, r := range mine {
		stopRun(slug, r)
	}
}

// stopRun cancels r and waits a bounded time so the caller's return means no more writes from it.
func stopRun(slug string, r *siteRun) {
	r.cancel()
	select {
	case <-r.done:
	case <-time.After(retireWait):
		slog.Warn("build.stop_timeout", "slug", slug)
	}
}
