package server

import (
	"context"
	"testing"

	"github.com/jtarchie/topbanana/internal/build"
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
