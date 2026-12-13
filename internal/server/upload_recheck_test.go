package server

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/jtarchie/topbanana/internal/build"
	"github.com/labstack/echo/v5"
)

// TestStoreUploadedAsset_RechecksAccessBeforeWrite: authorization at entry must not carry a removed collaborator's slow upload to commit.
func TestStoreUploadedAsset_RechecksAccessBeforeWrite(t *testing.T) {
	t.Parallel()
	r := newReuseRig(t, 0)
	ctx := context.Background()
	r.user(t, "owner@reuse.test")
	r.user(t, "gone@reuse.test")
	const slug = "upload-revoke"
	r.seedSite(t, slug, build.SiteMeta{OwnerID: "owner@reuse.test"})

	png := append([]byte("\x89PNG\r\n\x1a\n"), make([]byte, 64)...)
	_, err := r.s.storeUploadedAsset(ctx, slug, "gone@reuse.test", "revoked.png", png)
	var he *echo.HTTPError
	if !errors.As(err, &he) || he.Code != http.StatusNotFound {
		t.Fatalf("upload by a non-collaborator = %v, want 404", err)
	}
	obj, err := r.store.Read(ctx, slug, "assets/revoked.png")
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if obj.Content != "" {
		t.Fatal("revoked upload was written")
	}
	_, err = r.s.storeUploadedAsset(ctx, slug, "owner@reuse.test", "kept.png", png)
	if err != nil {
		t.Fatalf("owner upload: %v", err)
	}
}
