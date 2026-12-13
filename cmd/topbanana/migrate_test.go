package main

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/jtarchie/topbanana/auth"
	"github.com/jtarchie/topbanana/auth/blob"
	"github.com/jtarchie/topbanana/internal/build"
	"github.com/jtarchie/topbanana/internal/events"
	"github.com/jtarchie/topbanana/internal/snapshot"
	"github.com/jtarchie/topbanana/internal/storetest"
)

// Audit: boot migration reassigned owned sites with an empty template and rewrote an unreadable sidecar as zero meta, publishing a private site.
func TestMigrateOwnership_PreservesOwnedAndUnreadableSidecars(t *testing.T) {
	ctx := context.Background()
	st := storetest.New(t, 0)
	tracker := events.NewTracker()
	t.Cleanup(tracker.Close)
	svc := build.New(st, nil, tracker, snapshot.New(st, 0))
	a, err := auth.New(auth.Config{Blobs: blob.NewMemory(), Domain: "localhost", SuperAdminEmail: "admin@local", InsecureCookies: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })

	emptyTpl, bad, unowned := storetest.FreshSlug(t, "mig"), storetest.FreshSlug(t, "mig"), storetest.FreshSlug(t, "mig")
	owned, _ := json.Marshal(build.SiteMeta{OwnerID: "bob@example.test", Private: true})
	const badBody = `{"owner_id": "bob@example.test", "private": true,`
	for slug, meta := range map[string]string{emptyTpl: string(owned), bad: badBody} {
		err := st.Write(ctx, slug, build.MetaFile, meta, "application/json", nil)
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, slug := range []string{emptyTpl, bad, unowned} {
		err := st.Write(ctx, slug, "index.html", "<h1>a</h1>", "text/html", nil)
		if err != nil {
			t.Fatal(err)
		}
	}

	err = a.MigrateOwnership(ctx, &storeAppLister{s: st}, &buildMetaAdapter{b: svc})
	if err != nil {
		t.Fatalf("migrate must not abort boot over one bad sidecar: %v", err)
	}
	if got := svc.ReadMeta(ctx, emptyTpl); got.OwnerID != "bob@example.test" || !got.Private {
		t.Errorf("empty-template site rewritten: %+v", got)
	}
	obj, err := st.Read(ctx, bad, build.MetaFile)
	if err != nil || obj.Content != badBody {
		t.Errorf("unreadable sidecar was rewritten: %q (%v)", obj.Content, err)
	}
	if got := svc.ReadMeta(ctx, unowned); got.OwnerID != "admin@local" {
		t.Errorf("unowned site not assigned: %+v", got)
	}
}
