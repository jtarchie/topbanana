package server

import (
	"bytes"
	"io"
	"net/http"
	"path"
	"strings"

	"github.com/labstack/echo/v5"
	"github.com/labstack/echo/v5/middleware"

	"github.com/jtarchie/topbanana/auth"
)

// maxOverrideBodyBytes bounds the pre-auth `_method` probe: every override form in templates/ is a few fields (rename, delete, quotas, undo), and anything bigger is never read here.
const maxOverrideBodyBytes = 64 << 10

// methodOverrideMiddleware lets an HTML form — which can only emit GET or POST —
// drive a PATCH/PUT/DELETE route by carrying the intended verb in a `_method`
// field (urlencoded body) or the X-HTTP-Method-Override header (fetch clients).
// It runs Pre (before routing) so the router matches on the rewritten method.
// Only POST is eligible, and only the three mutating overrides are honored, so a
// stray field can't downgrade a POST to GET. The body is read only for
// urlencoded posts, leaving multipart upload/attachment routes untouched.
func methodOverrideMiddleware() echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error {
			r := c.Request()
			if r.Method == http.MethodPost {
				override := r.Header.Get("X-HTTP-Method-Override")
				// Parse the urlencoded body while the method is still POST: Go's
				// ParseForm only reads the body for POST/PUT/PATCH, so once we
				// rewrite to DELETE the downstream handler could no longer read
				// its form fields. parseFormPreservingBody populates r.PostForm
				// (so DELETE/PUT/PATCH handlers see their fields) AND restores
				// r.Body, so apiHandler -> buildSandboxRequest — which reads the
				// raw body itself — still sees a full request.form for native
				// <form method=post> submissions. PostFormValue alone would drain
				// r.Body to EOF and silently empty request.form.
				// Unknown or oversized length: skip the probe rather than read (or truncate) a body before routing and auth.
				if strings.HasPrefix(r.Header.Get("Content-Type"), "application/x-www-form-urlencoded") &&
					r.ContentLength >= 0 && r.ContentLength <= maxOverrideBodyBytes {
					formMethod := parseFormPreservingBody(r)
					if override == "" {
						override = formMethod
					}
				}
				switch strings.ToUpper(override) {
				case http.MethodPut, http.MethodPatch, http.MethodDelete:
					r.Method = strings.ToUpper(override)
				}
			}
			return next(c)
		}
	}
}

// parseFormPreservingBody reads and parses the urlencoded body to populate
// r.PostForm / r.Form (so handlers keep working after the verb is rewritten to
// DELETE/PUT/PATCH, where net/http's ParseForm no longer touches the body),
// then restores r.Body so handlers that read the raw body directly (apiHandler
// -> buildSandboxRequest) still see the full payload. Returns the `_method`
// override field, or "" when there's no body or a read error.
func parseFormPreservingBody(r *http.Request) string {
	if r.Body == nil {
		return ""
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxOverrideBodyBytes))
	if err != nil {
		return ""
	}
	// Restore the body, ParseForm while still POST (drains the restored copy),
	// then restore once more for the raw-body readers downstream.
	r.Body = io.NopCloser(bytes.NewReader(raw))
	_ = r.ParseForm()
	r.Body = io.NopCloser(bytes.NewReader(raw))
	return r.PostForm.Get("_method")
}

