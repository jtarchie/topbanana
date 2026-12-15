package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/labstack/echo/v5"

	"github.com/jtarchie/topbanana/auth"
	"github.com/jtarchie/topbanana/internal/build"
)

// TestNotice_BoundToPageAndUser: a signature minted on one page, or for one user, must not print the text anywhere else.
func TestNotice_BoundToPageAndUser(t *testing.T) {
	e := echo.New()
	e.Use(func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error {
			if who := c.Request().Header.Get("X-Test-User"); who != "" {
				c.Set(userContextKey, &auth.User{Email: who})
			}
			return next(c)
		}
	})
	e.Use(signNotices())
	e.POST("/act", func(c *echo.Context) error {
		return c.Redirect(http.StatusSeeOther, "/files/mine?flash=Pay+here")
	})
	show := func(c *echo.Context) error {
		flash, _ := notice(c)
		return c.String(http.StatusOK, flash)
	}
	e.GET("/files/mine", show)
	e.GET("/apps", show)
	do := func(method, target, who string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(method, target, nil)
		req.Header.Set("X-Test-User", who)
		e.ServeHTTP(rec, req)
		return rec
	}

	loc := do(http.MethodPost, "/act", "mallory@x").Header().Get("Location")
	_, query, _ := strings.Cut(loc, "?")
	for _, tc := range []struct{ target, who, want string }{
		{loc, "mallory@x", "Pay here"},
		{"/apps?" + query, "mallory@x", ""},
		{loc, "victim@x", ""},
	} {
		if got := do(http.MethodGet, tc.target, tc.who).Body.String(); got != tc.want {
			t.Errorf("GET %s as %s rendered %q, want %q", tc.target, tc.who, got, tc.want)
		}
	}
}

// TestFileOpsNextURL_DropsCallerNotices: next is caller-chosen, so its own flash/error must not ride into the signed redirect.
func TestFileOpsNextURL_DropsCallerNotices(t *testing.T) {
	t.Parallel()
	next := "/files/myslug?page=a.html&flash=evil&error=worse&nsig=forged"
	got := fileOpsNextURL(ctxWithForm(url.Values{"next": {next}}), "myslug", "done")
	u, err := url.Parse(got)
	if err != nil {
		t.Fatalf("parse %q: %v", got, err)
	}
	q := u.Query()
	if q["flash"][0] != "done" || len(q["flash"]) != 1 || q.Get("error") != "" || q.Get("nsig") != "" || q.Get("page") != "a.html" {
		t.Fatalf("fileOpsNextURL = %q, want only the handler's flash and the caller's other params", got)
	}
}

// TestNotice_FileOpRoundTrip: on the real router a file op's banner still reaches the page it redirects to, for the user who acted, and only there.
func TestNotice_FileOpRoundTrip(t *testing.T) {
	t.Parallel()
	r := newReuseRig(t, 0)
	ctx := context.Background()
	const owner = "notice@reuse.test"
	const slug = "notice-trip"
	r.seedSite(t, slug, build.SiteMeta{OwnerID: owner})
	err := r.store.Write(ctx, slug, "about.html", "<h1>x</h1>", "text/html", nil)
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	token, err := r.auth.InjectTestSession(ctx, owner, auth.RoleAdmin)
	if err != nil {
		t.Fatalf("session: %v", err)
	}
	cookie := &http.Cookie{Name: r.auth.SessionCookieName(), Value: token}
	do := func(req *http.Request) *httptest.ResponseRecorder {
		req.Host = "localhost:8080"
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		r.e.ServeHTTP(rec, req)
		return rec
	}

	form := url.Values{"_method": {"DELETE"}, "path": {"about.html"}, "confirm": {"about.html"}, "next": {"/manage/" + slug + "?flash=Pay+here"}}
	req := httptest.NewRequest(http.MethodPost, "/files/"+slug, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := do(req)
	loc := rec.Header().Get("Location")
	if rec.Code != http.StatusSeeOther || strings.Contains(loc, "Pay") {
		t.Fatalf("delete = %d %q, want a 303 carrying only the handler's notice", rec.Code, loc)
	}
	page := do(httptest.NewRequest(http.MethodGet, loc, nil)).Body.String()
	if !strings.Contains(page, "Deleted about.html") {
		t.Errorf("banner missing on %s", loc)
	}
	_, query, _ := strings.Cut(loc, "?")
	if strings.Contains(do(httptest.NewRequest(http.MethodGet, "/apps?"+query, nil)).Body.String(), "Deleted about.html") {
		t.Error("banner replayed on /apps")
	}
}
