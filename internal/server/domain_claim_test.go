package server

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sync"
	"testing"

	"github.com/jtarchie/topbanana/internal/build"
	"github.com/jtarchie/topbanana/internal/store"
)

func newDomainTestServer(t *testing.T) (*Server, *store.Store) {
	t.Helper()
	st, err := store.NewInMemory(16)
	if err != nil {
		t.Fatal(err)
	}
	b := build.New(st, nil, nil, nil)
	s := &Server{store: st, build: b, domain: "localhost", registry: newSiteRegistry(st, b, "localhost")}
	return s, st
}

func seedSidecar(t *testing.T, st *store.Store, slug string, meta build.SiteMeta) {
	t.Helper()
	body, err := json.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Write(context.Background(), slug, build.MetaFile, string(body), "application/json", nil); err != nil {
		t.Fatal(err)
	}
}

// A trailing dot is the same DNS host, so "localhost." must hit the overlap guard like "localhost".
func TestClaimDomain_TrailingDotIsThePlatformDomain(t *testing.T) {
	t.Parallel()
	s, _ := newDomainTestServer(t)
	for _, raw := range []string{"localhost.", "evil.localhost.", "EVIL.LOCALHOST..", "evil.localhost.:443"} {
		if host, err := s.claimDomain(raw, "squat"); err == nil {
			t.Errorf("claimDomain(%q) = %q; want refused as the platform domain", raw, host)
		}
	}
	host, err := s.claimDomain("Shop.Example.", "squat")
	if err != nil || host != "shop.example" {
		t.Errorf("claimDomain(Shop.Example.) = %q, %v; want the canonical host", host, err)
	}
}

// Sidecars claimed before the fix still hold "localhost."; canonicalizing alone would route the apex to a tenant.
func TestRebuildIndexes_LegacyDottedDomains(t *testing.T) {
	t.Parallel()
	s, st := newDomainTestServer(t)
	seedSidecar(t, st, "squat", build.SiteMeta{OwnerID: "a@example.com", Domains: []string{"localhost.", "x.localhost.", "Shop.Example."}, MailEnabled: true})
	if err := s.registry.rebuildIndexes(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, h := range []string{"localhost", "localhost.", "x.localhost", "x.localhost."} {
		if slug, ok := s.registry.lookupCustomDomain(h); ok {
			t.Errorf("lookupCustomDomain(%q) = %q; a platform host must never route to a tenant", h, slug)
		}
	}
	if slug, _, ok := s.MailRoute("localhost"); ok {
		t.Errorf("MailRoute(localhost) = %q; want refused", slug)
	}
	for _, h := range []string{"shop.example", "shop.example.", "SHOP.example"} {
		if slug, ok := s.registry.lookupCustomDomain(h); !ok || slug != "squat" {
			t.Errorf("lookupCustomDomain(%q) = %q, %v; want the canonical claim", h, slug, ok)
		}
	}
	if !s.HostAllowed("shop.example.") {
		t.Error("HostAllowed(shop.example.) = false; want the dotted spelling of a claimed host allowed")
	}
}

// Two sites attaching one host at once must not both persist it: the loser's stale claim takes the host over later.
func TestAttachDomain_ConcurrentClaimsPersistOnce(t *testing.T) {
	t.Parallel()
	s, st := newDomainTestServer(t)
	ctx := context.Background()
	seedSidecar(t, st, "site-a", build.SiteMeta{OwnerID: "a@example.com"})
	seedSidecar(t, st, "site-b", build.SiteMeta{OwnerID: "b@example.com"})
	for round := range 30 {
		host := fmt.Sprintf("race-%d.example", round)
		var wg sync.WaitGroup
		for _, slug := range []string{"site-a", "site-b"} {
			wg.Go(func() { _, _, _, _ = s.attachDomain(ctx, slug, host) })
		}
		wg.Wait()
		holders := 0
		for _, slug := range []string{"site-a", "site-b"} {
			if slices.Contains(s.build.ReadMeta(ctx, slug).Domains, host) {
				holders++
			}
		}
		if holders > 1 {
			t.Fatalf("round %d: both sidecars hold %s", round, host)
		}
	}
}
