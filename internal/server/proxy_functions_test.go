package server_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jtarchie/topbanana/internal/snapshot"
)

// TestProxyRefusesFunctionSource: a site's server-side handlers are code, not assets, on the site host and on the /s/ mount alike.
func TestProxyRefusesFunctionSource(t *testing.T) {
	st := minioStore(t)
	ctx := context.Background()
	snapSvc := snapshot.New(st, 0)
	slug := "fn-" + freshSlug(t)
	cleanupSlug(t, ctx, st, snapSvc, slug)
	mustWrite(t, ctx, st, slug, "index.html", "<html><body>home</body></html>", "text/html; charset=utf-8")
	mustWrite(t, ctx, st, slug, "functions/submit.js", "const SECRET = 'handler-source';", "text/javascript")

	srv := httptest.NewServer(buildServer(t, st, snapSvc))
	t.Cleanup(srv.Close)

	for _, tc := range []struct{ host, path string }{
		{slug + ".localhost", "/functions/submit.js"},
		{"localhost", "/s/" + slug + "/functions/submit.js"},
	} {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+tc.path, nil)
		req.Host = tc.host
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("GET %s: %v", tc.path, err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound || strings.Contains(string(body), "handler-source") {
			t.Errorf("%s%s = %d %q, want 404 without the source", tc.host, tc.path, resp.StatusCode, body)
		}
	}
}
