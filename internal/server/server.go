// Package server is the HTTP layer — Echo routes, handlers, template
// rendering, the subdomain proxy, request validation, and upload handling.
package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/labstack/echo/v5"
	slogecho "github.com/samber/slog-echo/v2"
	"github.com/tdewolff/minify/v2"
	"golang.org/x/sync/errgroup"

	"github.com/jtarchie/topbanana/auth"
	"github.com/jtarchie/topbanana/auth/blob"
	"github.com/jtarchie/topbanana/auth/oauth"
	"github.com/jtarchie/topbanana/internal/assets"
	"github.com/jtarchie/topbanana/internal/build"
	"github.com/jtarchie/topbanana/internal/editrec"
	"github.com/jtarchie/topbanana/internal/events"
	"github.com/jtarchie/topbanana/internal/linkcheck"
	"github.com/jtarchie/topbanana/internal/lint"
	"github.com/jtarchie/topbanana/internal/mail"
	"github.com/jtarchie/topbanana/internal/model"
	"github.com/jtarchie/topbanana/internal/photowall"
	"github.com/jtarchie/topbanana/internal/quotas"
	"github.com/jtarchie/topbanana/internal/sandbox"
	"github.com/jtarchie/topbanana/internal/snapshot"
	"github.com/jtarchie/topbanana/internal/state"
	"github.com/jtarchie/topbanana/internal/store"
	"github.com/jtarchie/topbanana/internal/templates"
)

// SystemInfo captures read-only platform configuration the system dashboard
// surfaces. Populated from CLI flags in cmd/topbanana/main.go — these values
// don't live anywhere else on the wired-up server (build.Service and
// store.Store keep them in private fields), so we hand them in directly
// rather than threading getters through every package.
type SystemInfo struct {
	LLMTiers           model.TierMap
	LLMBaseURL         string
	LLMReasoningEffort string
	S3Endpoint         string
	S3Bucket           string
	SnapshotKeep       int
	EditsKeep          int
	// CustomDomainCNAME is the hostname the manage page tells users to point a
	// custom-domain CNAME record at. Empty means "use the base domain".
	CustomDomainCNAME string
}

// Deps holds the dependencies the server needs. Wired up in cmd/topbanana.
type Deps struct {
	Store    *store.Store
	Build    *build.Service
	Events   *events.Tracker
	Sandbox  *sandbox.Manager
	State    state.Store
	Snapshot *snapshot.Service
	// Auth drives the passkey/multi-tenant identity surface. main.go
	// constructs it from SUPER_ADMIN_EMAIL; a nil value would crash the
	// admin gate, so it's required by the binary.
	Auth       *auth.Auth
	Domain     string
	Port       string
	SystemInfo SystemInfo
	// Certs is the TLS stack's certificate seam: it pre-warms a Let's Encrypt
	// cert for each newly-saved custom domain (before the first visitor
	// arrives) and backs the domain-status tools. Set by main when
	// --acme-email is on; left nil in plain-HTTP / dev mode, where domain
	// status reports "tls_disabled".
	Certs CertProber

	// Blobs is the keyed-document store the auth stack and the OAuth
	// authorization server persist to. Separate from Store: that one carries
	// this platform's site conventions (compression, cache, slug prefixes),
	// none of which the auth packages know or need.
	Blobs blob.Blobs

	// MCPSecret signs MCP bearer tokens. When non-empty it enables the MCP
	// server plus its OAuth endpoints at /mcp and /oauth/*; empty leaves the
	// whole surface unmounted. Wired from --mcp-secret.
	MCPSecret string

	// QuotaDefaults are the platform-wide per-user fallbacks (max apps, model
	// tiers) applied when a user record carries no policy of its own.
	QuotaDefaults quotas.Defaults

	// LinkChecker probes sites' external links for the manage card and check_links; nil hides both.
	LinkChecker *linkcheck.Checker

	// Mail is the caught-mail driver; nil (no --smtp-addr) hides the Mail surface entirely.
	Mail *mail.Store
	// MailHostname is the MX host custom domains must point at; domain status checks against it.
	MailHostname string
	// Resolver answers custom-domain DNS checks; nil is net.DefaultResolver (tests inject a fake).
	Resolver DomainResolver
}

// Server is the wired-up state shared across handlers.
type Server struct {
	// createMu spans quota check and claim, which both read in-memory state a concurrent creator changes.
	createMu sync.Mutex

	store      *store.Store
	build      *build.Service
	events     *events.Tracker
	sandbox    *sandbox.Manager
	state      state.Store
	snapshot   *snapshot.Service
	auth       *auth.Auth
	domain     string
	port       string
	tpl        *template.Template
	systemInfo SystemInfo

	// htmlMinifier strips whitespace + comments from HTML on the serve
	// path. Constructed once at startup so we don't re-allocate the
	// internal mimetype table per request.
	htmlMinifier *minify.M

	// registry is the in-memory index of every site (custom-domain → slug,
	// slug existence, owner, privacy), rebuilt from one ListApps sweep. The
	// routing, ownership, and privacy hot paths consult it instead of S3. See
	// siteRegistry in site_registry.go.
	registry *siteRegistry

	// certs is the deps cert seam, captured here so settingsSubmitHandler and
	// the domain-status tools reach it without threading it through every
	// signature. nil when the deployment doesn't terminate TLS.
	certs CertProber
	// resolver: read through s.dns(), which falls back to net.DefaultResolver for hand-built Servers.
	resolver DomainResolver
	// domainMu spans claim check, sidecar write and index rebuild: the check reads the index, so two claims interleaving both pass it.
	// ponytail: process-local; fly.toml runs one machine. Multi-instance needs a conditional-create reservation object per host.
	domainMu sync.Mutex

	// mcpSecret signs MCP bearer tokens; empty leaves the MCP + OAuth routes
	// unmounted. mcpOAuth is the auth/oauth authorization server, created in
	// New only when the secret is set.
	mcpSecret string
	mcpOAuth  *oauth.Server

	// blobs backs the auth stack + OAuth server; see Deps.Blobs.
	blobs blob.Blobs

	linkChecker *linkcheck.Checker
	mail        *mail.Store
	mailHost    string

	// photoLimiter throttles the unauthenticated /_photos upload endpoint per
	// (slug, client IP) so an open QR upload link can't be flooded.
	photoLimiter *photowall.Limiter

	// quotaDefaults are the platform-wide fallbacks applied when a user record
	// carries no policy of its own. Held here rather than on auth.Auth because
	// quotas are this product's policy, not part of identity.
	quotaDefaults quotas.Defaults
}

