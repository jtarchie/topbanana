package server

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/jtarchie/topbanana/internal/build"
	"github.com/jtarchie/topbanana/internal/store"
)

// siteRegistry is the in-memory index of every site in the bucket, rebuilt from
// one ListApps + per-slug ReadMeta sweep. It answers the three questions the
// hot paths ask without an S3 round-trip:
//
//   - routing: which slug owns a custom hostname (domainIndex), and is a slug a
//     real app (slugIndex) — the latter keeps autocert from asking Let's Encrypt
//     for a cert for a scanner-invented hostname and burning the 50/week
//     per-registered-domain rate limit;
//   - ownership: which email owns a slug (ownerIndex) and which additional
//     emails may work on it (collabIndex), so role-filtered listings and
//     authorization don't pay an S3 GET per app;
//   - privacy: whether a slug is marked private (privateIndex), consulted by the
//     subdomain proxy on every public hit.
//
// All five maps are guarded by one RWMutex and rebuilt together, so a reader
// never sees a half-updated index.
type siteRegistry struct {
	store *store.Store
	build *build.Service
	// platform is the app's own domain; rebuildIndexes refuses to index any claim overlapping it.
	platform string

	mu            sync.RWMutex
	domainIndex   map[string]string
	slugIndex     map[string]bool
	ownerIndex    map[string]string
	collabIndex   map[string][]string
	privateIndex  map[string]bool
	isolatedIndex map[string]bool
	mailIndex     map[string]time.Duration // slug → retention, present only while mail is enabled

	// seq orders rebuild starts and incremental writes; installed is the start of the newest rebuild installed; touched is each slug's last incremental write.
	seq       uint64
	installed uint64
	touched   map[string]uint64

	// afterScan is a test seam: it runs between a rebuild's bucket sweep and its install.
	afterScan func()
}

// newSiteRegistry returns an empty registry; call initialRebuildIndexes (or
// rebuildIndexes) to populate it from the bucket.
func newSiteRegistry(st *store.Store, b *build.Service, platform string) *siteRegistry {
	return &siteRegistry{
		store:         st,
		build:         b,
		platform:      platform,
		domainIndex:   map[string]string{},
		slugIndex:     map[string]bool{},
		ownerIndex:    map[string]string{},
		collabIndex:   map[string][]string{},
		privateIndex:  map[string]bool{},
		isolatedIndex: map[string]bool{},
		mailIndex:     map[string]time.Duration{},
	}
}

// rebuildIndexes scans all sites and rebuilds every index (domain → slug,
// slug existence, owner, collaborators, privacy, isolation, mail) in one sweep. Called after any
// settings save that changes Domains, ownership, collaborators, or privacy. Returns an error so the initial
// startup rebuild can retry; runtime callers (settings handlers) just log and
// continue — a stale index there only delays the next refresh.
func (r *siteRegistry) rebuildIndexes(ctx context.Context) error {
	r.mu.Lock()
	r.seq++
	start := r.seq
	r.mu.Unlock()
	apps, err := r.store.ListApps(ctx)
	if err != nil {
		return fmt.Errorf("list apps: %w", err)
	}
	idx := make(map[string]string, len(apps))
	slugs := make(map[string]bool, len(apps))
	owners := make(map[string]string, len(apps))
	collabs := make(map[string][]string, len(apps))
	privates := make(map[string]bool, len(apps))
	isolated := map[string]bool{}
	mails := map[string]time.Duration{}
	for _, slug := range apps {
		slugs[slug] = true
		meta, err := r.build.ReadMetaStrict(ctx, slug)
		if err != nil {
			slog.Warn("site_index.meta_unreadable", "slug", slug, "err", err)
			r.carryForward(slug, idx, owners, collabs, privates, isolated, mails)
			continue
		}
		if meta.OwnerID != "" {
			owners[slug] = meta.OwnerID
		}
		if len(meta.Collaborators) > 0 {
			collabs[slug] = meta.Collaborators
		}
		if meta.Private {
			privates[slug] = true
		}
		if meta.CrossOriginIsolated {
			isolated[slug] = true
		}
		if meta.MailEnabled {
			mails[slug] = meta.MailTTL()
		}
		r.indexDomains(idx, slug, meta.Domains)
	}
	if !r.lockForInstall(start, slugs, owners, collabs) {
		return nil
	}
	r.domainIndex = idx
	r.slugIndex = slugs
	r.ownerIndex = owners
	r.collabIndex = collabs
	r.privateIndex = privates
	r.isolatedIndex = isolated
	r.mailIndex = mails
	r.mu.Unlock()
	slog.Info("site_index.rebuilt", "domains", len(idx), "slugs", len(slugs), "owners", len(owners), "shared", len(collabs), "private", len(privates))
	return nil
}

