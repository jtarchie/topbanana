package server

import (
	"context"
	"errors"
	"sync"
	"testing"

	adkmodel "google.golang.org/adk/v2/model"

	"github.com/jtarchie/topbanana/auth"
	"github.com/jtarchie/topbanana/auth/blob"
	"github.com/jtarchie/topbanana/internal/build"
	"github.com/jtarchie/topbanana/internal/events"
	"github.com/jtarchie/topbanana/internal/model"
	"github.com/jtarchie/topbanana/internal/quotas"
	"github.com/jtarchie/topbanana/internal/state"
	"github.com/jtarchie/topbanana/internal/storetest"
)

// TestStoreUploadedAsset_CaptionsWithUsersVisionModel: an admin-pinned vision model must be the one that sees the uploader's image.
func TestStoreUploadedAsset_CaptionsWithUsersVisionModel(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := storetest.New(t, 0)
	authSvc, err := auth.New(auth.Config{Blobs: blob.NewMemory(), Domain: "localhost", SuperAdminEmail: "admin@cap.test", InsecureCookies: true})
	if err != nil {
		t.Fatalf("auth.New: %v", err)
	}
	t.Cleanup(func() { _ = authSvc.Close() })
	tracker := events.NewTracker()
	t.Cleanup(tracker.Close)

	var mu sync.Mutex
	var asked []string
	svc := build.NewWithConfig(build.Config{
		Store:   st,
		Events:  tracker,
		TierMap: model.TierMap{model.TierAuthor: "operator/author", model.TierVision: "operator/vision"},
		LLMFactory: func(_ context.Context, id string) (adkmodel.LLM, error) {
			mu.Lock()
			defer mu.Unlock()
			asked = append(asked, id)
			return nil, errors.New("no model in tests")
		},
	})
	_, s := New(Deps{Store: st, Build: svc, Events: tracker, State: state.NewMemory(), Auth: authSvc, Domain: "localhost", Port: "8080"})

	const email = "pinned@cap.test"
	_, err = authSvc.InjectTestSession(ctx, email, auth.RoleAdmin)
	if err != nil {
		t.Fatalf("inject: %v", err)
	}
	u, err := authSvc.Users.Load(ctx, email)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	u.Meta, err = quotas.Encode(quotas.Quotas{AllowedModels: model.TierMap{model.TierVision: "pinned/vision"}})
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	err = authSvc.Users.Save(ctx, u)
	if err != nil {
		t.Fatalf("save: %v", err)
	}
	const slug = "caption-tier"
	err = svc.WriteMeta(ctx, slug, build.SiteMeta{OwnerID: email})
	if err != nil {
		t.Fatalf("meta: %v", err)
	}
	s.registry.rebuildIndexesLogging(ctx)

	png := append([]byte("\x89PNG\r\n\x1a\n"), make([]byte, 64)...)
	_, err = s.storeUploadedAsset(ctx, slug, email, "pic.png", png)
	if err != nil {
		t.Fatalf("upload: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(asked) != 1 || asked[0] != "pinned/vision" {
		t.Fatalf("caption asked for %v, want [pinned/vision]", asked)
	}
}