// fallThroughHosts are hosts that should bypass subdomain proxying and hit
// the main routes.
var fallThroughHosts = map[string]bool{
	"localhost": true,
	"127.0.0.1": true,
	"0.0.0.0":   true,
}

// New constructs the Echo server with all routes mounted. Returns both the
// Echo instance (for serving) and the underlying *Server (so the autocert
// HostPolicy in main can reach HostAllowed without duplicating the dispatch
// logic from subdomainMiddleware).
func New(d Deps) (*echo.Echo, *Server) {
	tpl := template.New("")
	// layout.html defines shared partials (e.g. "head") used by the platform
	// pages below. It must be parsed first so the others can reference its
	// blocks.
	template.Must(tpl.Parse(layoutTemplate))
	// image_drawer.html defines the "image_drawer" partial used by the canvas.
	// Parse it alongside the layout so any page below can reference
	// {{ template "image_drawer" . }}.
	template.Must(tpl.Parse(imageDrawerTemplate))
	// runfeed_js.html defines the verdict-feed script the canvas's Changes
	// panel hydrates from. Kept a separate partial (rather than inlined) so a
	// second host page can pick it up without copying the SSE wiring.
	template.Must(tpl.Parse(runFeedJSTemplate))
	for _, t := range []struct{ name, body string }{
		{"landing", landingTemplate},
		{"apps", appsTemplate},
		{"canvas", canvasTemplate},
		{"overview", overviewTemplate},
		{"manage", manageTemplate},
		{"inbox", inboxTemplate},
		{"mail", mailTemplate},
		{"photo_queue", photoQueueTemplate},
		{"system", systemTemplate},
		{"toolbar", editToolbarTemplate},
		{"theme_preview_listener", themePreviewListenerTemplate},
		{"function_edit", functionEditTemplate},
		{"files", filesTemplate},
		{"debug", debugTemplate},
		{"debug_edit", debugEditTemplate},
		{"login", loginTemplate},
		{"register", registerTemplate},
		{"account", accountTemplate},
		{"admin_users", adminUsersTemplate},
		{"admin_clients", adminClientsTemplate},
		{"error", errorTemplate},
		{"site_error", siteErrorTemplate},
		{"privacy", privacyTemplate},
		{"terms", termsTemplate},
	} {
		template.Must(tpl.New(t.name).Parse(t.body))
	}

	s := &Server{
		store:         d.Store,
		build:         d.Build,
		events:        d.Events,
		sandbox:       d.Sandbox,
		state:         d.State,
		snapshot:      d.Snapshot,
		auth:          d.Auth,
		domain:        d.Domain,
		port:          d.Port,
		tpl:           tpl,
		systemInfo:    d.SystemInfo,
		htmlMinifier:  newHTMLMinifier(),
		registry:      newSiteRegistry(d.Store, d.Build, d.Domain),
		certs:         d.Certs,
		resolver:      d.Resolver,
		mcpSecret:     d.MCPSecret,
		blobs:         d.Blobs,
		linkChecker:   d.LinkChecker,
		mail:          d.Mail,
		mailHost:      d.MailHostname,
		quotaDefaults: d.QuotaDefaults,
		// ~1 upload / 5s sustained with a burst of 5 per (slug, IP): enough for
		// a person snapping a few shots in a row, tight enough to blunt a script
		// hammering the open QR link.
		photoLimiter: photowall.NewLimiter(0.2, 5),
	}
	s.registry.initialRebuildIndexes(context.Background())
	if s.mail != nil {
		s.mail.SetRouted(func(tenant, domain string) bool {
			slug, _, ok := s.MailRoute(domain)
			return ok && slug == tenant
		})
	}
	if s.mcpSecret != "" {
		oa, err := s.newOAuthServer()
		if err != nil {
			// A wiring error, not a runtime one: MCPSecret is set, so the
			// caller asked for the MCP surface and left out something it
			// needs. Failing at construction beats a nil handler later.
			panic(err.Error())
		}
		s.mcpOAuth = oa
	}

	e := echo.New()
	e.HTTPErrorHandler = s.httpErrorHandler
	// methodOverride runs Pre (before routing) so an HTML form that can only
	// POST can still reach a PATCH/PUT/DELETE route by carrying the verb in a
	// `_method` field; the router then matches the rewritten method.
	e.Pre(methodOverrideMiddleware())
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))
	e.Use(slogecho.New(logger))
	e.Use(hstsMiddleware())
	e.Use(signNotices())
	e.Use(s.subdomainMiddleware())
	e.Use(adminOriginGuard())

	s.mountRoutes(e)

	return e, s
}

// publicPort extracts the port the visitor used from the request's Host
// header. Empty when the request was on a default port (80/443) so we can
// build URLs without a trailing :443. Falls back to s.port for safety.
func (s *Server) publicPort(c *echo.Context) string {
	if i := strings.LastIndex(c.Request().Host, ":"); i != -1 {
		return c.Request().Host[i:] // includes the leading ':'
	}
	return ""
}

// siteURL builds the public URL of a hosted site, using the same scheme/port
// the admin caller is on. https://slug.apps.jtarchie.com on Fly,
// http://slug.localhost:8080 in dev.
func (s *Server) siteURL(c *echo.Context, slug, path string) string {
	if path != "" && !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	return c.Scheme() + "://" + slug + "." + s.domain + s.publicPort(c) + path
}

