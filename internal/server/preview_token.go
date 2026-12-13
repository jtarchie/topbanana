package server

// Preview tokens let a PRIVATE site's subresources load inside the canvas.
// The canvas serves site HTML with a CSP sandbox (opaque origin), so the
// document's css/image fetches carry no cookies and the private gate would
// 404 them. The canvas instead mounts the site at /sp/{slug}/{token}/…: the
// token — an HMAC over slug, expiry, minter and the slug's epoch with a
// per-process random key — stands in for the session on that slug's static
// reads only, and only while the minter still has access.
//
// Scope of what a leaked token grants: read access to that one site's files
// for tokenTTL. The token is only ever embedded into pages served to someone
// who already passed canEdit, and the only scripts that could exfiltrate it
// are the site's own — which already contain the content it unlocks.
//
// ponytail: the key is per-process, so tokens die on deploy/restart and (if
// the app ever scales out) aren't valid across instances — the canvas just
// needs a reload. Upgrade path: derive the key from a configured secret.

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"strconv"
	"strings"
	"time"
)

const previewTokenTTL = time.Hour

var previewTokenKey = func() []byte {
	k := make([]byte, 32)
	_, err := rand.Read(k)
	if err != nil {
		panic("preview token key: " + err.Error()) // rand.Read failing means no crypto at all
	}
	return k
}()

// The MAC binds the minter and the slug's epoch: a token outlives neither the site it was minted on nor the minter's access to it.
func previewTokenMAC(slug string, exp int64, email string, epoch uint64) string {
	mac := hmac.New(sha256.New, previewTokenKey)
	mac.Write([]byte(slug + "|" + strconv.FormatInt(exp, 10) + "|" + email + "|" + strconv.FormatUint(epoch, 10)))
	return hex.EncodeToString(mac.Sum(nil))
}

// mintPreviewToken returns a token authorizing email's static reads of slug
// until the TTL passes. Format: {expiry-unix}.{base64url email}.{hex-hmac} —
// URL-safe, no padding.
func (s *Server) mintPreviewToken(slug, email string) string {
	exp := time.Now().Add(previewTokenTTL).Unix()
	return strconv.FormatInt(exp, 10) + "." + base64.RawURLEncoding.EncodeToString([]byte(email)) + "." +
		previewTokenMAC(slug, exp, email, s.build.Epoch(slug))
}

// validPreviewToken reports whether tok authorizes slug right now, re-checking
// that its minter still has access.
func (s *Server) validPreviewToken(ctx context.Context, slug, tok string) bool {
	expStr, rest, ok := strings.Cut(tok, ".")
	if !ok {
		return false
	}
	emailB64, macHex, ok := strings.Cut(rest, ".")
	if !ok {
		return false
	}
	exp, err := strconv.ParseInt(expStr, 10, 64)
	if err != nil || time.Now().Unix() > exp {
		return false
	}
	emailRaw, err := base64.RawURLEncoding.DecodeString(emailB64)
	if err != nil {
		return false
	}
	email := string(emailRaw)
	want := previewTokenMAC(slug, exp, email, s.build.Epoch(slug))
	if !hmac.Equal([]byte(macHex), []byte(want)) {
		return false
	}
	if !s.build.Live(slug, s.build.Epoch(slug)) {
		return false
	}
	if s.auth == nil {
		return true
	}
	_, err = s.authorizeSlugOwner(ctx, email, slug)
	return err == nil
}
