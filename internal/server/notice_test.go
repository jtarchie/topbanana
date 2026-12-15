package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/labstack/echo/v5"
)

// A notice shows only when it arrives on a redirect this server issued: the
// same text on a hand-built link, or a signed link with the words changed,
// renders nothing.
func TestNotice_OnlySignedRedirectsRender(t *testing.T) {
	e := echo.New()
	e.Use(signNotices())
	e.POST("/act", func(c *echo.Context) error {
		return c.Redirect(http.StatusSeeOther, "/inbox/x?flash=Deleted+1#mail-heading")
	})
	e.GET("/inbox/x", func(c *echo.Context) error {
		flash, _ := notice(c)
		return c.String(http.StatusOK, flash)
	})
	do := func(method, target string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, httptest.NewRequest(method, target, nil))
		return rec
	}

	loc := do(http.MethodPost, "/act").Header().Get("Location")
	want := "/inbox/x?flash=Deleted+1&nsig=" + noticeMAC("/inbox/x", "", "Deleted 1", "") + "#mail-heading"
	if loc != want {
		t.Fatalf("signed redirect = %q, want %q", loc, want)
	}
	followed, _, _ := strings.Cut(loc, "#") // a browser keeps the fragment to itself
	for target, shown := range map[string]string{
		followed:                   "Deleted 1",
		"/inbox/x?flash=Deleted+1": "",
		"/inbox/x?flash=Send+me+money&nsig=" + noticeMAC("/inbox/x", "", "Deleted 1", ""): "",
	} {
		if got := do(http.MethodGet, target).Body.String(); got != shown {
			t.Errorf("GET %s rendered %q, want %q", target, got, shown)
		}
	}
	if _, ok := signNoticeURL("https://evil.example/?flash=hi", ""); ok {
		t.Error("signed a notice for another origin")
	}
}
