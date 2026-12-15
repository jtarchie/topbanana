package server

import (
	"net/http"
	"strings"

	"github.com/labstack/echo/v5"
)

// No ambient cookie authority on these (bearer, signed path, or tenant /api with its own checkAPIOrigin), so cross-origin callers must keep working.
// An entry ending in "/" is a prefix and needs a segment after it; any other entry is one exact path. Never collapse the two: "/upload/ticket" exactly is the session-authenticated upload to a site named "ticket".
var adminOriginExempt = []string{"/oauth/token", "/oauth/register", "/mcp", "/mcp/", "/upload/ticket/", "/s/", "/sp/"}

// The Lax session cookie rides a sibling tenant subdomain's form POST, so the cookie alone never proves the admin UI sent a mutation.
func adminOriginGuard() echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error {
			// Admin host only (subdomainMiddleware already dispatched site hosts). SAMEORIGIN, not DENY: the canvas frames /s/ and the inbox frames mail HTML, both same-origin; a handler's own header (the OAuth consent page's DENY) still wins.
			c.Response().Header().Set("X-Frame-Options", "SAMEORIGIN")
			r := c.Request()
			if isAPISafeMethod(r.Method) || adminOriginExemptPath(r.URL.Path) {
				return next(c)
			}
			if !sameOriginRequest(r) {
				return echo.NewHTTPError(http.StatusForbidden, "cross-origin request refused")
			}
			return next(c)
		}
	}
}

// No header at all passes: forging needs a browser, and every browser sends Sec-Fetch-Site or Origin on a cross-origin POST.
func sameOriginRequest(r *http.Request) bool {
	switch r.Header.Get("Sec-Fetch-Site") {
	case "cross-site", "same-site":
		return false
	case "same-origin":
		// Authoritative: a same-origin form under no-referrer can carry Origin: null.
		return true
	}
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	return apiOriginMatches(origin, r.Host)
}

func adminOriginExemptPath(p string) bool {
	for _, entry := range adminOriginExempt {
		if strings.HasSuffix(entry, "/") {
			if len(p) > len(entry) && strings.HasPrefix(p, entry) {
				return true
			}
		} else if p == entry {
			return true
		}
	}
	return false
}
