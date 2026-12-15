package server_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jtarchie/topbanana/auth"
	"github.com/jtarchie/topbanana/auth/blob"
	"github.com/jtarchie/topbanana/internal/agent"
	"github.com/jtarchie/topbanana/internal/build"
	"github.com/jtarchie/topbanana/internal/events"
	"github.com/jtarchie/topbanana/internal/server"
	"github.com/jtarchie/topbanana/internal/snapshot"
	"github.com/jtarchie/topbanana/internal/state"
	"github.com/jtarchie/topbanana/internal/store"
)

// loopingRunner stands in for a long agent run: it writes a page per turn until its ctx ends.
type loopingRunner struct{ writes atomic.Int64 }

func (r *loopingRunner) Run(ctx context.Context, s *store.Store, req build.RunRequest, _ func(events.Event), _ *events.Tracker) (agent.Usage, error) {
	for i := 0; ; i++ {
		if ctx.Err() != nil {
			return agent.Usage{}, ctx.Err() //nolint:wrapcheck // stub passthrough
		}
		if s.Write(ctx, req.Slug, fmt.Sprintf("p%d.html", i), "<p>turn</p>", "text/html", nil) == nil {
			r.writes.Add(1)
		}
		select {
		case <-ctx.Done():
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func (*loopingRunner) Describe(context.Context, *store.Store, string, string) (agent.SiteDescription, error) {
	return agent.SiteDescription{}, nil
}

// newRunRig seeds slug for owner before boot, since the registry indexes sites at startup.
func newRunRig(t *testing.T, runner build.Runner, slug, owner string) (*privateTestRig, *events.Tracker, string) {
	t.Helper()
	st := minioStore(t)
	snapSvc := snapshot.New(st, 0)
	cleanupSlug(t, context.Background(), st, snapSvc, slug)
	mustWrite(t, context.Background(), st, slug, "index.html", "<h1>hi</h1>", "text/html")
	writeMeta(t, context.Background(), st, slug, build.SiteMeta{Template: "blank", OwnerID: owner})
	authSvc, err := auth.New(auth.Config{Blobs: blob.NewMemory(), Domain: "localhost", SuperAdminEmail: testAdminUser, InsecureCookies: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = authSvc.Close() })
	tracker := events.NewTracker()
	t.Cleanup(tracker.Close)
	e, _ := server.New(server.Deps{
		Store: st, Build: build.NewWithConfig(build.Config{Store: st, Events: tracker, Snapshot: snapSvc, Runner: runner}),
		Events: tracker, State: state.NewMemory(), Snapshot: snapSvc, Auth: authSvc, Domain: "localhost", Port: "8080",
	})
	srv := httptest.NewServer(e)
	t.Cleanup(srv.Close)
	return &privateTestRig{handler: e, auth: authSvc, store: st}, tracker, srv.URL
}

// TestRevoke_CancelsTheUsersRuns: disable and sign-out-everywhere must stop the user's agent runs, not just their cookies.
func TestRevoke_CancelsTheUsersRuns(t *testing.T) {
	cases := map[string]func(t *testing.T, rig *privateTestRig, base, email string, userCookie *http.Cookie){
		"admin disable": func(t *testing.T, rig *privateTestRig, base, email string, _ *http.Cookie) {
			t.Helper()
			resp := postForm(t, base, "/admin/users/"+email, rig.session(t, testAdminUser, auth.RoleSuperAdmin), url.Values{"_method": {"PATCH"}, "disabled": {"true"}})
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusSeeOther {
				t.Fatalf("disable: %d", resp.StatusCode)
			}
		},
		"sign out everywhere": func(t *testing.T, _ *privateTestRig, base, _ string, userCookie *http.Cookie) {
			t.Helper()
			resp := postForm(t, base, "/account/sessions", userCookie, url.Values{"_method": {"DELETE"}})
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusSeeOther {
				t.Fatalf("sign out: %d", resp.StatusCode)
			}
		},
	}
	for name, revoke := range cases {
		t.Run(name, func(t *testing.T) {
			runner := &loopingRunner{}
			const bob = "bob-runs@test"
			slug := freshSlug(t)
			rig, tracker, base := newRunRig(t, runner, slug, bob)
			bobCookie := rig.session(t, bob, auth.RoleAdmin)

			resp := postForm(t, base, "/edit/"+slug, bobCookie, url.Values{"prompt": {"keep going"}})
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusSeeOther {
				t.Fatalf("edit: %d", resp.StatusCode)
			}
			deadline := time.Now().Add(10 * time.Second)
			for runner.writes.Load() < 2 && time.Now().Before(deadline) {
				time.Sleep(5 * time.Millisecond)
			}

			revoke(t, rig, base, bob, bobCookie)

			before := runner.writes.Load()
			time.Sleep(200 * time.Millisecond)
			if after := runner.writes.Load(); after != before {
				t.Fatalf("run kept writing after revoke: %d -> %d pages", before, after)
			}
			st := tracker.Get(slug)
			if st == nil || !events.IsTerminal(st.Status) {
				t.Fatalf("run not ended: %+v", st)
			}
		})
	}
}

// TestBuild_RunCapRefusesBeforeMintingASite: a capped /build answers 429 and leaves no empty site holding a slug.
func TestBuild_RunCapRefusesBeforeMintingASite(t *testing.T) {
	const carol = "carol-runs@test"
	rig, _, base := newRunRig(t, &loopingRunner{}, freshSlug(t), carol)
	cookie := rig.session(t, carol, auth.RoleAdmin)
	t.Cleanup(func() {
		_ = postForm(t, base, "/account/sessions", cookie, url.Values{"_method": {"DELETE"}}).Body.Close()
	})
	for i := range build.MaxRunsPerUser + 1 {
		slug := freshSlug(t)
		cleanupSlug(t, context.Background(), rig.store, snapshot.New(rig.store, 0), slug)
		resp := postForm(t, base, "/build", cookie, url.Values{"prompt": {"a site"}, "slug": {slug}})
		_ = resp.Body.Close()
		if i < build.MaxRunsPerUser {
			if resp.StatusCode != http.StatusSeeOther {
				t.Fatalf("build %d: %d", i, resp.StatusCode)
			}
			continue
		}
		if resp.StatusCode != http.StatusTooManyRequests {
			t.Fatalf("build past the cap: %d, want 429", resp.StatusCode)
		}
		files, err := rig.store.List(context.Background(), slug)
		if err != nil || len(files) != 0 {
			t.Fatalf("refused build left %v (%v)", files, err)
		}
	}
}

// TestBuild_RunCapUnderBurst: the audit's repro is a parallel burst, which can pass the pre-check together; every refusal must still leave no site behind.
func TestBuild_RunCapUnderBurst(t *testing.T) {
	const dave = "dave-runs@test"
	rig, _, base := newRunRig(t, &loopingRunner{}, freshSlug(t), dave)
	cookie := rig.session(t, dave, auth.RoleAdmin)
	t.Cleanup(func() {
		_ = postForm(t, base, "/account/sessions", cookie, url.Values{"_method": {"DELETE"}}).Body.Close()
	})
	const n = 8
	slugs := make([]string, n)
	codes := make([]int, n)
	for i := range slugs {
		slugs[i] = freshSlug(t)
		cleanupSlug(t, context.Background(), rig.store, snapshot.New(rig.store, 0), slugs[i])
	}
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			resp := postForm(t, base, "/build", cookie, url.Values{"prompt": {"a site"}, "slug": {slugs[i]}})
			_ = resp.Body.Close()
			codes[i] = resp.StatusCode
		})
	}
	wg.Wait()
	started := 0
	for i, code := range codes {
		switch code {
		case http.StatusSeeOther:
			started++
		case http.StatusTooManyRequests:
			files, err := rig.store.List(context.Background(), slugs[i])
			if err != nil || len(files) != 0 {
				t.Errorf("refused build %s left %v (%v)", slugs[i], files, err)
			}
		default:
			t.Errorf("build %d: %d", i, code)
		}
	}
	if started > build.MaxRunsPerUser {
		t.Fatalf("%d runs started, cap is %d", started, build.MaxRunsPerUser)
	}
}
