package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jtarchie/topbanana/internal/build"
	"github.com/jtarchie/topbanana/internal/sandbox"
)

// TestPreviewToken_DiesWithSiteAndAccess: a canvas token must not read the slug's next private site, nor outlive the minter's access.
func TestPreviewToken_DiesWithSiteAndAccess(t *testing.T) {
	t.Parallel()
	r := newReuseRig(t, 0)
	ctx := context.Background()
	r.user(t, "alice@reuse.test")
	r.user(t, "carol@reuse.test")
	const slug = "secretsite"
	r.seedSite(t, slug, build.SiteMeta{OwnerID: "alice@reuse.test", Private: true, Collaborators: []string{"carol@reuse.test"}})

	aliceTok := r.s.mintPreviewToken(slug, "alice@reuse.test")
	carolTok := r.s.mintPreviewToken(slug, "carol@reuse.test")
	if !r.s.validPreviewToken(ctx, slug, aliceTok) || !r.s.validPreviewToken(ctx, slug, carolTok) {
		t.Fatal("fresh tokens should validate")
	}

	// Carol is removed: her token stops working.
	r.s.registry.setCollaborators(slug, nil)
	if r.s.validPreviewToken(ctx, slug, carolTok) {
		t.Error("removed collaborator's token still validates")
	}

	// Delete and re-create, even under the same owner: the token belongs to the old incarnation.
	_, err := r.s.deleteApp(ctx, slug)
	if err != nil {
		t.Fatalf("deleteApp: %v", err)
	}
	r.s.build.Revive(slug) // the next owner's claimSlug
	r.seedSite(t, slug, build.SiteMeta{OwnerID: "alice@reuse.test", Private: true})
	if r.s.validPreviewToken(ctx, slug, aliceTok) {
		t.Error("token minted for the deleted site validates on its successor")
	}
}

// Audit (high): /sp is the other admin-origin mount; a function behind a preview token must not see the viewer's session either.
func TestPreviewMount_FunctionSeesNoAdminCredentials(t *testing.T) {
	t.Parallel()
	r := newReuseRig(t, 0)
	r.s.sandbox = sandbox.New(sandbox.Config{})
	ctx := context.Background()
	r.user(t, "alice@reuse.test")
	const slug = "spcred"
	r.seedSite(t, slug, build.SiteMeta{OwnerID: "alice@reuse.test", EnablesFunctions: true})
	err := r.store.Write(ctx, slug, "functions/echo.js", `module.exports = function (request) { return response.text(String(request.headers.cookie || "") + "|" + String(request.headers.authorization || "")); };`, "text/javascript", nil)
	if err != nil {
		t.Fatal(err)
	}
	tok := r.s.mintPreviewToken(slug, "alice@reuse.test")

	req := httptest.NewRequest(http.MethodGet, "/sp/"+slug+"/"+tok+"/api/echo", nil)
	req.Host = "localhost"
	req.Header.Set("Cookie", "__Host-bhAsid=admin-session")
	req.Header.Set("Authorization", "Bearer platform-token")
	rec := httptest.NewRecorder()
	r.e.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Body.String() != "|" {
		t.Errorf("/sp function saw credentials: %d %q", rec.Code, rec.Body.String())
	}
}