// siteHost is siteURL's authority without the scheme or path: the address a
// visitor would type. The canvas top bar shows it rather than the full URL
// because the scheme is noise at that size, and it deliberately names the
// slug subdomain even when a custom domain is attached, so it agrees with
// where "View site" next to it actually goes.
func (s *Server) siteHost(c *echo.Context, slug string) string {
	return slug + "." + s.domain + s.publicPort(c)
}

// faviconHandler serves the embedded Top Banana banana mark on the admin
// host. Subdomain requests never reach here — subdomainMiddleware intercepts
// them and proxies to S3, so user sites get their own favicon (or 404).
func (s *Server) faviconHandler(c *echo.Context) error {
	c.Response().Header().Set("Cache-Control", "public, max-age=86400")
	return c.Blob(http.StatusOK, "image/svg+xml", []byte(faviconSVG)) //nolint:wrapcheck
}

// appCSSHandler serves the precompiled admin-UI stylesheet (Tailwind + daisyUI,
// embedded — no CDN) on the main app host. User sites carry their own /app.css
// in S3, served by proxyHandler; subdomainMiddleware routes those before they
// reach this handler.
func (s *Server) appCSSHandler(c *echo.Context) error {
	c.Response().Header().Set("Cache-Control", "public, max-age=86400")
	return c.Blob(http.StatusOK, "text/css; charset=utf-8", assets.AppCSS) //nolint:wrapcheck
}

// imageDrawerJSHandler serves the shared client module for the Images side-
// drawer. Same caching policy as the CSS sheet — the file is embedded into
// the binary, so the hash only changes on deploy.
func (s *Server) imageDrawerJSHandler(c *echo.Context) error {
	c.Response().Header().Set("Cache-Control", "public, max-age=86400")
	return c.Blob(http.StatusOK, "application/javascript; charset=utf-8", assets.ImageDrawerJS) //nolint:wrapcheck
}

// canvasJSHandler serves the canvas edit-mode script the proxy injects into
// ?tb_edit=1 pages. Same caching policy as the drawer module.
func (s *Server) canvasJSHandler(c *echo.Context) error {
	c.Response().Header().Set("Cache-Control", "public, max-age=86400")
	return c.Blob(http.StatusOK, "application/javascript; charset=utf-8", assets.CanvasJS) //nolint:wrapcheck
}

// adminURL builds an absolute URL on the main app domain. Used by the toolbar
// links injected into hosted-site pages on subdomains, where relative paths
// would point at the wrong host.
func (s *Server) adminURL(c *echo.Context, path string) string {
	if path != "" && !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	return c.Scheme() + "://" + s.domain + s.publicPort(c) + path
}

// snapshotBefore wraps snapshot.Create with the "warn-only" policy used by
// every non-build mutation hook. Losing an undo point is not as bad as
// blocking the user's edit, so failures are logged and swallowed.
func (s *Server) snapshotBefore(ctx context.Context, slug, reason string) {
	if s.snapshot == nil {
		return
	}
	_, err := s.snapshot.Create(ctx, slug, reason)
	if err != nil {
		slog.Warn("snapshot.create_failed", "slug", slug, "reason", reason, "err", err)
	}
}

// effectiveTiersFor returns the per-user tier overrides to thread into
// build.Params. Auth-disabled deployments hand back nil — build.Service
// then falls through to its operator-configured TierMap for every tier.
// With auth on, the user's AllowedModels overrides are layered on the
// operator defaults so build.Service sees one merged map per request.
func (s *Server) effectiveTiersFor(user *auth.User) model.TierMap {
	if s.auth == nil {
		return nil
	}
	return quotas.ResolveTiers(user, s.quotaDefaults)
}

// startBuild kicks off the build via the build service and lands the user
// in the workspace with ?building=1, which makes the workspace render its
// inline status strip and open the /events/:slug SSE stream. SSE subscribers
// learn about the build through the events tracker.
func (s *Server) startBuild(c *echo.Context, p build.Params) error {
	p.User = auth.NormalizeEmail(callerEmail(c))
	err := s.build.Start(p)
	if errors.Is(err, build.ErrTooManyRuns) {
		return echo.NewHTTPError(http.StatusTooManyRequests, err.Error())
	}
	if err != nil {
		return echo.NewHTTPError(http.StatusConflict, err.Error())
	}
	return c.Redirect(http.StatusSeeOther, "/workspace/"+p.Slug+"?building=1") //nolint:wrapcheck
}

// redirectToWorkspace is the GET handler for legacy /edit/:slug,
// /edit/:slug/theme, /history/:slug, and /v2/workspace/:slug paths. Their
// content all lives inside the workspace now — as the main editor for /edit,
// and as side panels for theme + history.
//
// ?page is carried through: the live site's toolbar links to
// /edit/{slug}?page={the page being viewed}, so dropping it would land the
// owner on index.html instead of the page they clicked Edit from.
func (s *sitesController) redirectToWorkspace(c *echo.Context) error {
	slug, err := slugParam(c)
	if err != nil {
		return err
	}
	dest := "/workspace/" + slug
	if page := c.QueryParam("page"); page != "" && validatePage(page) == nil {
		dest += "?page=" + url.QueryEscape(page)
	}
	return c.Redirect(http.StatusFound, dest) //nolint:wrapcheck
}

// redirectToManage is the GET handler for legacy /settings/:slug. Manage
// replaces settings and folds in the data table + advanced links + danger
// zone.
func (s *sitesController) redirectToManage(c *echo.Context) error {
	slug, err := slugParam(c)
	if err != nil {
		return err
	}
	return c.Redirect(http.StatusFound, "/manage/"+slug) //nolint:wrapcheck
}

func (s *Server) render(c *echo.Context, name string, data any) error {
	data = s.injectChrome(c, data)
	var buf bytes.Buffer
	err := s.tpl.ExecuteTemplate(&buf, name, data)
	if err != nil {
		return httpErr(http.StatusInternalServerError, "render "+name, err)
	}
	return c.HTML(http.StatusOK, buf.String()) //nolint:wrapcheck
}

