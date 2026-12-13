package server

import (
	"context"
	"testing"

	"github.com/jtarchie/topbanana/auth"
	"github.com/jtarchie/topbanana/auth/blob"
	"github.com/jtarchie/topbanana/internal/build"
	"github.com/jtarchie/topbanana/internal/events"
	"github.com/jtarchie/topbanana/internal/quotas"
	"github.com/jtarchie/topbanana/internal/state"
	"github.com/jtarchie/topbanana/internal/store"
	"github.com/jtarchie/topbanana/internal/storetest"
	"github.com/labstack/echo/v5"
)

type reuseRig struct {
	e     *echo.Echo
	s     *Server
	auth  *auth.Auth
	store *store.Store
	state state.Store
}

func newReuseRig(t *testing.T, maxApps int) *reuseRig {
	t.Helper()
	st := storetest.New(t, 0)
	authSvc, err := auth.New(auth.Config{Blobs: blob.NewMemory(), Domain: "localhost", SuperAdminEmail: "admin@reuse.test", InsecureCookies: true})
	if err != nil {
		t.Fatalf("auth.New: %v", err)
	}
	t.Cleanup(func() { _ = authSvc.Close() })
	tracker := events.NewTracker()
	t.Cleanup(tracker.Close)
	kv := state.NewMemory()
	e, s := New(Deps{
		Store: st, Build: build.New(st, nil, tracker, nil), Events: tracker, State: kv, Auth: authSvc,
		Domain: "localhost", Port: "8080", QuotaDefaults: quotas.Defaults{MaxApps: maxApps},
	})
	return &reuseRig{e: e, s: s, auth: authSvc, store: st, state: kv}
}

func (r *reuseRig) user(t *testing.T, email string) *auth.User {
	t.Helper()
	ctx := context.Background()
	_, err := r.auth.InjectTestSession(ctx, email, auth.RoleAdmin)
	if err != nil {
		t.Fatalf("inject %s: %v", email, err)
	}
	u, err := r.auth.Users.Load(ctx, email)
	if err != nil {
		t.Fatalf("load %s: %v", email, err)
	}
	return u
}

// seedSite gives slug an owner on disk and in the registry, as a finished build would.
func (r *reuseRig) seedSite(t *testing.T, slug string, meta build.SiteMeta) {
	t.Helper()
	ctx := context.Background()
	err := r.s.build.WriteMeta(ctx, slug, meta)
	if err != nil {
		t.Fatalf("write meta: %v", err)
	}
	err = r.store.Write(ctx, slug, "index.html", "<h1>"+meta.OwnerID+"</h1>", "text/html", nil)
	if err != nil {
		t.Fatalf("write index: %v", err)
	}
	r.s.registry.rebuildIndexesLogging(ctx)
}

// TestDeleteApp_SweepsTranscripts: the next owner of a slug must not read the previous owner's prompts.
func TestDeleteApp_SweepsTranscripts(t *testing.T) {
	t.Parallel()
	r := newReuseRig(t, 0)
	ctx := context.Background()
	const slug = "sweep-edits"
	r.seedSite(t, slug, build.SiteMeta{OwnerID: "a@reuse.test"})
	for _, k := range []string{"_edits/" + slug + "/1-edit.json", "_editsum/" + slug + "/1-edit.json"} {
		err := r.store.WriteRaw(ctx, k, "{}", "application/json", nil)
		if err != nil {
			t.Fatalf("seed %s: %v", k, err)
		}
	}

	_, err := r.s.deleteApp(ctx, slug)
	if err != nil {
		t.Fatalf("deleteApp: %v", err)
	}
	for _, p := range []string{"_edits/" + slug + "/", "_editsum/" + slug + "/"} {
		keys, lerr := r.store.ListPrefix(ctx, p)
		if lerr != nil {
			t.Fatalf("list %s: %v", p, lerr)
		}
		if len(keys) != 0 {
			t.Errorf("%s survived delete: %v", p, keys)
		}
	}
}
