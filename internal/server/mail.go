package server

import (
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/jtarchie/mailcatch/mailparse"
	"github.com/jtarchie/mailcatch/mailstore"
	"github.com/labstack/echo/v5"

	"github.com/jtarchie/topbanana/auth"
	"github.com/jtarchie/topbanana/internal/build"
)

// mailController is the per-site caught-mail surface: owner + collaborators read it (canAccess via `owns`), only a super admin turns it on.
type mailController struct{ *Server }

func (s *mailController) register(g *echo.Group, owns echo.MiddlewareFunc) {
	g.GET("/mail/:slug", s.listHandler, owns)
	g.POST("/mail/:slug/settings", s.settingsHandler, owns)
	g.POST("/mail/:slug/clear", s.clearHandler, owns)
	g.GET("/mail/:slug/m/:inbox/:id", s.messageHandler, owns)
	g.GET("/mail/:slug/m/:inbox/:id/html", s.htmlHandler, owns)
	g.GET("/mail/:slug/m/:inbox/:id/raw", s.rawHandler, owns)
	g.POST("/mail/:slug/m/:inbox/:id/delete", s.deleteHandler, owns)
}

// mailHTMLCSP sandboxes mail HTML: no scripts, forms, remote fetches (tracking pixels) or same-origin access to the admin app.
const mailHTMLCSP = "sandbox allow-popups allow-popups-to-escape-sandbox; default-src 'none'; img-src data:; " +
	"style-src 'unsafe-inline'; font-src data:; frame-ancestors 'self'"

const mailListLimit = 200

type mailTTLChoice struct {
	Hours int
	Label string
}

// mailTTLChoices are the retention options the owner picks from; a closed list keeps a forged form from setting years.
var mailTTLChoices = []mailTTLChoice{{1, "1 hour"}, {24, "1 day"}, {24 * 7, "7 days"}, {24 * 30, "30 days"}}

// mailData backs the one-message page. The list lives on the Inbox tab and
// the settings on the Settings tab; this controller keeps the message routes
// and the POSTs behind both.
type mailData struct {
	Chrome
	Message *mailstore.Message
	Body    mailparse.Body
}

// listHandler keeps old /mail/:slug links working now that the list is a
// section of the Inbox tab.
func (s *mailController) listHandler(c *echo.Context) error {
	slug, err := slugParam(c)
	if err != nil {
		return err
	}
	return c.Redirect(http.StatusFound, mailListURL(slug, "")) //nolint:wrapcheck // echo renders its own errors
}

// mailListURL is where the caught-mail list lives, with an optional flash.
func mailListURL(slug, flash string) string {
	u := "/inbox/" + slug
	if flash != "" {
		u += "?flash=" + url.QueryEscape(flash)
	}
	return u + "#mail-heading"
}

// lookup fetches one message keyed by slug, inbox and id together; any mismatch is a 404, never a hint that the id exists elsewhere.
func (s *mailController) lookup(c *echo.Context) (string, mailstore.Message, error) {
	slug, err := slugParam(c)
	if err != nil {
		return "", mailstore.Message{}, err
	}
	inbox, ok := mailstore.NormalizeInbox(c.Param("inbox"))
	if !ok {
		return "", mailstore.Message{}, notFound()
	}
	m, err := s.mail.Get(c.Request().Context(), slug, inbox, c.Param("id"))
	if errors.Is(err, mailstore.ErrNotFound) {
		return "", mailstore.Message{}, notFound()
	}
	if err != nil {
		return "", mailstore.Message{}, httpErr(http.StatusInternalServerError, "read mail", err)
	}
	return slug, m, nil
}

func (s *mailController) messageHandler(c *echo.Context) error {
	slug, m, err := s.lookup(c)
	if err != nil {
		return err
	}
	return s.render(c, "mail", mailData{
		Chrome:  s.siteChrome(c, slug, s.build.ReadMeta(c.Request().Context(), slug).Title, "inbox"),
		Message: &m,
		Body:    mailparse.ParseBody(m.Raw),
	})
}

// htmlHandler is only ever framed by the message page; <base target=_blank> makes links leave the sandbox as new tabs.
func (s *mailController) htmlHandler(c *echo.Context) error {
	_, m, err := s.lookup(c)
	if err != nil {
		return err
	}
	h := c.Response().Header()
	h.Set("Content-Security-Policy", mailHTMLCSP)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	return c.HTML(http.StatusOK, `<!doctype html><meta charset="utf-8"><base target="_blank">`+mailparse.ParseBody(m.Raw).HTML) //nolint:wrapcheck // echo renders its own errors
}

func (s *mailController) rawHandler(c *echo.Context) error {
	_, m, err := s.lookup(c)
	if err != nil {
		return err
	}
	c.Response().Header().Set("X-Content-Type-Options", "nosniff")
	return c.Blob(http.StatusOK, "text/plain; charset=utf-8", m.Raw) //nolint:wrapcheck // echo renders its own errors
}

func (s *mailController) deleteHandler(c *echo.Context) error {
	slug, m, err := s.lookup(c)
	if err != nil {
		return err
	}
	err = s.mail.Delete(c.Request().Context(), slug, m.Inbox, m.ID)
	if err != nil && !errors.Is(err, mailstore.ErrNotFound) {
		return httpErr(http.StatusInternalServerError, "delete mail", err)
	}
	return c.Redirect(http.StatusSeeOther, mailListURL(slug, "Message deleted.")) //nolint:wrapcheck // echo renders its own errors
}

func (s *mailController) clearHandler(c *echo.Context) error {
	slug, err := slugParam(c)
	if err != nil {
		return err
	}
	n, err := s.mail.DeleteTenant(c.Request().Context(), slug)
	if err != nil {
		return httpErr(http.StatusInternalServerError, "clear mail", err)
	}
	return c.Redirect(http.StatusSeeOther, mailListURL(slug, "Deleted "+strconv.Itoa(n)+" messages.")) //nolint:wrapcheck // echo renders its own errors
}

// settingsHandler lets anyone with access pick retention, but only a super admin flips MailEnabled: it opens our MX to the world for this site.
func (s *mailController) settingsHandler(c *echo.Context) error {
	slug, err := slugParam(c)
	if err != nil {
		return err
	}
	hours, err := strconv.Atoi(c.FormValue("ttl_hours"))
	if err != nil || !validMailTTL(hours) {
		return httpErr(http.StatusBadRequest, "pick one of the listed retention periods", err)
	}
	u := userFromContext(c)
	super := u != nil && u.Role == auth.RoleSuperAdmin
	enable := strings.EqualFold(c.FormValue("enabled"), "on")

	ctx := c.Request().Context()
	_, err = s.build.UpdateMeta(ctx, slug, func(m *build.SiteMeta) {
		m.MailTTLHours = hours
		if super {
			m.MailEnabled = enable
		}
	})
	if err != nil {
		return httpErr(http.StatusInternalServerError, "save mail settings", err)
	}
	// The mail index is what the SMTP resolver reads; without a rebuild a toggle wouldn't take effect until the next unrelated save.
	s.registry.rebuildIndexesLogging(ctx)
	return c.Redirect(http.StatusSeeOther, manageFlash(slug, "Mail settings saved.")+"#mail-heading") //nolint:wrapcheck // echo renders its own errors
}

func validMailTTL(hours int) bool {
	for _, t := range mailTTLChoices {
		if t.Hours == hours {
			return true
		}
	}
	return false
}
