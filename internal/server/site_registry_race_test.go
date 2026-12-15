package server

import (
	"context"
	"testing"

	"github.com/jtarchie/topbanana/internal/build"
)

// TestRebuildIndexes_KeepsWritesMadeDuringTheSweep: a rebuild that read the bucket before a create or a share change must not install over it.
func TestRebuildIndexes_KeepsWritesMadeDuringTheSweep(t *testing.T) {
	t.Parallel()
	r := newReuseRig(t, 0)
	ctx := context.Background()
	const owner = "owner@race.test"
	r.seedSite(t, "shared", build.SiteMeta{OwnerID: owner, Collaborators: []string{"gone@race.test"}})

	r.s.registry.afterScan = func() {
		r.s.registry.afterScan = nil
		// What claimSlug and the collaborator handler do once their sidecar write lands.
		err := r.s.build.CreateMeta(ctx, "fresh", build.SiteMeta{OwnerID: owner})
		if err != nil {
			t.Errorf("create: %v", err)
		}
		r.s.registry.markSlug("fresh")
		r.s.registry.setOwner("fresh", owner)
		_, err = r.s.build.UpdateMeta(ctx, "shared", func(m *build.SiteMeta) { m.Collaborators = nil })
		if err != nil {
			t.Errorf("update: %v", err)
		}
		r.s.registry.setCollaborators("shared", nil)
	}
	r.s.registry.rebuildIndexesLogging(ctx)

	if got := r.s.registry.countAppsFor(owner); got != 2 {
		t.Errorf("owner has %d apps indexed, want 2", got)
	}
	if !r.s.registry.slugExists("fresh") {
		t.Error("fresh slug dropped from the index")
	}
	if r.s.registry.canAccess("shared", "gone@race.test") {
		t.Error("removed collaborator restored by a stale rebuild")
	}
}

// TestRebuildIndexes_OlderRebuildDoesNotInstallLast: of two overlapping rebuilds, the one that began later wins.
func TestRebuildIndexes_OlderRebuildDoesNotInstallLast(t *testing.T) {
	t.Parallel()
	r := newReuseRig(t, 0)
	ctx := context.Background()
	r.seedSite(t, "flip", build.SiteMeta{OwnerID: "o@race.test"})

	r.s.registry.afterScan = func() {
		r.s.registry.afterScan = nil
		_, err := r.s.build.UpdateMeta(ctx, "flip", func(m *build.SiteMeta) { m.Private = true })
		if err != nil {
			t.Errorf("update: %v", err)
		}
		r.s.registry.rebuildIndexesLogging(ctx)
	}
	r.s.registry.rebuildIndexesLogging(ctx)

	if !r.s.registry.isPrivate("flip") {
		t.Error("a rebuild that began before the private flip installed over the one after it")
	}
}
