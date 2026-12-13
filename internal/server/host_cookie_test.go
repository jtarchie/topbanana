package server_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jtarchie/topbanana/auth"
	"github.com/jtarchie/topbanana/auth/blob"
	"github.com/jtarchie/topbanana/internal/build"
	"github.com/jtarchie/topbanana/internal/events"
	"github.com/jtarchie/topbanana/internal/server"
	"github.com/jtarchie/topbanana/internal/snapshot"
	"github.com/jtarchie/topbanana/internal/state"
)

// Production cookie mode end to end: every other rig is InsecureCookies, so this is the one place the __Host- rename meets requireUser and logout.
func TestHostCookies_ProductionModeSessionAndLogout(t *testing.T) {
	st := minioStore(t)
	snapSvc := snapshot.New(st, 0)
	authSvc, err := auth.New(auth.Config{Blobs: blob.NewMemory(), Domain: "localhost", SuperAdminEmail: testAdminUser})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = authSvc.Close() })
	bt, dt := events.NewTracker(), events.NewTracker()
	t.Cleanup(bt.Close)
	t.Cleanup(dt.Close)
	e, _ := server.New(server.Deps{
		Store: st, Build: build.New(st, nil, bt, snapSvc), Events: dt, State: state.NewMemory(),
		Snapshot: snapSvc, Auth: authSvc, Domain: "localhost", Port: "8080",
	})
	srv := httptest.NewServer(e)
	t.Cleanup(srv.Close)

	token, err := authSvc.InjectTestSession(context.Background(), "owner@test", auth.RoleAdmin)
	if err != nil {
		t.Fatal(err)
	}
	do := func(method, path, cookie string) (int, string) {
		t.Helper()
		req, _ := http.NewRequest(method, srv.URL+path, nil)
		req.Host = "localhost"
		req.Header.Set("Cookie", cookie)
		resp, err := noRedirectClient().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode, resp.Header.Get("Set-Cookie")
	}
	if got, _ := do(http.MethodGet, "/account", "__Host-bhUsid="+token); got != http.StatusOK {
		t.Fatalf("__Host- session on /account: %d, want 200", got)
	}
	if got, _ := do(http.MethodGet, "/account", "bhUsid="+token); got == http.StatusOK {
		t.Fatal("a bare (plantable) session cookie was honoured")
	}
	_, sc := do(http.MethodPost, "/logout", "__Host-bhUsid="+token)
	if !strings.HasPrefix(sc, "__Host-bhUsid=;") {
		t.Errorf("logout did not clear the __Host- cookie: %q", sc)
	}
	if got, _ := do(http.MethodGet, "/account", "__Host-bhUsid="+token); got == http.StatusOK {
		t.Error("session survived logout")
	}
}