// indexDomains adds slug's custom domains to idx, skipping any that overlap the platform or an earlier slug's claim.
func (r *siteRegistry) indexDomains(idx map[string]string, slug string, domains []string) {
	for _, d := range domains {
		d = canonicalHost(d)
		if r.platform != "" && (d == r.platform || strings.HasSuffix(d, "."+r.platform)) {
			slog.Warn("site_index.platform_overlap", "domain", d, "slug", slug)
			continue
		}
		if existing, dup := idx[d]; dup && existing != slug {
			slog.Warn("site_index.duplicate", "domain", d, "kept", existing, "dropped", slug)
			continue
		}
		idx[d] = slug
	}
}

// lockForInstall takes r.mu for a rebuild that began at start, or reports false (unlocked) when a later rebuild already installed.
// The sweep ran unlocked, so a write made during it may postdate what was read; those slugs keep their live entries.
func (r *siteRegistry) lockForInstall(start uint64, slugs map[string]bool, owners map[string]string, collabs map[string][]string) bool {
	if r.afterScan != nil {
		r.afterScan()
	}
	r.mu.Lock()
	if start < r.installed {
		r.mu.Unlock()
		return false
	}
	r.overlayTouched(start, slugs, owners, collabs)
	r.installed = start
	return true
}

// overlayTouched keeps what setOwner, setCollaborators and markSlug wrote after the rebuild began, and forgets older writes, which the sweep saw. Caller holds r.mu.
func (r *siteRegistry) overlayTouched(start uint64, slugs map[string]bool, owners map[string]string, collabs map[string][]string) {
	for slug, at := range r.touched {
		if at < start {
			delete(r.touched, slug)
			continue
		}
		if r.slugIndex[slug] {
			slugs[slug] = true
		}
		if o, ok := r.ownerIndex[slug]; ok {
			owners[slug] = o
		}
		if c, ok := r.collabIndex[slug]; ok {
			collabs[slug] = c
		} else {
			delete(collabs, slug)
		}
	}
}

// touch records an incremental write for overlayTouched. Caller holds r.mu.
func (r *siteRegistry) touch(slug string) {
	if r.touched == nil {
		r.touched = map[string]uint64{}
	}
	r.seq++
	r.touched[slug] = r.seq
}

// carryForward keeps a slug's previous index entries when its sidecar can't be read this sweep: a zero SiteMeta would publish a private site. A slug never indexed before is treated as private.
func (r *siteRegistry) carryForward(slug string, idx, owners map[string]string, collabs map[string][]string, privates, isolated map[string]bool, mails map[string]time.Duration) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if !r.slugIndex[slug] || r.privateIndex[slug] {
		privates[slug] = true
	}
	if o, ok := r.ownerIndex[slug]; ok {
		owners[slug] = o
	}
	if c, ok := r.collabIndex[slug]; ok {
		collabs[slug] = c
	}
	if r.isolatedIndex[slug] {
		isolated[slug] = true
	}
	if ttl, ok := r.mailIndex[slug]; ok {
		mails[slug] = ttl
	}
	for d, owner := range r.domainIndex {
		if _, taken := idx[d]; owner == slug && !taken {
			idx[d] = slug
		}
	}
}

// ownerOf returns the owner email recorded in the index for a slug, or
// the empty string if the slug is unowned (pre-migration data). Cheap —
// one in-memory map lookup. The caller is expected to handle "":
// authorizeSlug treats it as "only super admin can access."
func (r *siteRegistry) ownerOf(slug string) string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.ownerIndex[slug]
}

// isPrivate reports whether the slug is marked private. Consulted by the
// subdomain dispatcher on every public-facing hit so we can gate the
// proxy without an extra S3 round-trip per request.
func (r *siteRegistry) isPrivate(slug string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.privateIndex[slug]
}

// isIsolated reports whether the slug opted in to cross-origin isolation.
// Read on every site hit, hence indexed like isPrivate.
func (r *siteRegistry) isIsolated(slug string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.isolatedIndex[slug]
}

// setOwner refreshes a single slug's owner without rebuilding the whole
// index. Called from buildHandler (after a new app is created) and from
// the transfer handler.
func (r *siteRegistry) setOwner(slug, owner string) {
	r.mu.Lock()
	if r.ownerIndex == nil {
		r.ownerIndex = map[string]string{}
	}
	r.ownerIndex[slug] = owner
	r.touch(slug)
	r.mu.Unlock()
}