// injectChrome layers session-derived chrome values onto the page data
// so the shared brand partial renders consistently regardless of which
// handler produced the struct. Data structs embed Chrome by value, so
// passing a pointer to the struct lets us reach the embedded Chrome via
// the chromed interface and set IsSuperAdmin.
//
// Handlers that pass a struct value get rewrapped in a pointer so the
// embedded Chrome is settable. Anything that doesn't satisfy chromed
// passes through unchanged — useful for templates whose page-data type
// genuinely doesn't render the brand partial.
func (s *Server) injectChrome(c *echo.Context, data any) any {
	isSuper := false
	u := userFromContext(c)
	if u != nil {
		isSuper = u.Role == auth.RoleSuperAdmin
	}
	// Struct values are not addressable through the chromed interface;
	// wrap in a pointer so the embedded Chrome can be set in place.
	if data != nil {
		v := reflect.ValueOf(data)
		if v.Kind() == reflect.Struct {
			ptr := reflect.New(v.Type())
			ptr.Elem().Set(v)
			data = ptr.Interface()
		}
	}
	if ch, ok := data.(chromed); ok {
		cp := ch.chromePtr()
		cp.IsSuperAdmin = isSuper
		cp.MCPEnabled = s.mcpOAuth != nil
		cp.InAdmin = adminActive[cp.Active]
		cp.Year = time.Now().Year()
	}
	return data
}

// landingData backs templates/landing.html. Was a map[string]any until
// the chrome refactor; the typed struct lets the shared brand partial
// pick up IsSuperAdmin via embedded promotion.
//
// Templates split into Featured (visible by default, 3 curated picks) and
// Other (behind a "More templates" disclosure). The split fights the 15-card
// cognitive wall on first paint; non-coders see a paragraph, a hero pick,
// and a button, not a wall of choices.
type landingData struct {
	Chrome
	Featured  []*templates.SiteTemplate
	Other     []*templates.SiteTemplate
	DefaultID string
	Domain    string
}

// landingFeaturedIDs are the three templates surfaced visibly on landing, in
// display order. landing-page is first AND the pre-checked default — a real
// layout sets a higher expectation for the AI output than starting from blank.
// blank stays in the curated set so power users can still pick "I'll describe
// everything." event is the third pick because party / RSVP / fundraiser is
// the most relatable use-case for the curious-non-coder primary persona.
//
// The order matters: it is the on-screen order in the .Featured slice.
// Adding a featured template = add the ID here; the rest stay in .Other.
var landingFeaturedIDs = []string{"landing-page", "blank", "event"}

// landingDefaultTemplateID is the pre-checked template on the landing form.
// Must be present in landingFeaturedIDs or the radio renders nothing checked.
// landing-page beats blank for first-timers: a real layout primes a richer
// prompt, where blank quietly invites a sparse one.
const landingDefaultTemplateID = "landing-page"

func (s *Server) landingHandler(c *echo.Context) error {
	featuredSet := make(map[string]struct{}, len(landingFeaturedIDs))
	byID := make(map[string]*templates.SiteTemplate, len(templates.All()))
	for _, id := range landingFeaturedIDs {
		featuredSet[id] = struct{}{}
	}
	for _, t := range templates.All() {
		byID[t.ID] = t
	}
	featured := make([]*templates.SiteTemplate, 0, len(landingFeaturedIDs))
	for _, id := range landingFeaturedIDs {
		if t, ok := byID[id]; ok {
			featured = append(featured, t)
		}
	}
	other := make([]*templates.SiteTemplate, 0)
	for _, t := range templates.All() {
		if _, ok := featuredSet[t.ID]; !ok {
			other = append(other, t)
		}
	}
	return s.render(c, "landing", landingData{
		Featured:  featured,
		Other:     other,
		DefaultID: landingDefaultTemplateID,
		Domain:    s.domain,
	})
}

// legalData backs templates/privacy.html and templates/terms.html. Both pages
// are unauthenticated but still embed Chrome so the brand partial and footer
// render with the current Year and (when a session is present) the super-admin
// nav link.
type legalData struct {
	Chrome
}

func (s *Server) privacyHandler(c *echo.Context) error {
	return s.render(c, "privacy", legalData{})
}

func (s *Server) termsHandler(c *echo.Context) error {
	return s.render(c, "terms", legalData{})
}

type appLink struct {
	Name        string
	Title       string
	Description string
	URL         string
	// LastEdited is a human-readable relative timestamp ("3m ago", "yesterday")
	// derived from the most recent transcript in editrec. Empty when there's no
	// edit history yet — the card omits the line in that case.
	LastEdited string
	// EditedAt is the Unix-seconds timestamp matching LastEdited, exposed so
	// the apps list can sort by recency client-side. 0 when the site has no
	// edits recorded yet (sorted last in recency view).
	EditedAt int64
	// PrimaryDomain is the first entry in meta.Domains, or "" when no custom
	// domain is configured. Surfaced on the row next to the slug so the user
	// can see at a glance which apps live at their own address.
	PrimaryDomain string
	// Submissions is how many entries are currently stored for the site — the
	// same rows /inbox/:slug lists, which on a photo-wall site includes the
	// uploaded photos. 0 hides the badge, and 0 is also what any site that
	// can't hold entries at all reports without a read (see submissionCount).
	Submissions int
	// PendingPhotos and Mail are the other two things a visitor can send; see
	// siteActivity. Each renders its own badge linking to where it is handled.
	PendingPhotos int
	Mail          int
	MailLatest    string
	// Private marks a site only its owner and collaborators can open.
	Private bool
	// Building, RunFailed and CertProblems are the row's health badges (see
	// siteHealth). Attention is "something here is waiting on the owner":
	// a health problem or photos to review. Such rows sort first.
	Building     bool
	RunFailed    bool
	CertProblems int
	Attention    bool
	// Owner is set only on a row a super admin sees by role alone: someone
	// else's site, which "Your apps" would otherwise present as theirs.
	Owner string
	// Shared marks a site the viewer collaborates on rather than owns. The
	// row otherwise looks identical, and the destructive actions behind it
	// (delete, transfer) are owner-only — without the badge the first sign
	// you don't own a site would be a 403 from a button you already clicked.
	Shared bool
}

