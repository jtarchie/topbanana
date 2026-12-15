package server

import (
	"bytes"
	"html/template"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strings"

	"github.com/labstack/echo/v5"

	"github.com/jtarchie/topbanana/internal/domaddr"
	"github.com/jtarchie/topbanana/internal/store"
)

// This file owns the static-serve path: the per-slug proxy that reads stored
// objects out of S3 and serves them, plus its cache-header policy, content-type
// resolution, and the edit-toolbar/listener injection spliced into served HTML.
// Extracted from server.go so the serve path is navigable on its own.

// reservedProxyPrefixes are bucket paths the static proxy must never serve.
// Slugs themselves can't start with "_" (validateSlug), so these only apply
// to paths *within* a real slug — e.g. blocking GET /_state/data.json from
// leaking persisted form data on a site at slug.example.com.
var reservedProxyPrefixes = []string{store.StateDir, store.PendingDir, store.FunctionsDir, ".topbanana/", ".bloomhollow/", ".buildabear/"}

// reservedProxyPaths are exact bucket paths the static proxy must never
// serve. `.topbanana.json` is the per-site metadata sidecar; `.bloomhollow.json`
// and `.buildabear.json` are pre-rebrand names kept reserved so legacy sites
// can't leak metadata if the new file is missing.
var reservedProxyPaths = map[string]bool{
	".topbanana.json":   true,
	".bloomhollow.json": true,
	".buildabear.json":  true,
}

// reservedSitePath reports whether p is platform-managed and so never handed back as a file, by the proxy or by MCP read_file.
func reservedSitePath(p string) bool {
	if reservedProxyPaths[p] {
		return true
	}
	for _, pfx := range reservedProxyPrefixes {
		if strings.HasPrefix(p, pfx) {
			return true
		}
	}
	return false
}

func (s *Server) proxyHandler(c *echo.Context, slug string) error {
	ctx := c.Request().Context()

	reqPath := strings.TrimPrefix(c.Request().URL.Path, "/")
	if reqPath == "" {
		reqPath = "index.html"
	}

	// Reject traversal *before* the reserved-prefix check — otherwise a path
	// like `assets/../_state/data.json` slips past HasPrefix("_state/").
	if isTraversal(reqPath) || reservedSitePath(reqPath) {
		return notFound()
	}

	candidates := []string{reqPath}
	if !strings.HasSuffix(reqPath, ".html") {
		candidates = append(candidates, reqPath+".html", reqPath+"/index.html")
	}

	for _, candidate := range candidates {
		obj, err := s.store.Read(ctx, slug, candidate)
		if err != nil {
			return httpErr(http.StatusInternalServerError, "read object", err)
		}
		if obj.Content == "" {
			continue
		}

		ct := resolveContentType(obj.ContentType, candidate)
		isHTML := strings.HasPrefix(ct, "text/html")

		c.Response().Header().Set("ETag", obj.ETag)
		// A private site's files stay out of the disk cache entirely, as before.
		setProxyCacheHeaders(c, isHTML || s.registry.isPrivate(slug))

		// A CDN or a compressing hop hands the validator back weakened (W/"…"); it still names the same object.
		if strings.TrimPrefix(c.Request().Header.Get("If-None-Match"), "W/") == obj.ETag {
			return c.NoContent(http.StatusNotModified) //nolint:wrapcheck
		}
		if match := c.Request().Header.Get("If-Match"); match != "" && match != obj.ETag {
			return c.NoContent(http.StatusPreconditionFailed) //nolint:wrapcheck
		}

		if isHTML {
			return s.serveHTMLPage(c, slug, candidate, obj.Content, http.StatusOK)
		}
		return c.Blob(http.StatusOK, ct, []byte(obj.Content)) //nolint:wrapcheck
	}

	return s.serveSiteNotFound(c, slug)
}

// notFoundPage is the site-authored page served, with a 404 status, for any
// path that resolves to nothing. Only reached after the reserved/traversal
// guards, so it never answers a probe of _state/ or the sidecar.
const notFoundPage = "404.html"

