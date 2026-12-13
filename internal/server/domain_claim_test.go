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
	err = st.Write(context.Background(), slug, build.MetaFile, string(body), "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
}

// A trailing dot is the same DNS host, so "localhost." must hit the overlap guard like "localhost".
func TestClaimDomain_TrailingDotIsThePlatformDomain(t *testing.T) {
	t.Parallel()
	s, _ := newDomainTestServer(t)
	for _, raw := range []string{"localhost.", "evil.localhost.", "EVIL.LOCALHOST..", "evil.localhost.:443"} {
		host, err := s.claimDomain(raw, "squat")
		if err == nil {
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
	err := s.registry.rebuildIndexes(context.Background())
	if err != nil {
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
	if s.HostAllowed("shop.example.") || s.HostAllowed("localhost.") {
		t.Error("HostAllowed accepted a dotted host; the dispatcher refuses that spelling, so autocert must too")
	}
}

// Two sites attaching one host at once must not both persist it: the loser's stale claim takes the host over later.
func TestAttachDomain_ConcurrentClaimsPersistOnce(t *testing.T) {
	t.Parallel()
	s, st := newDomainTestServer(t)
	ctx := context.Background()
	seedSidecar(t, st, "site-a", build.SiteMeta{OwnerID: "a@example.com"})
	seedSidecar(t, st, "site-b", build.SiteMeta{OwnerID: "b@example.com"})
	// Both proven, so the only thing keeping one claim is the lock.
	txt := map[string][]string{}
	for round := range 30 {
		host := fmt.Sprintf("race-%d.example", round)
		txt["_topbanana."+host] = []string{domainVerifyToken("site-a", "a@example.com", host), domainVerifyToken("site-b", "b@example.com", host)}
	}
	s.resolver = fakeResolver{txt: txt}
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

// An unproven claim must not route, take mail or block the real owner, whose DNS proof then wins the host.
func TestAttachDomain_RequiresProofOfControl(t *testing.T) {
	t.Parallel()
	s, st := newDomainTestServer(t)
	ctx := context.Background()
	seedSidecar(t, st, "squat", build.SiteMeta{OwnerID: "evil@example.com", MailEnabled: true})
	seedSidecar(t, st, "victim", build.SiteMeta{OwnerID: "v@example.com"})
	seedSidecar(t, st, "cnamed", build.SiteMeta{OwnerID: "c@example.com"})
	err := s.registry.rebuildIndexes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	res := fakeResolver{txt: map[string][]string{}, cname: map[string]string{}}
	s.resolver = res

	_, added, meta, err := s.attachDomain(ctx, "squat", "victim-co.example")
	if err != nil || !added || len(meta.Domains) != 0 || len(meta.PendingDomains) != 1 {
		t.Fatalf("squat attach: added=%v meta=%+v err=%v; want parked pending", added, meta, err)
	}
	if slug, ok := s.registry.lookupCustomDomain("victim-co.example"); ok {
		t.Fatalf("unverified claim routes to %q", slug)
	}
	if _, _, ok := s.MailRoute("victim-co.example"); ok {
		t.Fatal("unverified claim accepts mail")
	}
	if s.HostAllowed("victim-co.example") {
		t.Fatal("unverified claim is allowed a certificate")
	}

	res.txt["_topbanana.victim-co.example"] = []string{domainVerifyToken("victim", "v@example.com", "victim-co.example")}
	_, _, meta, err = s.attachDomain(ctx, "victim", "victim-co.example")
	if err != nil || !slices.Contains(meta.Domains, "victim-co.example") {
		t.Fatalf("victim attach with TXT proof: meta=%+v err=%v; want routed", meta, err)
	}
	if slug, _ := s.registry.lookupCustomDomain("victim-co.example"); slug != "victim" {
		t.Fatalf("host routes to %q; want victim", slug)
	}
	if got := s.verifyPending(ctx, "squat"); len(got) != 0 {
		t.Fatalf("squatter promoted %v off the victim's proof", got)
	}
}

// A CNAME proves control only for the site it names, and proof arriving after the claim promotes it on the next check.
func TestAttachDomain_CNAMEAndLateProof(t *testing.T) {
	t.Parallel()
	s, st := newDomainTestServer(t)
	ctx := context.Background()
	seedSidecar(t, st, "squat", build.SiteMeta{OwnerID: "evil@example.com"})
	seedSidecar(t, st, "cnamed", build.SiteMeta{OwnerID: "c@example.com"})
	res := fakeResolver{txt: map[string][]string{}, cname: map[string]string{}}
	s.resolver = res

	res.cname["www.cnamed.example"] = "cnamed.localhost"
	if _, _, meta, _ := s.attachDomain(ctx, "squat", "www.cnamed.example"); len(meta.Domains) != 0 {
		t.Fatalf("a CNAME to another site's address verified the squatter: %+v", meta)
	}
	if _, _, meta, _ := s.attachDomain(ctx, "cnamed", "www.cnamed.example"); !slices.Contains(meta.Domains, "www.cnamed.example") {
		t.Fatalf("CNAME to the site's own address did not verify: %+v", meta)
	}

	_, _, _, err := s.attachDomain(ctx, "cnamed", "late.example")
	if err != nil {
		t.Fatal(err)
	}
	res.txt["_topbanana.late.example"] = []string{domainVerifyToken("cnamed", "c@example.com", "late.example")}
	if got := s.verifyPending(ctx, "cnamed"); !slices.Equal(got, []string{"late.example"}) {
		t.Fatalf("verifyPending = %v; want late.example promoted", got)
	}
	if slug, _ := s.registry.lookupCustomDomain("late.example"); slug != "cnamed" {
		t.Fatalf("late.example routes to %q after verification", slug)
	}
}

func TestAttachDomain_CapsDomainsPerSite(t *testing.T) {
	t.Parallel()
	s, st := newDomainTestServer(t)
	ctx := context.Background()
	seedSidecar(t, st, "site", build.SiteMeta{OwnerID: "a@example.com"})
	s.resolver = fakeResolver{}
	for i := range maxDomainsPerSite {
		_, _, _, err := s.attachDomain(ctx, "site", fmt.Sprintf("h%d.example", i))
		if err != nil {
			t.Fatalf("attach %d: %v", i, err)
		}
	}
	_, _, _, err := s.attachDomain(ctx, "site", "one-too-many.example")
	if err == nil {
		t.Fatal("attach past the cap succeeded; each pending host is a DNS round-trip per check")
	}
}
