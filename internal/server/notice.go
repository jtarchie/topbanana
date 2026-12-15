package server

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/url"
	"strings"

	"github.com/labstack/echo/v5"
)

// Notices are the ?flash= / ?error= banners a POST leaves for the page it
// redirects to. The text rides in the URL, so without a check anyone can
// mail out a link that prints their own words in one of our success or error
// banners. Every redirect we issue is therefore signed on the way out
// (signNotices) and a page shows a notice only when the signature matches
// (notice). Signing happens in one response hook rather than at each of the
// thirty-odd redirects, so a new one is covered without remembering to be.
//
// The canvas and Overview compare ?flash= against fixed sentinels instead and
// never print it, so they read the raw parameter.
//
// ponytail: signed with previewTokenKey, which is per-process. After a
// restart, or across instances, a pending notice fails the check and is
// silently dropped — the action still happened. Derive the key from a
// configured secret when preview tokens do.

const noticeSigParam = "nsig"

// noticeMAC binds the text to the page and the signed-in user, so a notice minted on one page, or by one user, prints nowhere else.
func noticeMAC(page, who, flash, errMsg string) string {
	mac := hmac.New(sha256.New, previewTokenKey)
	mac.Write([]byte("notice\x00" + page + "\x00" + who + "\x00" + flash + "\x00" + errMsg))
	return hex.EncodeToString(mac.Sum(nil)[:16])
}

// signNotices appends the signature to any redirect that carries a notice.
func signNotices() echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error {
			resp, err := echo.UnwrapResponse(c.Response())
			if err == nil {
				resp.Before(func() {
					h := resp.Header()
					if signed, ok := signNoticeURL(h.Get("Location"), noticeWho(c)); ok {
						h.Set("Location", signed)
					}
				})
			}
			return next(c)
		}
	}
}

// signNoticeURL inserts the signature ahead of any #fragment. The query is
// appended to as a string, not re-encoded, so the rest of the URL is
// byte-for-byte what the handler wrote.
func signNoticeURL(loc, who string) (string, bool) {
	if !strings.Contains(loc, "flash=") && !strings.Contains(loc, "error=") {
		return "", false
	}
	u, err := url.Parse(loc)
	if err != nil || u.IsAbs() {
		return "", false // never vouch for a notice on someone else's origin
	}
	q := u.Query()
	if q.Get("flash") == "" && q.Get("error") == "" {
		return "", false
	}
	base, frag, hasFrag := strings.Cut(loc, "#")
	base += "&" + noticeSigParam + "=" + noticeMAC(u.Path, who, q.Get("flash"), q.Get("error"))
	if hasFrag {
		base += "#" + frag
	}
	return base, true
}

// notice returns the flash and error text for this request, or two empty
// strings when the URL does not carry our signature for exactly that text.
func notice(c *echo.Context) (flash, errMsg string) {
	flash, errMsg = c.QueryParam("flash"), c.QueryParam("error")
	if flash == "" && errMsg == "" {
		return "", ""
	}
	if !hmac.Equal([]byte(c.QueryParam(noticeSigParam)), []byte(noticeMAC(c.Request().URL.Path, noticeWho(c), flash, errMsg))) {
		return "", ""
	}
	return flash, errMsg
}

// noticeWho is the signed-in user requireUser set, or "" on an anonymous page.
func noticeWho(c *echo.Context) string {
	if u := userFromContext(c); u != nil {
		return u.Email
	}
	return ""
}

// flashNotice is notice for the pages that have no error banner.
func flashNotice(c *echo.Context) string {
	flash, _ := notice(c)
	return flash
}