// subdomainMiddleware dispatches by Host:
//
//  1. main domain (or loopback) → admin routes (gated by requireUser).
//  2. `*.<domain>` subdomain    → proxy/api for that slug.
//  3. registered custom domain  → proxy/api for the owning slug, with the
//     custom-domain flag set so cache headers go public and the toolbar
//     stays hidden.
//  4. anything else             → 404 (don't let unknown Host headers fall
//     through to admin routes — that's the leak we're closing).
//
// Path-based dispatch inside cases 2 and 3:
//  1. /api/{name}  → apiHandler (only when the template enabled functions)
//  2. anything else → proxyHandler (static)
func (s *Server) subdomainMiddleware() echo.MiddlewareFunc {
	// Compression wraps only site traffic: the admin host streams SSE and sits
	// outside this branch, and a site on its platform host has no CDN in
	// front to compress for it — a wasm module or bundled script otherwise
	// goes over the wire at full size.
	// ponytail: gzips per request; compressible objects are already zstd at rest, serve those bytes directly if CPU ever shows up.
	gz := middleware.GzipWithConfig(middleware.GzipConfig{
		MinLength: 1024,
		Skipper:   func(c *echo.Context) bool { return precompressedExts[strings.ToLower(path.Ext(c.Request().URL.Path))] },
	})
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error {
			host := stripPort(c.Request().Host)
			// Handlers downstream read the raw Host; refusing the dotted spelling keeps them from ever seeing it.
			if strings.HasSuffix(host, ".") {
				return notFound()
			}

			if host == s.domain || fallThroughHosts[host] {
				return next(c)
			}

			if slug, ok := strings.CutSuffix(host, "."+s.domain); ok {
				// Same three-gate check as HostAllowed: reject nested
				// subdomains, invalid slug shape, and slugs that don't
				// correspond to a real app. Stops scanner traffic from
				// generating per-request log noise and from waking up the S3
				// lookup path.
				// Inside gz like a known slug: the wrapper adds Vary, and a private site's 404 (from dispatchSite) must not differ from this one.
				return gz(func(c *echo.Context) error {
					if strings.Contains(slug, ".") || validateSlug(slug) != nil || !s.registry.slugExists(slug) {
						return notFound()
					}
					return s.dispatchSite(c, slug)
				})(c)
			}

			if slug, ok := s.registry.lookupCustomDomain(host); ok {
				c.Set("custom_domain", true)
				return gz(func(c *echo.Context) error { return s.dispatchSite(c, slug) })(c)
			}

			return notFound()
		}
	}
}

// precompressedExts are formats that already carry their own compression;
// gzipping them again spends CPU to save nothing.
var precompressedExts = map[string]bool{
	".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".webp": true, ".ico": true,
}

// pathRouteHandler serves a hosted site via /s/:slug[/...], reusing the
// dispatchSite path that the subdomain route also funnels through. Slug
// validation mirrors subdomainMiddleware so an unknown or malformed slug
// returns 404 instead of leaking the existence of admin routes. The URL
// path is rewritten in place so proxyHandler / apiHandler see the relative
// site path (e.g. /about.html, /api/submit), exactly as they would on the
// subdomain.
func (s *Server) pathRouteHandler(c *echo.Context) error {
	slug := c.Param("slug")
	if validateSlug(slug) != nil || !s.registry.slugExists(slug) {
		return notFound()
	}

	req := c.Request()
	rest := strings.TrimPrefix(req.URL.Path, "/s/"+slug)
	if rest == "" {
		rest = "/"
	}
	req.URL.Path = rest

	// Mark the request as path-mounted: /s serves hosted-site content on the
	// SAME origin as the authenticated admin UI, so its HTML gets a CSP
	// sandbox (see serveHTMLPage) that strips the document's origin — without
	// it, any site's own <script> runs with the admin origin's cookies and a
	// link to /s/<attacker-slug>/x.html is account takeover. The value is the
	// mount prefix, so edit-mode URL rebasing rebuilds links under the same
	// mount the document came from.
	c.Set(pathMountKey, "/s/"+slug)

	return s.dispatchSite(c, slug)
}