// canAccess is the single access predicate for a slug: the recorded owner or
// any collaborator. Every per-slug gate — admin routes, the live-site edit
// toolbar, the private-site proxy, and the MCP tools — funnels through here so
// there is one definition of "may work on this site". Super-admin bypass stays
// with the callers, since it's a role decision rather than a site one. An
// empty email is never a match: it must not collide with the empty OwnerID of
// a pre-migration site.
func (r *siteRegistry) canAccess(slug, email string) bool {
	if email == "" {
		return false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.ownerIndex[slug] == email {
		return true
	}
	for _, c := range r.collabIndex[slug] {
		if c == email {
			return true
		}
	}
	return false
}

// setCollaborators refreshes one slug's collaborator list without rebuilding
// the whole index, mirroring setOwner. The caller owns normalization; the
// slice is copied so a later mutation by the caller can't race a reader.
func (r *siteRegistry) setCollaborators(slug string, emails []string) {
	r.mu.Lock()
	if r.collabIndex == nil {
		r.collabIndex = map[string][]string{}
	}
	if len(emails) == 0 {
		delete(r.collabIndex, slug)
	} else {
		r.collabIndex[slug] = append([]string(nil), emails...)
	}
	r.touch(slug)
	r.mu.Unlock()
}

// countAppsFor returns the number of slugs the given email owns according
// to the in-memory ownerIndex. Used by the quota check on /build and by
// the over-quota banner on /apps. Empty email returns 0. Deliberately counts
// ownership only: a site shared with you doesn't consume your app quota, so
// being at your cap never blocks someone from collaborating with you.
func (r *siteRegistry) countAppsFor(email string) int {
	if email == "" {
		return 0
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	count := 0
	for _, owner := range r.ownerIndex {
		if owner == email {
			count++
		}
	}
	return count
}

// markSlug records a freshly-created slug so HostAllowed accepts it
// immediately, without waiting for the next ListApps rebuild. Called from
// buildHandler the moment a build is kicked off — the slug folder may not
// exist in S3 yet, but the user is already redirected to its URL and we want
// the first TLS handshake to succeed.
func (r *siteRegistry) markSlug(slug string) {
	r.mu.Lock()
	if r.slugIndex == nil {
		r.slugIndex = map[string]bool{}
	}
	r.slugIndex[slug] = true
	r.touch(slug)
	r.mu.Unlock()
}

// slugExists reports whether slug names a real app in our index. Used by
// HostAllowed to refuse ACME issuance for scanner-invented hostnames.
func (r *siteRegistry) slugExists(slug string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.slugIndex[slug]
}

// initialRebuildIndexes retries the first rebuild a few times. If S3 is
// briefly unreachable at boot and we silently start with an empty index, every
// custom-domain ACME validation fails closed (HostPolicy denies unknown hosts)
// until somebody saves settings — that's a long, silent outage. Keep retrying
// for ~10s; if the bucket genuinely is dead, panic so the platform restarts us.
func (r *siteRegistry) initialRebuildIndexes(ctx context.Context) {
	var lastErr error
	for i := range 5 {
		if i > 0 {
			time.Sleep(2 * time.Second)
		}
		err := r.rebuildIndexes(ctx)
		if err == nil {
			return
		}
		lastErr = err
		slog.Warn("site_index.startup_retry", "attempt", i+1, "err", err)
	}
	panic(fmt.Errorf("initial site index rebuild failed after retries: %w", lastErr))
}

// rebuildIndexesLogging is the post-startup callsite: rebuild, log on
// failure, keep serving. The old index stays in place if the rebuild errored.
func (r *siteRegistry) rebuildIndexesLogging(ctx context.Context) {
	err := r.rebuildIndexes(ctx)
	if err != nil {
		slog.Warn("site_index.refresh_failed", "err", err)
	}
}

// mailTTL reports whether slug accepts mail, and for how long it keeps it.
func (r *siteRegistry) mailTTL(slug string) (time.Duration, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	ttl, ok := r.mailIndex[slug]
	return ttl, ok
}

// canonicalHost is the one spelling every host comparison uses: "Shop.Example." and "shop.example" are the same DNS name.
func canonicalHost(host string) string {
	return strings.TrimRight(strings.ToLower(host), ".")
}

// lookupCustomDomain returns the slug that owns host, if any.
func (r *siteRegistry) lookupCustomDomain(host string) (string, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	slug, ok := r.domainIndex[canonicalHost(host)]
	return slug, ok
}
