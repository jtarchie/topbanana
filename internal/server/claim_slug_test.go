package server

import (
	"context"
	"sync"
	"testing"

	"github.com/jtarchie/topbanana/auth"
)

// TestClaimSlug_ConcurrentSameSlugOneWinner: two tenants racing for one slug must not both own it.
func TestClaimSlug_ConcurrentSameSlugOneWinner(t *testing.T) {
	t.Parallel()
	r := newReuseRig(t, 0)
	users := []*auth.User{r.user(t, "alice@reuse.test"), r.user(t, "bob@reuse.test")}
	const slug = "contested"

	errs := make([]error, len(users))
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i, u := range users {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, errs[i] = r.s.claimSlug(context.Background(), slug, u, "blank")
		}()
	}
	close(start)
	wg.Wait()

	winners := 0
	for _, err := range errs {
		if err == nil {
			winners++
		}
	}
	if winners != 1 {
		t.Fatalf("%d claims won, want 1 (%v)", winners, errs)
	}
	meta := r.s.build.ReadMeta(context.Background(), slug)
	if meta.OwnerID == "" || meta.OwnerID != r.s.registry.ownerOf(slug) {
		t.Fatalf("sidecar owner %q vs registry owner %q", meta.OwnerID, r.s.registry.ownerOf(slug))
	}
}

// TestClaimSlug_QuotaHoldsUnderBurst: a burst of creates must not pass the MaxApps check together.
func TestClaimSlug_QuotaHoldsUnderBurst(t *testing.T) {
	t.Parallel()
	r := newReuseRig(t, 1)
	u := r.user(t, "burst@reuse.test")

	const n = 6
	errs := make([]error, n)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, errs[i] = r.s.claimSlug(context.Background(), "", u, "blank")
		}()
	}
	close(start)
	wg.Wait()

	ok := 0
	for _, err := range errs {
		if err == nil {
			ok++
		}
	}
	if ok != 1 {
		t.Fatalf("%d sites created against MaxApps=1", ok)
	}
	if got := r.s.registry.countAppsFor(u.Email); got != 1 {
		t.Fatalf("owns %d sites, want 1", got)
	}
}