// tokenPreviewHandler is the /sp/{slug}/{token} mount: identical to /s except
// a valid preview token stands in for the session on the private-site gate.
// It exists because canvas pages are CSP-sandboxed (opaque origin) and their
// subresource fetches carry no cookies — a private site's css/images would
// 404 in the editor. The token rides the path, so every relative and rebased
// URL inherits it.
func (s *Server) tokenPreviewHandler(c *echo.Context) error {
	slug := c.Param("slug")
	token := c.Param("token")
	if validateSlug(slug) != nil || !s.registry.slugExists(slug) || !s.validPreviewToken(c.Request().Context(), slug, token) {
		return notFound()
	}

	req := c.Request()
	prefix := "/sp/" + slug + "/" + token
	rest := strings.TrimPrefix(req.URL.Path, prefix)
	if rest == "" {
		rest = "/"
	}
	req.URL.Path = rest

	c.Set(pathMountKey, prefix)
	c.Set(previewTokenOKKey, true)
	return s.dispatchSite(c, slug)
}

// dispatchSite routes a request that's already been mapped to a slug to either
// /api or the static proxy. Private slugs are gated here — anyone but the
// owner (or a super admin) gets a 404 so the existence of a private site
// can't be inferred from the status code.
func (s *Server) dispatchSite(c *echo.Context, slug string) error {
	reqPath := c.Request().URL.Path
	if s.registry.isPrivate(slug) {
		if !s.callerCanViewPrivate(c, slug) && !previewTokenAllows(c, reqPath) {
			return notFound()
		}
		// On /s the gate above is passed by the admin session, which a sibling subdomain's POST carries too; adminOriginGuard exempts /s, so check here.
		if c.Get(pathMountKey) != nil && !isAPISafeMethod(c.Request().Method) && !sameOriginRequest(c.Request()) {
			return echo.NewHTTPError(http.StatusForbidden, "cross-origin request refused")
		}
	}
	// Past the private gate, so naming the site on its error page leaks
	// nothing the visitor couldn't already see.
	c.Set(siteSlugKey, slug)
	s.setIsolationHeaders(c, slug)
	setPathMountHeaders(c)
	// Event-photo-wall reserved endpoints (POST /_photos, GET /_photos/approved).
	// Claimed only when the path shape matches, so non-photo-wall sites don't
	// pay a metadata read on every request.
	if handled, err := s.dispatchPhotoWall(c, slug, reqPath); handled {
		return err
	}
	if name, ok := strings.CutPrefix(reqPath, "/api/"); ok {
		return s.apiHandler(c, slug, name)
	}
	return s.proxyHandler(c, slug)
}

// setIsolationHeaders makes an opted-in site cross-origin isolated, which is
// the browser's precondition for SharedArrayBuffer (threaded WebAssembly).
// Set here rather than in serveHTMLPage because the pair has to ride on more
// than the document: a worker script is only loadable by an isolated page when
// its own response carries COEP, and a function that returns a page should be
// isolated like a stored one (functions cannot override these: see allowedFunctionHeaders).
//
// The /s and /sp mounts are skipped: their HTML is CSP-sandboxed to an opaque
// origin, which can never be isolated, so the headers would only block the
// canvas from framing it. A threaded build falls back to single-threaded there.
func (s *Server) setIsolationHeaders(c *echo.Context, slug string) {
	if c.Get(pathMountKey) != nil || !s.registry.isIsolated(slug) {
		return
	}
	h := c.Response().Header()
	h.Set("Cross-Origin-Opener-Policy", "same-origin")
	h.Set("Cross-Origin-Embedder-Policy", "require-corp")
}

// setPathMountHeaders sandboxes every /s and /sp response, not just stored HTML: an SVG, an XHTML file or a function's HTML is a document too, and on this mount it shares the admin origin. Set after the private gate, so a private site's 404 matches an unknown slug's. Functions cannot override it (see allowedFunctionHeaders).
func setPathMountHeaders(c *echo.Context) {
	if c.Get(pathMountKey) == nil {
		return
	}
	h := c.Response().Header()
	h.Set("Content-Security-Policy", pathMountCSP)
	h.Set("X-Content-Type-Options", "nosniff")
}