// appRowConcurrency bounds the fan-out that builds the apps-list rows. High
// enough that a typical account's rows resolve in roughly one round-trip, low
// enough that a super admin listing every site on the instance can't open a
// connection per app against S3.
const appRowConcurrency = 8

type appsData struct {
	Chrome
	Apps  []appLink
	Flash string
	// OverQuotaCount is the diff between the current owned-app count and
	// the user's MaxApps cap, or 0 when within quota. Triggers the banner
	// at the top of the listing.
	OverQuotaCount int
	MaxApps        int
}

func (s *sitesController) appsHandler(c *echo.Context) error {
	ctx := c.Request().Context()
	user := userFromContext(c)
	apps, err := s.store.ListApps(ctx)
	if err != nil {
		return httpErr(http.StatusInternalServerError, "list apps", err)
	}

	// Each row is up to three independent S3 reads — the sidecar, the
	// transcript listing behind "Edited …", and (only for sites that can hold
	// entries) the state blob behind the badge — and `/` now lands here, so
	// they resolve concurrently instead of one account's worth of round-trips
	// end to end. Every read is a pure read against an internally-locked
	// store cache, and the only shared writes are to distinct indexes of
	// rows/keep, so the fan-out needs no lock of its own. Order is restored by
	// the compaction below plus the sort, both driven by the input order.
	// Site URLs are derived from the request (scheme, public port), so they are
	// resolved here rather than inside the fan-out — the echo context stays
	// single-threaded, and this loop does no I/O.
	urls := make([]string, len(apps))
	for i, app := range apps {
		urls[i] = s.siteURL(c, app, "/")
	}

	rows := make([]appLink, len(apps))
	keep := make([]bool, len(apps))
	group := new(errgroup.Group)
	group.SetLimit(appRowConcurrency)
	for i, app := range apps {
		group.Go(func() error {
			meta := s.build.ReadMeta(ctx, app)
			// Role-filter: regular admins see the apps they own plus the ones
			// shared with them. Super admin sees everything regardless.
			// Pre-migration data with an empty OwnerID falls through to
			// super-admin-only on purpose; the startup migration assigns those
			// on every boot. Read from the sidecar rather than the registry —
			// this row already holds the authoritative meta.
			granted := user != nil && metaGrantsAccess(meta, user.Email)
			if user != nil && user.Role != auth.RoleSuperAdmin && !granted {
				return nil
			}
			primaryDomain := ""
			if len(meta.Domains) > 0 {
				primaryDomain = meta.Domains[0]
			}
			lastEdited, editedAt, newest := s.lastEditedFor(ctx, app)
			health := s.healthFor(ctx, app, meta, newest)
			act := s.activityFor(ctx, app, meta)
			owner := ""
			if !granted {
				owner = meta.OwnerID
			}
			rows[i] = appLink{
				Name:          app,
				Title:         meta.Title,
				Description:   meta.Description,
				URL:           urls[i],
				LastEdited:    lastEdited,
				EditedAt:      editedAt,
				PrimaryDomain: primaryDomain,
				Submissions:   act.Entries,
				PendingPhotos: act.PendingPhotos,
				Mail:          act.Mail,
				MailLatest:    act.MailLatest,
				Private:       meta.Private,
				Building:      health.Building,
				RunFailed:     health.RunFailed,
				CertProblems:  len(health.CertProblems),
				Attention:     health.NeedsAttention() || act.PendingPhotos > 0,
				Owner:         owner,
				// A super admin reaching a site by role isn't collaborating on
				// it, so the badge keys on an actual grant rather than on "not
				// the owner". granted is false when user is nil, which is what
				// keeps the Email deref below unreachable in that case.
				Shared: granted && meta.OwnerID != user.Email,
			}
			keep[i] = true
			return nil
		})
	}
	_ = group.Wait() // Every row swallows its own read errors; nothing to join.

	links := make([]appLink, 0, len(apps))
	for i, ok := range keep {
		if ok {
			links = append(links, rows[i])
		}
	}

	sort.SliceStable(links, func(i, j int) bool {
		if links[i].Attention != links[j].Attention {
			return links[i].Attention
		}
		return appLinkKey(links[i]) < appLinkKey(links[j])
	})

	over, quotaCap := s.appsOverQuota(user)
	return s.render(c, "apps", appsData{
		Chrome:         Chrome{Active: "apps"},
		Apps:           links,
		Flash:          flashNotice(c),
		OverQuotaCount: over,
		MaxApps:        quotaCap,
	})
}

// appsOverQuota returns (overByN, effectiveCap) for the given user.
// overByN > 0 means the user is past their cap (almost always because
// they were transferred into it) and the listing should render a
// banner. Super admins are never over quota.
func (s *Server) appsOverQuota(user *auth.User) (int, int) {
	if s.auth == nil || user == nil || user.Role == auth.RoleSuperAdmin {
		return 0, 0
	}
	defaults := s.quotaDefaults
	quotaCap := quotas.Of(user).MaxApps
	if quotaCap == 0 {
		quotaCap = defaults.MaxApps
	}
	if quotaCap <= 0 {
		return 0, 0
	}
	count := s.registry.countAppsFor(user.Email)
	if count <= quotaCap {
		return 0, quotaCap
	}
	return count - quotaCap, quotaCap
}

// lastEditedFor returns a relative timestamp for the most recent transcript
// plus its Unix-seconds value, or ("", 0) when the site has no edits recorded
// yet (a freshly-created shell with no completed build, or a pre-editrec
// site). The transcript list is small (capped by retention in editrec.Trim),
// so this is O(N) per app card. The raw timestamp lets the apps template
// emit a sort key without re-parsing the humanized form.
//
// The newest row itself is returned too, so healthFor can read that run's
// outcome without listing again.
func (s *Server) lastEditedFor(ctx context.Context, slug string) (string, int64, *editrec.Listing) {
	rows, err := editrec.List(ctx, s.store, slug)
	if err != nil || len(rows) == 0 {
		return "", 0, nil
	}
	t := rows[0].Timestamp
	return humanizeAge(t), t.Unix(), &rows[0]
}

