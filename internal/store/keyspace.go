package store

// This file is the single registry of the bucket's reserved keyspace. Two
// tiers exist, and confusing them has already produced one dead dashboard row
// (a bucket-level sum over the in-slug _state/ dir always reported zero):
//
//   - Bucket-level prefixes sit at the top of the bucket, outside any slug.
//     ListApps hides every top-level prefix that starts with "_" (slugs cannot
//     start with an underscore per validateSlug), which is what keeps these
//     areas out of app listings and subdomain routing.
//
//   - In-slug paths live under `{slug}/...` and are reserved per site: the
//     static proxy refuses to serve them and the file explorer treats them as
//     platform-managed.
//
// Packages that own one of these areas (snapshot, editrec, state, portable)
// alias their local constant to the one here, so adding or renaming a reserved
// area is one edit plus the compiler pointing at every consumer. The one
// non-compiled copy is cmd/topbanana's --acme-cache-prefix kong default, which
// must be a struct-tag literal; it mirrors DefaultACMEPrefix.
const (
	// SnapshotsPrefix holds per-site version-history archives, keyed
	// `_snapshots/{slug}/...` (internal/snapshot).
	SnapshotsPrefix = "_snapshots/"

	// EditsPrefix holds per-edit build transcripts, keyed `_edits/{slug}/...`
	// (internal/editrec).
	EditsPrefix = "_edits/"

	// EditSummariesPrefix holds the slim per-run projections written beside
	// each transcript, keyed `_editsum/{slug}/...` (internal/editrec). The
	// workspace run feed and the agent's history block read these — a few
	// hundred bytes — instead of full transcripts that carry the system
	// prompt and every file's before/after content.
	EditSummariesPrefix = "_editsum/"

	// DefaultACMEPrefix is the default home of the autocert account key and
	// certificate cache (store.ACMECache); overridable via --acme-cache-prefix.
	// The server's CertTracker shares it, writing per-host issuance outcomes
	// under a nested `_status/` key so a failure diagnosis persists next to
	// (and as long as) the certificate it explains.
	DefaultACMEPrefix = "_acme/"

	// MailPrefix holds caught mail as `_mail/{slug}/{key}` (internal/mail); top-level so listings, snapshots and exports never sweep it.
	MailPrefix = "_mail/"

	// LinkCheckPrefix caches external-link probe answers as `_linkcheck/{sha256(url)}.json` (internal/linkcheck), shared across sites.
	LinkCheckPrefix = "_linkcheck/"

	// StateDir is the in-slug directory for persisted form/KV data:
	// `{slug}/_state/data.json` (internal/state). Unlike the prefixes above it
	// exists once per site, so any bucket-level aggregation must walk slugs.
	StateDir = "_state/"

	// PendingDir is the in-slug directory for un-approved photo-wall bytes:
	// `{slug}/_pending/{id}.jpg` (internal/photowall). Proxy-blocked like
	// StateDir so visitor uploads can't be viewed before the owner approves
	// them; approval Copies the bytes out to the public assets/ tree.
	PendingDir = "_pending/"

	// FunctionsDir is the in-slug directory of server-side handler source,
	// `{slug}/functions/{name}.js`, run by /api. Proxy-blocked: it is code the
	// owner may assume stays on the server, not an asset.
	FunctionsDir = "functions/"
)
