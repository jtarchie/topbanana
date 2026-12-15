package server_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/jtarchie/topbanana/auth"
	"github.com/jtarchie/topbanana/internal/build"
	"github.com/jtarchie/topbanana/internal/snapshot"
)

// A sibling tenant page (same site, other origin) auto-submitting a form must not mutate anything as the signed-in admin.
func TestAdminOriginGuard_RefusesSiblingOrigin(t *testing.T) {
	st := minioStore(t)
	rig := newPrivateRig(t, st, snapshot.New(st, 0))
	srv := httptest.NewServer(rig.handler)
	t.Cleanup(srv.Close)
	ctx := context.Background()
	const victim = "victim@test"
	err := rig.auth.Users.Save(ctx, &auth.User{Email: victim, Role: auth.RoleAdmin, Created: time.Now().UTC()})
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	cookie := rig.session(t, victim, auth.RoleAdmin)
	super := rig.session(t, testAdminUser, auth.RoleSuperAdmin)

	post := func(path string, ck *http.Cookie, form url.Values, hdr map[string]string) int {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, srv.URL+path, strings.NewReader(form.Encode()))
		if err != nil {
			t.Fatal(err)
		}
		req.Host = "localhost"
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		if ck != nil {
			req.AddCookie(ck)
		}
		resp, err := noRedirectClient().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}

	sibling := map[string]string{"Origin": "http://evil.localhost"}
	if got := post("/account/passkeys/enroll", cookie, nil, sibling); got != http.StatusForbidden {
		t.Errorf("enroll from sibling origin: got %d want 403", got)
	}
	if got := post("/account/passkeys/enroll", cookie, nil, map[string]string{"Sec-Fetch-Site": "same-site"}); got != http.StatusForbidden {
		t.Errorf("enroll with Sec-Fetch-Site same-site: got %d want 403", got)
	}
	if u, _ := rig.auth.Users.Load(ctx, victim); u.MayEnroll(time.Now()) {
		t.Fatal("a cross-origin POST opened an enrollment window")
	}
	quota := url.Values{"_method": {"PATCH"}, "max_apps": {"99"}}
	if got := post("/admin/users/"+url.PathEscape(victim)+"/quotas", super, quota, sibling); got != http.StatusForbidden {
		t.Errorf("method-overridden quota PATCH from sibling origin: got %d want 403", got)
	}

	same := map[string]string{"Origin": "http://localhost", "Sec-Fetch-Site": "same-origin"}
	if got := post("/account/passkeys/enroll", cookie, nil, same); got != http.StatusNoContent {
		t.Errorf("same-origin enroll: got %d want 204", got)
	}
	// Bearer and public-client endpoints carry no ambient credential, so a foreign Origin is not a reason to refuse them.
	if got := post("/oauth/token", nil, url.Values{"grant_type": {"nope"}}, sibling); got == http.StatusForbidden {
		t.Errorf("/oauth/token refused on Origin; MCP clients must keep working")
	}
}

// Admin pages could be framed by any origin (clickjacking); only the consent page refused.
func TestAdminHost_RefusesCrossOriginFraming(t *testing.T) {
	st := minioStore(t)
	rig := newPrivateRig(t, st, snapshot.New(st, 0))
	for host, want := range map[string]string{"localhost": "SAMEORIGIN", "nosuch.localhost": ""} {
		req := httptest.NewRequest(http.MethodGet, "/login", nil)
		req.Host = host
		rec := httptest.NewRecorder()
		rig.handler.ServeHTTP(rec, req)
		if got := rec.Header().Get("X-Frame-Options"); got != want {
			t.Errorf("%s: X-Frame-Options = %q, want %q", host, got, want)
		}
	}
}

// Audit (low): the exemption matched "/upload/ticket" exactly, which is also the session-authenticated upload to a site named "ticket".
func TestAdminOriginGuard_TicketSlugNotExempt(t *testing.T) {
	st := minioStore(t)
	ctx := context.Background()
	snapSvc := snapshot.New(st, 0)
	cleanupSlug(t, ctx, st, snapSvc, "ticket")
	writeMeta(t, ctx, st, "ticket", build.SiteMeta{Template: "blank", OwnerID: testAdminUser})
	rig := newPrivateRig(t, st, snapSvc)
	cookie := rig.session(t, testAdminUser, auth.RoleSuperAdmin)

	post := func(path string, ck *http.Cookie) int {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader("x"))
		req.Host = "localhost"
		req.Header.Set("Origin", "http://evil.localhost")
		req.Header.Set("Sec-Fetch-Site", "same-site")
		if ck != nil {
			req.AddCookie(ck)
		}
		rec := httptest.NewRecorder()
		rig.handler.ServeHTTP(rec, req)
		return rec.Code
	}

	if got := post("/upload/ticket", cookie); got != http.StatusForbidden {
		t.Errorf("cookie upload to site 'ticket' from a sibling origin: %d, want 403", got)
	}
	// The bearerless routes the exemption exists for still pass the guard.
	for _, p := range []string{"/upload/ticket/some-token", "/mcp", "/mcp/x", "/oauth/token", "/oauth/register"} {
		if got := post(p, nil); got == http.StatusForbidden {
			t.Errorf("%s refused on Origin; it carries no ambient credential", p)
		}
	}
}