// appLinkKey orders apps by Title when present, otherwise by slug — keeps
// the listing readable as titles fill in over time without burying legacy
// (title-less) sites at the end.
func appLinkKey(a appLink) string {
	if a.Title != "" {
		return strings.ToLower(a.Title)
	}
	return strings.ToLower(a.Name)
}

// maxPromptBytes caps the user-supplied prompt on /build and /edit/:slug.
// Most real prompts are under a few hundred bytes; this is the field-level
// check that pairs with maxPromptBodyBytes on the route.
const maxPromptBytes = 4 * 1024

// maxScopeBytes caps the element markup the resolved selection embeds in the
// agent prompt — big enough to show a whole section, small enough that a
// selected <body> doesn't drag the entire page into the prompt twice.
const maxScopeBytes = 4 * 1024

// maxPromptBodyBytes caps the entire request body on prompt-bearing POSTs.
// The handler-side check on maxPromptBytes still applies; this bounds the
// overall body so the hidden selection field and any other form data combined
// can't blow past a sane budget.
const maxPromptBodyBytes = 32 * 1024

func (s *sitesController) buildHandler(c *echo.Context) error {
	prompt := strings.TrimSpace(c.FormValue("prompt"))
	if prompt == "" {
		return echo.NewHTTPError(http.StatusBadRequest, "prompt is required")
	}
	if len(prompt) > maxPromptBytes {
		return echo.NewHTTPError(http.StatusRequestEntityTooLarge,
			fmt.Sprintf("prompt is too long (max %d bytes)", maxPromptBytes))
	}

	attachments, err := parseAttachments(c)
	if err != nil {
		return err
	}

	tmpl := templates.Get(c.FormValue("template"))
	user := userFromContext(c)
	owner := ""
	if user != nil {
		owner = user.Email
	}
	// Before claimSlug: a refusal after it would leave an empty site holding a MaxApps slot.
	err = s.build.CheckRunCap(auth.NormalizeEmail(owner))
	if err != nil {
		return echo.NewHTTPError(http.StatusTooManyRequests, err.Error())
	}
	// templates.Get falls back to byID[defaultID]; init() panics if that's
	// missing, so tmpl is non-nil at runtime.
	slug, err := s.claimSlug(c.Request().Context(), strings.TrimSpace(c.FormValue("slug")), user, tmpl.ID) //nolint:nilaway // see comment.
	if err != nil {
		return err
	}
	// effectiveTiersFor returns the user's AllowedModels merged over the
	// operator defaults so build.Service dispatches each tier against the
	// matching Runner.
	tiers := s.effectiveTiersFor(user)

	slog.Info("build.start", "slug", slug, "template", tmpl.ID, "attachments", len(attachments), "owner", owner, "tiers", tiers)
	err = s.startBuild(c, build.Params{
		Slug:         slug,
		Prompt:       prompt,
		LogKey:       "build",
		Template:     tmpl,
		SeedSkeleton: true,
		Attachments:  attachments,
		OwnerID:      owner,
		Tiers:        tiers,
	})
	// A burst passes the pre-check together; give back the slug a refused run claimed, or it sits empty on a MaxApps slot.
	var he *echo.HTTPError
	if errors.As(err, &he) && he.Code == http.StatusTooManyRequests {
		ctx := c.Request().Context()
		_, derr := s.deleteApp(ctx, slug)
		if derr != nil {
			slog.Error("build.cap_rollback_failed", "slug", slug, "err", derr)
		}
		s.registry.rebuildIndexesLogging(ctx)
	}
	return err
}

// claimSlug is the one slug minter: check-then-claim under createMu plus a create-only sidecar, so neither a same-slug race nor a quota burst gets two winners.
func (s *Server) claimSlug(ctx context.Context, requested string, user *auth.User, templateID string) (string, error) {
	s.createMu.Lock()
	defer s.createMu.Unlock()
	owner := ""
	if user != nil {
		owner = user.Email
	}
	slug, err := s.resolveSlug(ctx, requested)
	if err != nil {
		return "", err
	}
	// ponytail: --default-max-apps defaults to 0 (unlimited), so an invited user can mint sites without bound; picking a finite default is a product call on plan limits, upgrade path is a nonzero default in cmd/topbanana plus a note in the invite flow (audit, low).
	if s.auth != nil {
		quotaErr := quotas.CheckMaxApps(user, s.registry.countAppsFor(owner), s.quotaDefaults)
		if quotaErr != nil {
			if errors.Is(quotaErr, quotas.ErrMaxAppsReached) {
				return "", echo.NewHTTPError(http.StatusForbidden, quotaErr.Error())
			}
			return "", httpErr(http.StatusInternalServerError, "check quota", quotaErr)
		}
	}
	err = s.build.CreateMeta(ctx, slug, build.SiteMeta{Template: templateID, Created: time.Now().UTC(), OwnerID: owner})
	if errors.Is(err, store.ErrPrecondition) {
		return "", echo.NewHTTPError(http.StatusConflict, fmt.Sprintf("slug %q is already taken", slug))
	}
	if err != nil {
		return "", httpErr(http.StatusInternalServerError, "claim slug", err)
	}
	s.build.Revive(slug)
	// Registered before return so the caller's next request authorizes and the first TLS handshake passes HostAllowed.
	s.registry.markSlug(slug)
	if owner != "" {
		s.registry.setOwner(slug, owner)
	}
	return slug, nil
}

// resolveSlug returns either a validated user-provided slug or a freshly
// generated one. User-provided slugs are validated for shape and checked for
// collisions in S3.
func (s *Server) resolveSlug(ctx context.Context, requested string) (string, error) {
	if requested == "" {
		return s.allocateSlug(ctx)
	}
	err := validateSlug(requested)
	if err != nil {
		return "", echo.NewHTTPError(http.StatusBadRequest, err.Error())
	}
	existing, err := s.store.List(ctx, requested)
	if err != nil {
		return "", httpErr(http.StatusInternalServerError, "check slug", err)
	}
	if len(existing) > 0 {
		return "", echo.NewHTTPError(http.StatusConflict, fmt.Sprintf("slug %q is already taken", requested))
	}
	return requested, nil
}

