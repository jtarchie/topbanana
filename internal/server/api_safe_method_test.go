package server_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/jtarchie/topbanana/internal/build"
	"github.com/jtarchie/topbanana/internal/snapshot"
)

// Audit (medium): GET/HEAD/OPTIONS skip Turnstile and the origin check, but their body was still parsed into request.form, so a scripted GET stored a submission a POST would have been refused.
func TestAPIHandler_SafeMethodBodyIgnored(t *testing.T) {
	st := minioStore(t)
	ctx := context.Background()
	slug := "safebody-" + freshSlug(t)
	snapSvc := snapshot.New(st, 0)
	cleanupSlug(t, ctx, st, snapSvc, slug)
	submit, err := os.ReadFile("../templates/sites/contact-form/skeleton/functions/submit.js")
	if err != nil {
		t.Fatal(err)
	}
	mustWrite(t, ctx, st, slug, "functions/submit.js", string(submit), "text/javascript")
	mustWrite(t, ctx, st, slug, "functions/cors.js", `module.exports = function (request) {
		return { status: 204, headers: { "Access-Control-Allow-Origin": "*", "Access-Control-Allow-Methods": request.method } };
	};`, "text/javascript")
	writeMeta(t, ctx, st, slug, build.SiteMeta{OwnerID: testAdminUser, EnablesFunctions: true, TurnstileSecret: "s3cret"})
	h := buildServerWithSandbox(t, st, snapSvc)

	do := func(method, path, body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Host = slug + ".localhost"
		if body != "" {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	const form = "name=bot&email=bot%40example.com&message=spam"
	if got := do(http.MethodPost, "/api/submit", form).Code; got != http.StatusForbidden {
		t.Fatalf("POST without origin/token: %d, want 403", got)
	}
	for _, m := range []string{http.MethodGet, "get", http.MethodHead, http.MethodOptions} {
		if got := do(m, "/api/submit", form).Code; got == http.StatusSeeOther {
			t.Errorf("%s with a form body stored a submission past Turnstile", m)
		}
	}
	// A bodiless preflight still reaches the function: a3b59d7's CORS headers depend on it.
	rec := do(http.MethodOptions, "/api/cors", "")
	if rec.Code != http.StatusNoContent || rec.Header().Get("Access-Control-Allow-Methods") != http.MethodOptions {
		t.Errorf("preflight: %d %v", rec.Code, rec.Header())
	}
}
