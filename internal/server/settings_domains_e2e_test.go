package server_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/jtarchie/topbanana/internal/build"
	"github.com/jtarchie/topbanana/internal/server"
	"github.com/jtarchie/topbanana/internal/snapshot"
)

type mutableResolver struct{ cnames map[string]string }

func (r *mutableResolver) LookupHost(ctx context.Context, host string) ([]string, error) {
	return cnameResolver(r.cnames).LookupHost(ctx, host)
}

func (r *mutableResolver) LookupCNAME(ctx context.Context, host string) (string, error) {
	return cnameResolver(r.cnames).LookupCNAME(ctx, host)
}

func (r *mutableResolver) LookupTXT(ctx context.Context, host string) ([]string, error) {
	return cnameResolver(r.cnames).LookupTXT(ctx, host)
}

// The settings form is the audit's own entrypoint: an unproven host is parked and shown with its TXT, and saving after DNS is up routes it.
func TestSettingsForm_DomainNeedsProof(t *testing.T) {
	st := minioStore(t)
	ctx := context.Background()
	snapSvc := snapshot.New(st, 0)
	slug := "dom-" + freshSlug(t)
	cleanupSlug(t, ctx, st, snapSvc, slug)
	mustWrite(t, ctx, st, slug, "index.html", "<h1>DOMAIN-SITE</h1>", "text/html")
	writeMeta(t, ctx, st, slug, build.SiteMeta{Template: "blank", OwnerID: testAdminUser})

	res := &mutableResolver{cnames: map[string]string{}}
	handler := buildServerWithRunnerAndInfo(t, st, snapSvc, nil, server.SystemInfo{}, func(d *server.Deps) { d.Resolver = res })
	httpSrv := httptest.NewServer(handler)
	t.Cleanup(httpSrv.Close)
	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

	do := func(method, path, host string, body io.Reader) *http.Response {
		t.Helper()
		req, err := http.NewRequest(method, httpSrv.URL+path, body)
		if err != nil {
			t.Fatal(err)
		}
		req.Host = host
		if body != nil {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		req.AddCookie(testSessionCookie)
		resp, err := noRedirect.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	save := func() {
		t.Helper()
		resp := do(http.MethodPost, "/settings/"+slug, "localhost", strings.NewReader(url.Values{"domains": {"www.owned.example"}}.Encode()))
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusSeeOther {
			t.Fatalf("settings status %d; want 303", resp.StatusCode)
		}
	}

	save()
	meta := readSiteMeta(t, ctx, st, slug)
	if len(meta.Domains) != 0 || !slices.Equal(meta.PendingDomains, []string{"www.owned.example"}) {
		t.Fatalf("unproven save: domains=%v pending=%v; want pending only", meta.Domains, meta.PendingDomains)
	}
	resp := do(http.MethodGet, "/", "www.owned.example", nil)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unproven host served %d; want 404", resp.StatusCode)
	}
	resp = do(http.MethodGet, "/manage/"+slug, "localhost", nil)
	page, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if !strings.Contains(string(page), "topbanana-verify=") || !strings.Contains(string(page), "_topbanana.www") {
		t.Fatalf("manage page does not show the verification TXT")
	}

	res.cnames["www.owned.example"] = slug + ".localhost"
	save()
	meta = readSiteMeta(t, ctx, st, slug)
	if !slices.Equal(meta.Domains, []string{"www.owned.example"}) || len(meta.PendingDomains) != 0 {
		t.Fatalf("proven save: domains=%v pending=%v; want routed", meta.Domains, meta.PendingDomains)
	}
	resp = do(http.MethodGet, "/", "www.owned.example", nil)
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if !strings.Contains(string(body), "DOMAIN-SITE") {
		t.Fatalf("verified host did not serve the site: %d %s", resp.StatusCode, body)
	}
}
