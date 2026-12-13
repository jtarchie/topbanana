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