// previewTokenAllows reports whether a validated preview token satisfies the
// private-site gate for this request. Deliberately narrower than a session:
// static GET/HEAD reads only — never /api handlers or the photo-wall
// endpoints, so a leaked token can read the site's files (which the pages it
// was embedded in already contain) but can't act on the site.
func previewTokenAllows(c *echo.Context, reqPath string) bool {
	if c.Get(previewTokenOKKey) != true {
		return false
	}
	m := c.Request().Method
	if m != http.MethodGet && m != http.MethodHead {
		return false
	}
	return !strings.HasPrefix(reqPath, "/api/") && !strings.HasPrefix(reqPath, "/_photos")
}

// callerCanViewPrivate answers whether the request's session belongs to a
// user permitted to see a private site. The subdomain path doesn't go
// through requireUser so we read the session cookie directly — the same
// cookie the admin chain uses, just resolved inline without erroring on
// miss. Disabled accounts never pass. Super admins always do; otherwise the
// email must own the site or appear in its collaborator list.
func (s *Server) callerCanViewPrivate(c *echo.Context, slug string) bool {
	if s.auth == nil {
		return false
	}
	email, ok := s.currentSessionEmail(c)
	if !ok {
		return false
	}
	// Load the record before deciding anything. The index answers "who may
	// work on this site", not "is this account still allowed to sign in" —
	// disabling a user is the operator's kill switch, and revoking their
	// sessions is explicitly best-effort (adminUserSetDisabledHandler reports
	// the failure and continues), so a warm cookie has to be re-checked here
	// the same way requireUser and canEdit do it.
	u, err := s.auth.Users.LookupCached(c.Request().Context(), email)
	if err != nil || u.Disabled {
		return false
	}
	if u.Role == auth.RoleSuperAdmin {
		return true
	}
	return s.registry.canAccess(slug, u.Email)
}

// hstsMiddleware advertises HSTS only when the request actually arrived over
// TLS (c.Request().TLS != nil — true on the autocert HTTPS listener, false
// on `task local` plain HTTP). Two years is the long-standing recommendation;
// includeSubDomains covers per-slug subdomains. Preload is intentionally off
// — wait for a few weeks of clean issuance before opting in (it's irrevocable
// for ~12 months).
func hstsMiddleware() echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error {
			if c.Request().TLS != nil {
				c.Response().Header().Set("Strict-Transport-Security", "max-age=63072000; includeSubDomains")
			}
			return next(c)
		}
	}
}

// HostAllowed mirrors subdomainMiddleware's dispatch table: the host is
// recognised if it's the main domain (or a loopback fall-through), a *valid*
// slug subdomain (single label that passes validateSlug), or a registered
// custom domain. Exported so the autocert HostPolicy can reuse the same
// source of truth — without the validateSlug check, scanners pummeling us
// with hosts like "whm.whm.x.apps.jtarchie.com" would each trigger a new LE
// issuance attempt and burn the 50/week per-registered-domain rate limit.
func (s *Server) HostAllowed(host string) bool {
	host = strings.ToLower(stripPort(host))
	if strings.HasSuffix(host, ".") {
		return false
	}
	if host == s.domain || fallThroughHosts[host] {
		return true
	}
	if prefix, ok := strings.CutSuffix(host, "."+s.domain); ok {
		// Three gates in order of cost: cheap shape check first (rejects
		// nested subdomains), then validateSlug (cheap), then the slug
		// existence check (in-memory map lookup) — anything past the shape
		// gate that doesn't name a real app gets refused before autocert
		// ever calls Let's Encrypt. Without this last gate, a scanner
		// hitting "foo.apps.jtarchie.com" triggers a real LE issuance and
		// burns a slot in the 50/week per-registered-domain rate limit.
		if strings.Contains(prefix, ".") {
			return false
		}
		if validateSlug(prefix) != nil {
			return false
		}
		return s.registry.slugExists(prefix)
	}
	_, ok := s.registry.lookupCustomDomain(host)
	return ok
}
