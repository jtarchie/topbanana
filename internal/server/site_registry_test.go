package server

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/jtarchie/topbanana/internal/build"
	"github.com/jtarchie/topbanana/internal/events"
	"github.com/jtarchie/topbanana/internal/snapshot"
	"github.com/jtarchie/topbanana/internal/storetest"
)

// Audit (low): rebuildIndexes took ReadMeta's zero value on a failed read, so one unreadable sidecar published a private site until the next rebuild.
func TestRebuildIndexes_UnreadableSidecarFailsClosed(t *testing.T) {
	ctx := context.Background()
	st := storetest.New(t, 0)
	tracker := events.NewTracker()
	t.Cleanup(tracker.Close)
	reg := newSiteRegistry(st, build.New(st, nil, tracker, snapshot.New(st, 0)), "localhost")

	known, fresh := storetest.FreshSlug(t, "reg"), storetest.FreshSlug(t, "reg")
	good, _ := json.Marshal(build.SiteMeta{OwnerID: "owner@test", Private: true, Domains: []string{"shop.example.test"}})
	err := st.Write(ctx, known, "index.html", "<h1>x</h1>", "text/html", nil)
	if err != nil {
		t.Fatal(err)
	}
	err = st.Write(ctx, known, build.MetaFile, string(good), "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	err = reg.rebuildIndexes(ctx)
	if err != nil {
		t.Fatal(err)
	}

	// fresh appears after the first sweep, so the registry has nothing to carry forward for it.
	err = st.Write(ctx, fresh, "index.html", "<h1>x</h1>", "text/html", nil)
	if err != nil {
		t.Fatal(err)
	}
	const truncated = `{"owner_id": "owner@test", "private": true,`
	for _, slug := range []string{known, fresh} {
		err := st.Write(ctx, slug, build.MetaFile, truncated, "application/json", nil)
		if err != nil {
			t.Fatal(err)
		}
	}
	err = reg.rebuildIndexes(ctx)
	if err != nil {
		t.Fatal(err)
	}

	if !reg.isPrivate(known) || reg.ownerOf(known) != "owner@test" {
		t.Errorf("known slug lost its previous entries: private=%v owner=%q", reg.isPrivate(known), reg.ownerOf(known))
	}
	if got, ok := reg.lookupCustomDomain("shop.example.test"); !ok || got != known {
		t.Errorf("known slug lost its domain: %q %v", got, ok)
	}
	if !reg.isPrivate(fresh) {
		t.Error("an unreadable sidecar with no previous entry must be treated as private")
	}
}
