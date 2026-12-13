package server_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jtarchie/topbanana/internal/build"
	"github.com/jtarchie/topbanana/internal/snapshot"
)

// Audit (low): per-site function state had no size cap; anonymous submissions grew the blob every call loads and rewrites.
func TestAPIState_RefusesWritePastCap(t *testing.T) {
	st := minioStore(t)
	ctx := context.Background()
	slug := "statecap-" + freshSlug(t)
	snapSvc := snapshot.New(st, 0)
	cleanupSlug(t, ctx, st, snapSvc, slug)
	mustWrite(t, ctx, st, slug, "functions/fill.js", `module.exports = function () { var s = "x"; while (s.length < 1000000) { s += s; } kv.put("big:" + kv.incr("n"), s); return response.text("ok"); };`, "text/javascript")
	mustWrite(t, ctx, st, slug, "functions/small.js", `module.exports = function () { kv.incr("n"); return response.text("ok"); };`, "text/javascript")
	writeMeta(t, ctx, st, slug, build.SiteMeta{OwnerID: testAdminUser, EnablesFunctions: true})
	h := buildServerWithSandbox(t, st, snapSvc)

	get := func(name string) int {
		req := httptest.NewRequest(http.MethodGet, "/api/"+name, nil)
		req.Host = slug + ".localhost"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	// Two calls of 1 MiB each: one sandbox call stays inside the CPU budget, the pair crosses the 2 MiB cap.
	if code := get("fill"); code != http.StatusOK {
		t.Fatalf("first 1 MiB write: got %d want 200", code)
	}
	if code := get("fill"); code != http.StatusInsufficientStorage {
		t.Errorf("oversized write: got %d want 507", code)
	}
	if code := get("small"); code != http.StatusOK {
		t.Errorf("small write after refusal: got %d want 200", code)
	}
}