// serveSiteNotFound serves the site's own 404.html when it has one, else the
// platform's generic 404. A failed read degrades to the generic page rather
// than a 500 — the visitor asked for a missing page either way.
func (s *Server) serveSiteNotFound(c *echo.Context, slug string) error {
	obj, err := s.store.Read(c.Request().Context(), slug, notFoundPage)
	if err != nil {
		slog.Warn("serve.not_found_page_read_failed", "slug", slug, "err", err)
		return notFound()
	}
	if obj.Content == "" {
		return notFound()
	}
	setProxyCacheHeaders(c, true)
	return s.serveHTMLPage(c, slug, notFoundPage, obj.Content, http.StatusNotFound)
}

// setProxyCacheHeaders picks cache headers for static-proxy responses based
// on whether we're serving the main app subdomain (admin previewing — always
// fresh) or a custom domain (cacheable, since a CDN sits in front).
//
// On the platform host "fresh" means two different things. A page is spliced
// per viewer (the owner's toolbar) under one ETag, so it must never be reused:
// no-store. An asset is the stored bytes and nothing else, so it may be kept
// and revalidated — no-cache still asks every time, but a 304 answers instead
// of the whole file, which is the difference between a game's wasm module
// downloading once and downloading on every visit. perViewer is the page case,
// and every file of a private site.
func setProxyCacheHeaders(c *echo.Context, perViewer bool) {
	h := c.Response().Header()
	if c.Get("custom_domain") == true {
		h.Set("Cache-Control", "public, max-age=300, s-maxage=3600")
		h.Set("Vary", "Accept-Encoding")
		return
	}
	if perViewer {
		h.Set("Cache-Control", "no-store")
		return
	}
	h.Set("Cache-Control", "private, no-cache")
}

// resolveContentType prefers the type recorded with the object. When that's
// missing or the legacy default (every pre-asset upload was stored as
// text/html), fall back to detecting from the file extension. Older sites
// have all files stamped text/html in S3, so the extension is the only
// signal for assets that were written via the agent's write_file tool —
// those are always HTML, so the default still works.
func resolveContentType(stored, name string) string {
	if stored != "" && stored != store.DefaultContentType {
		return stored
	}
	if ext := path.Ext(name); ext != "" {
		if ct := mime.TypeByExtension(ext); ct != "" {
			return ct
		}
	}
	if stored != "" {
		return stored
	}
	return store.DefaultContentType
}

// pathMountKey carries the mount prefix ("/s/{slug}" or "/sp/{slug}/{token}")
// for a request that reached the site proxy through a path mount rather than
// a subdomain or custom domain. Doubles as the base edit-mode URL rebasing
// rebuilds root-absolute links under.
const pathMountKey = "path_mount"

// previewTokenOKKey marks a request whose preview token validated — see
// previewTokenAllows for exactly how far that trust extends.
const previewTokenOKKey = "preview_token_ok"

// pathMountCSP is applied to every response served off the /s and /sp mounts (setPathMountHeaders). The
// `sandbox` directive gives the document an opaque origin: its scripts still
// run (the canvas selection script needs to), but they get no cookies, no
// credentialed fetch against the admin origin, and no access to the framing
// page — a hosted site's own JS can never act as the signed-in admin.
// frame-ancestors restricts embedding to the admin origin itself (the canvas
// iframe), so other sites can't frame the mount either.
//
// Deliberately a response header, not an iframe sandbox attribute: an
// attribute strips credentials from the REQUEST, which would blind the
// canEdit gate and kill edit mode — the header lets the server authenticate
// the request and then de-privilege the document it returns.
//
// Known limitation: the opaque origin makes the document's subresource
// fetches credential-less, so a PRIVATE site's css/images 404 inside the
// canvas (its HTML still renders). Acceptable until slice work adds a
// ticketed asset path; the alternative is hostile JS running as the admin.
const pathMountCSP = "sandbox allow-scripts allow-forms; frame-ancestors 'self'"

