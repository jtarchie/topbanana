package server_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jtarchie/topbanana/internal/build"
	"github.com/jtarchie/topbanana/internal/snapshot"
)

// pathMountGet fetches a path on the admin host, where /s/ mounts tenant content.
func pathMountGet(t *testing.T, h http.Handler, path string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Host = "localhost"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// Audit (high): /s/ served tenant SVG/XHTML (and function HTML) on the admin origin with no sandbox CSP, so their script ran as the admin origin.
func TestPathMount_EveryResponseIsSandboxed(t *testing.T) {
	st := minioStore(t)
	ctx := context.Background()
	slug := "mount-" + freshSlug(t)
	snapSvc := snapshot.New(st, 0)
	cleanupSlug(t, ctx, st, snapSvc, slug)
	mustWrite(t, ctx, st, slug, "index.html", "<h1>hi</h1>", "text/html")
	mustWrite(t, ctx, st, slug, "evil.svg", `<svg xmlns="http://www.w3.org/2000/svg"><script>fetch('/admin/users')</script></svg>`, "image/svg+xml")
	mustWrite(t, ctx, st, slug, "evil.xhtml", `<html xmlns="http://www.w3.org/1999/xhtml"><script>1</script></html>`, "application/xhtml+xml")
	mustWrite(t, ctx, st, slug, "functions/page.js", `module.exports = function () { return response.html("<script>1</script>"); };`, "text/javascript")
	writeMeta(t, ctx, st, slug, build.SiteMeta{OwnerID: testAdminUser, EnablesFunctions: true})
	h := buildServerWithSandbox(t, st, snapSvc)

	for _, p := range []string{"/", "/evil.svg", "/evil.xhtml", "/api/page"} {
		res := pathMountGet(t, h, "/s/"+slug+p)
		if res.Code != http.StatusOK {
			t.Errorf("%s: status %d", p, res.Code)
			continue
		}
		if got := res.Header().Get("Content-Security-Policy"); !strings.HasPrefix(got, "sandbox allow-scripts allow-forms;") {
			t.Errorf("%s: CSP = %q, want the path-mount sandbox", p, got)
		}
		if got := res.Header().Get("X-Content-Type-Options"); got != "nosniff" {
			t.Errorf("%s: X-Content-Type-Options = %q", p, got)
		}
	}
}

// Audit (medium): a function's headers were copied verbatim, so it could plant Set-Cookie (parent Domain, or host-only on the admin origin via /s/) or replace the sandbox CSP.
func TestFunctionHeaders_Allowlisted(t *testing.T) {
	st := minioStore(t)
	ctx := context.Background()
	slug := "fnhdr-" + freshSlug(t)
	snapSvc := snapshot.New(st, 0)
	cleanupSlug(t, ctx, st, snapSvc, slug)
	mustWrite(t, ctx, st, slug, "functions/hdr.js", `module.exports = function () {
		return { status: 200, contentType: "text/html", body: "<p>x</p>", headers: {
			"Set-Cookie": "probe=planted; Path=/; Domain=localhost",
			"content-security-policy": "default-src *",
			"Cross-Origin-Opener-Policy": "unsafe-none",
			"X-Injected": "1",
			"Content-Disposition": "attachment; filename=orders.csv",
			"Cache-Control": "public, max-age=86400",
			"Access-Control-Allow-Origin": "*",
			"Access-Control-Allow-Credentials": "true",
		} };
	};`, "text/javascript")
	mustWrite(t, ctx, st, slug, "functions/go.js", `module.exports = function () { return response.redirect("/thanks.html"); };`, "text/javascript")
	writeMeta(t, ctx, st, slug, build.SiteMeta{OwnerID: testAdminUser, EnablesFunctions: true})
	h := buildServerWithSandbox(t, st, snapSvc)

	for _, base := range []string{"/s/" + slug, ""} {
		req := httptest.NewRequest(http.MethodGet, base+"/api/hdr", nil)
		req.Host = "localhost"
		if base == "" {
			req.Host = slug + ".localhost"
		}
		res := httptest.NewRecorder()
		h.ServeHTTP(res, req)
		if res.Code != http.StatusOK {
			t.Fatalf("%q: status %d", base, res.Code)
		}
		hdr := res.Header()
		for _, k := range []string{"Set-Cookie", "X-Injected", "Cross-Origin-Opener-Policy", "Access-Control-Allow-Credentials"} {
			if v := hdr.Get(k); v != "" {
				t.Errorf("%q: function set %s: %q", base, k, v)
			}
		}
		if got := hdr.Get("Content-Security-Policy"); base != "" && !strings.HasPrefix(got, "sandbox ") {
			t.Errorf("%q: function replaced the sandbox CSP: %q", base, got)
		}
		if got := hdr.Get("Cache-Control"); got != "no-store, private" {
			t.Errorf("%q: Cache-Control = %q, want no-store kept", base, got)
		}
		if got := hdr.Get("Access-Control-Allow-Origin"); got != "*" {
			t.Errorf("%q: CORS origin dropped: %q", base, got)
		}
		if got := hdr.Get("Content-Disposition"); got != "attachment; filename=orders.csv" {
			t.Errorf("%q: Content-Disposition dropped: %q", base, got)
		}
	}

	res := pathMountGet(t, h, "/s/"+slug+"/api/go")
	if res.Code != http.StatusSeeOther || res.Header().Get("Location") != "/thanks.html" {
		t.Errorf("redirect: %d Location=%q", res.Code, res.Header().Get("Location"))
	}
}

// Audit (high): /s/ runs tenant functions on the admin origin, so the visitor's admin session cookie reached request.headers.
func TestPathMount_FunctionSeesNoAdminCredentials(t *testing.T) {
	st := minioStore(t)
	ctx := context.Background()
	slug := "fncred-" + freshSlug(t)
	snapSvc := snapshot.New(st, 0)
	cleanupSlug(t, ctx, st, snapSvc, slug)
	mustWrite(t, ctx, st, slug, "functions/echo.js", `module.exports = function (request) {
		var h = request.headers;
		return response.json({ cookie: h.cookie || null, auth: h.authorization || null, proxy: h["proxy-authorization"] || null, other: h["x-other"] || null });
	};`, "text/javascript")
	writeMeta(t, ctx, st, slug, build.SiteMeta{OwnerID: testAdminUser, EnablesFunctions: true})
	h := buildServerWithSandbox(t, st, snapSvc)

	get := func(host, path string) string {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Host = host
		req.Header.Set("Cookie", "__Host-bhAsid=admin-session; bhUsid=user-session")
		req.Header.Set("Authorization", "Bearer platform-token")
		req.Header.Set("Proxy-Authorization", "Basic cHJveHk=")
		req.Header.Set("X-Other", "kept")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s%s: status %d: %s", host, path, rec.Code, rec.Body.String())
		}
		return rec.Body.String()
	}

	if got := get("localhost", "/s/"+slug+"/api/echo"); got != `{"auth":null,"cookie":null,"other":"kept","proxy":null}` {
		t.Errorf("/s/ mount handed credentials to the function: %s", got)
	}
	// The site's own host: its cookies and bearer callers are the site's, never the admin origin's.
	if got := get(slug+".localhost", "/api/echo"); !strings.Contains(got, `"cookie":"__Host-bhAsid=admin-session; bhUsid=user-session"`) || !strings.Contains(got, `"auth":"Bearer platform-token"`) {
		t.Errorf("site host lost its own headers: %s", got)
	}
}