// allocateSlug draws fresh slugs until it finds one that's unused in the
// bucket. The slug space is small enough (~500k combinations) that
// collisions are realistic once a few hundred apps exist, so the loop
// retries rather than returning the first hit. Used by /build's empty-slug
// path and by the remix handler.
func (s *Server) allocateSlug(ctx context.Context) (string, error) {
	const maxAttempts = 16
	for range maxAttempts {
		candidate := newSlug()
		existing, err := s.store.List(ctx, candidate)
		if err != nil {
			return "", httpErr(http.StatusInternalServerError, "check slug", err)
		}
		if len(existing) == 0 {
			return candidate, nil
		}
	}
	return "", echo.NewHTTPError(http.StatusInternalServerError, "could not allocate a free slug")
}

func validatePage(page string) error {
	if page == "" {
		return nil
	}
	if isTraversal(page) {
		return fmt.Errorf("invalid page %q", page)
	}
	return nil
}

// isTraversal reports whether a user-supplied object path attempts to escape
// its slug prefix. Rejects `..` segments, absolute paths, and Windows
// separators. Used by both the static proxy and validatePage so a single
// rule covers every code path that reaches the storage layer.
func isTraversal(p string) bool {
	// Delegate to the storage layer's canonical rule so the proxy/validatePage
	// gate and the per-Read/Write gate can never drift, and both stay covered
	// by the same fuzz target.
	return store.ValidateObjectPath(p) != nil
}

// reservedSlugs collide with platform routes/hosts and cannot be used as
// site slugs.
var reservedSlugs = map[string]bool{
	"www": true, "api": true, "edit": true, "apps": true,
	"status": true, "build": true, "events": true, "upload": true,
	"history": true, "settings": true, "test": true, "relint": true,
	"admin": true, "login": true, "logout": true,
	"workspace": true, "manage": true, "system": true,
	// Reserved for the multi-tenancy auth surface and ACME challenge paths.
	"auth": true, "webauthn": true, "acme": true, "well-known": true,
	"register": true, "account": true,
}

func validateSlug(slug string) error {
	if len(slug) < 3 || len(slug) > 30 {
		return errors.New("slug must be 3-30 characters")
	}
	for i, r := range slug {
		switch {
		case r >= 'a' && r <= 'z':
		case r >= '0' && r <= '9':
		case r == '-' && i != 0 && i != len(slug)-1:
		default:
			return errors.New("slug must be lowercase letters, digits, and hyphens (no leading/trailing hyphen)")
		}
	}
	if reservedSlugs[slug] {
		return fmt.Errorf("slug %q is reserved", slug)
	}
	return nil
}

// slugParam reads and validates the :slug route param, returning a 400 on a
// malformed slug. Every per-slug admin route already runs behind
// requireSlugOwnership (which validates first), so this is defence-in-depth for
// handlers invoked directly — e.g. from a unit test — and a one-line stand-in
// for the validate-or-400 prelude the handlers used to repeat verbatim.
func slugParam(c *echo.Context) (string, error) {
	slug := c.Param("slug")
	err := validateSlug(slug)
	if err != nil {
		return "", echo.NewHTTPError(http.StatusBadRequest, err.Error())
	}
	return slug, nil
}

func (s *sitesController) editSubmitHandler(c *echo.Context) error {
	slug := c.Param("slug")
	prompt := strings.TrimSpace(c.FormValue("prompt"))
	page := c.FormValue("page")

	if prompt == "" {
		return echo.NewHTTPError(http.StatusBadRequest, "prompt is required")
	}
	if len(prompt) > maxPromptBytes {
		return echo.NewHTTPError(http.StatusRequestEntityTooLarge,
			fmt.Sprintf("prompt is too long (max %d bytes)", maxPromptBytes))
	}
	err := validatePage(page)
	if err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, err.Error())
	}

	attachments, err := parseAttachments(c)
	if err != nil {
		return err
	}

	if s.buildInFlight(slug) {
		return echo.NewHTTPError(http.StatusConflict, "edit already in progress for this site")
	}

	ctx := c.Request().Context()
	// The canvas's element selection arrives as an ADDRESS (scope_el +
	// scope_page), never as markup: the server resolves it against the stored
	// source itself, so nothing a framed page's scripts could forge reaches
	// the agent prompt, and the markup the agent sees is the real stored
	// bytes rather than the /s-mount-rewritten serve.
	scopeBlock, scopeErr := s.resolveScopeBlock(ctx, slug, c.FormValue("scope_page"), c.FormValue("scope_el"))
	if scopeErr != nil {
		return echo.NewHTTPError(http.StatusBadRequest, scopeErr.Error())
	}
	meta := s.build.ReadMeta(ctx, slug)
	tmpl := build.EffectiveTemplate(meta)
	seeds := s.build.EditSeeds(ctx, slug, prompt)
	tiers := s.effectiveTiersFor(userFromContext(c))
	agentPrompt := s.build.EditPromptWithHistory(ctx, slug, prompt, page)
	if scopeBlock != "" {
		agentPrompt += "\n\n" + scopeBlock
	}
	// EffectiveTemplate wraps templates.Get, which is non-nil at runtime
	// (init guarantees defaultID is present).
	slog.Info("edit.start", "slug", slug, "page", page, "template", tmpl.ID, "seeds", len(seeds), "attachments", len(attachments), "scoped", scopeBlock != "", "user", callerEmail(c), "tiers", tiers) //nolint:nilaway // see comment.
	return s.startBuild(c, build.Params{
		Slug:        slug,
		Prompt:      agentPrompt,
		LogKey:      "edit",
		Template:    tmpl,
		Seeds:       seeds,
		Attachments: attachments,
		UserPrompt:  prompt,
		Page:        page,
		Tiers:       tiers,
	})
}