// serveHTMLPage renders a stored HTML page: canvas edit mode for an
// authorized ?tb_edit=1 request, otherwise the normal toolbar-injected,
// minified serve. status is 200 for a resolved page, 404 for the site's own
// 404.html.
func (s *Server) serveHTMLPage(c *echo.Context, slug, candidate, content string, status int) error {
	mount, _ := c.Get(pathMountKey).(string)
	if mount != "" && c.QueryParam("tb_edit") == "1" && s.canEdit(c, slug) {
		// Canvas edit mode: stamp every element with its address and inject
		// the selection script instead of the viewer toolbar. Served
		// unminified — the addresses must be resolvable against the stored
		// bytes, and this path is owner-only anyway.
		return c.HTML(http.StatusOK, canvasEditBody(content, mount)) //nolint:wrapcheck
	}
	body := s.injectEditToolbar(c, content, slug, candidate)
	minified, mErr := minifyHTMLBody(s.htmlMinifier, body)
	if mErr != nil {
		slog.Warn("serve.minify_failed", "slug", slug, "path", candidate, "err", mErr)
	}
	return c.HTML(status, minified) //nolint:wrapcheck
}

// canvasEditScriptTag loads the selection script from the admin origin —
// edit mode only ever renders inside the canvas page's same-origin iframe
// (the /s/:slug path), so an absolute path resolves to the admin host.
const canvasEditScriptTag = `<script src="/canvas.js" defer></script>`

// canvasEditBody prepares a page for the canvas editor: every element gets
// its data-tb-el address (see internal/domaddr — the same walk Resolve runs
// against the stored bytes, so the browser's reported address maps to an
// exact source span), the site's root-absolute references are rebased onto
// the mount the canvas iframe loads through (a page's href="/site.css"
// otherwise resolves to the admin origin's root and the site renders
// unstyled; for private sites the mount carries the preview token, which the
// rebased URLs must inherit), and the selection script is spliced in before
// </body>, or appended when the page has none.
func canvasEditBody(htmlContent, mount string) string {
	annotated := string(domaddr.AnnotateAndRebase([]byte(htmlContent), mount))
	if strings.Contains(annotated, "</body>") {
		return strings.Replace(annotated, "</body>", canvasEditScriptTag+"</body>", 1)
	}
	return annotated + canvasEditScriptTag
}

// injectEditToolbar inserts the theme-preview listener and (for owners) the
// edit toolbar before </body>. Skipped entirely on custom-domain responses
// so the CDN never caches admin bytes. On the platform domain the listener
// always ships — the workspace iframe needs it to drive live theme preview.
// It loads without the admin session cookie because the cookie isn't scoped
// to subdomains, and is a no-op without a postMessage opener, so direct
// visitors see no behavior change. The visible toolbar (edit links) stays
// gated on canEdit, since that does leak ownership. Returns the content
// unchanged when there's no </body> to splice into.
func (s *Server) injectEditToolbar(c *echo.Context, htmlContent, slug, page string) string {
	if c.Get("custom_domain") == true {
		return htmlContent
	}
	if !strings.Contains(htmlContent, "</body>") {
		return htmlContent
	}

	var buf bytes.Buffer
	err := s.tpl.ExecuteTemplate(&buf, "theme_preview_listener", nil)
	if err != nil {
		slog.Warn("theme_preview_listener.render_failed", "slug", slug, "err", err)
		return htmlContent
	}

	if s.canEdit(c, slug) {
		q := url.Values{"page": []string{page}}.Encode()
		editURL := s.adminURL(c, "/edit/"+slug) + "?" + q

		err := s.tpl.ExecuteTemplate(&buf, "toolbar", struct {
			EditURL template.URL
		}{
			EditURL: template.URL(editURL), //nolint:gosec // URL built from controlled inputs above.
		})
		if err != nil {
			slog.Warn("toolbar.render_failed", "slug", slug, "err", err)
			return htmlContent
		}
	} else {
		// canEdit-less branch still needs a </body> in the spliced payload
		// so the document closes properly after the listener.
		buf.WriteString("</body>")
	}

	return strings.Replace(htmlContent, "</body>", buf.String(), 1)
}