// relintHandler forces a fresh lint pass and, when issues are found, pushes
// them back to the agent for a fix-up build. On clean sites it redirects to
// the edit page with a flash banner — no LLM cycles spent.
func (s *sitesController) relintHandler(c *echo.Context) error {
	slug, err := slugParam(c)
	if err != nil {
		return err
	}

	if s.buildInFlight(slug) {
		return echo.NewHTTPError(http.StatusConflict, "build already in progress for this site")
	}

	ctx := c.Request().Context()
	meta := s.build.ReadMeta(ctx, slug)
	tmpl := build.EffectiveTemplate(meta)
	lintErrs := s.build.Lint(ctx, slug, tmpl)

	// Warnings are advisory: they must never spend an LLM run, and the agent
	// fix-up path has regenerated pages from error text alone before now.
	if len(lint.Blocking(lintErrs)) == 0 {
		slog.Info("relint.clean", "slug", slug, "warnings", len(lintErrs))
		return c.Redirect(http.StatusSeeOther, "/overview/"+slug+"?flash=lint-clean") //nolint:wrapcheck
	}

	// Clear deterministically fixable issues in-code before reaching for the
	// agent. AutoFix injects the /app.css substrate link (preserving all
	// existing content) and OptimizeCSS recompiles the stylesheet. A purely
	// mechanical relint — by far the common case — then re-lints clean and
	// never spawns an LLM. This matters beyond cost: the agent path has
	// regenerated pages from the error text alone and wiped site content.
	s.build.AutoFix(ctx, slug, lintErrs)
	s.build.OptimizeCSS(ctx, slug)
	residual := s.build.Lint(ctx, slug, tmpl)
	if len(lint.Blocking(residual)) == 0 {
		slog.Info("relint.autofixed", "slug", slug, "fixed", len(lintErrs)-len(residual))
		return c.Redirect(http.StatusSeeOther, "/overview/"+slug+"?flash=lint-autofixed") //nolint:wrapcheck
	}

	// Residual, non-mechanical issues need the agent. Relint should run
	// entirely on the Editor tier — the prompt is a lint-fix patch, well
	// within reach of the smaller model that already handles per-build
	// retries. Promoting the resolved Editor model into the Author slot of
	// the override flips every phase of the build over without having to
	// teach build.Service a per-call tier flag. Seed the agent with the
	// affected files (LintFixPrompt names them) so it edits in place rather
	// than writing blind.
	resolved := s.effectiveTiersFor(userFromContext(c))
	tiers := model.TierMap{model.TierAuthor: resolved.Resolve(model.TierEditor)}
	prompt := build.LintFixPrompt(residual)
	slog.Info("relint.start", "slug", slug, "issues", len(lint.Blocking(residual)), "template", tmpl.ID, "tiers", tiers)
	return s.startBuild(c, build.Params{
		Slug:     slug,
		Prompt:   prompt,
		LogKey:   "relint",
		Template: tmpl,
		Seeds:    s.build.EditSeeds(ctx, slug, prompt),
		Tiers:    tiers,
	})
}

func (s *sitesController) settingsSubmitHandler(c *echo.Context) error {
	slug, err := slugParam(c)
	if err != nil {
		return err
	}

	ctx := c.Request().Context()

	domains, derr := s.parseDomains(c.FormValue("domains"), slug)
	if derr != nil {
		return echo.NewHTTPError(http.StatusBadRequest, derr.Error())
	}
	// Proof is checked before the lock (DNS is slow) and only for hosts not already routed; saving again re-checks pending ones.
	cur := s.build.ReadMeta(ctx, slug)
	proven := map[string]bool{}
	for _, h := range domains {
		if !containsHost(cur.Domains, h) && s.provesControl(ctx, slug, cur.OwnerID, h) {
			proven[h] = true
		}
	}

	s.domainMu.Lock()
	defer s.domainMu.Unlock()
	domains, derr = s.parseDomains(c.FormValue("domains"), slug)
	if derr != nil {
		return echo.NewHTTPError(http.StatusBadRequest, derr.Error())
	}

	s.snapshotBefore(ctx, slug, snapshot.ReasonSettings)

	// Compare-and-set, not read-modify-write: the snapshot above takes long
	// enough on a real site that a co-owner's change to the same sidecar (a
	// share, a domain attach) lands inside the window, and a plain round-trip
	// would write it back out of existence. This form owns five fields; the
	// closure touches only those, so anything else a concurrent writer changed
	// survives the retry.
	var added []string
	_, err = s.build.UpdateMeta(ctx, slug, func(m *build.SiteMeta) {
		var routed, pending []string
		for _, h := range domains {
			if containsHost(m.Domains, h) || proven[h] {
				routed = append(routed, h)
			} else {
				pending = append(pending, h)
			}
		}
		added = newlyAddedDomains(m.Domains, routed)
		m.Domains = routed
		m.PendingDomains = pending
		// Only honour the override when the template doesn't already enable
		// functions. Templates that do (contact-form, guestbook, tiny-shop) keep
		// functions on regardless of the per-site bit, so the form's checked-state
		// always matches what the user sees.
		if base := templates.Get(m.Template); base == nil || !base.EnablesFunctions {
			m.EnablesFunctions = c.FormValue("enable_functions") == "on"
		}
		m.EnablesPublicAPI = c.FormValue("enable_public_api") == "on"
		m.Private = c.FormValue("private") == "on"
		m.CrossOriginIsolated = c.FormValue("cross_origin_isolated") == "on"
	})
	if err != nil {
		return httpErr(http.StatusInternalServerError, "save settings", err)
	}
	s.registry.rebuildIndexesLogging(ctx)
	s.preWarmCerts(added)
	slog.Info("settings.save", "slug", slug, "user", callerEmail(c), "domains", len(domains), "proven", len(proven), "private", c.FormValue("private") == "on")
	return c.Redirect(http.StatusSeeOther, "/manage/"+slug) //nolint:wrapcheck
}
