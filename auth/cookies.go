package auth

import (
	"net/http"
	"strings"
)

// hostCookiePrefix pins a cookie to the exact host: a sibling tenant subdomain cannot set or shadow it with a Domain=parent copy.
const hostCookiePrefix = "__Host-"

// The library lower-cases whatever prefix it is given, so __Host- cannot go through WithSessionCookieNamePrefix; the names are rewritten at the edge instead.
func (a *Auth) libCookieNames() []string {
	return []string{a.libSessionCookieName, a.libAuthCookieName}
}

func (a *Auth) hostCookies() bool { return !a.cfg.InsecureCookies }

// withHostCookies maps __Host-<name> in to the library's <name> (dropping any bare <name>, which a sibling could have planted) and the library's Set-Cookie back out.
func (a *Auth) withHostCookies(next http.Handler) http.Handler {
	if !a.hostCookies() {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(&hostCookieWriter{ResponseWriter: w, names: a.libCookieNames()}, a.toLibCookies(r))
	})
}

func (a *Auth) toLibCookies(r *http.Request) *http.Request {
	lib := a.libCookieNames()
	r2 := r.Clone(r.Context())
	pairs := []string{}
	for _, ck := range r.Cookies() {
		name := ck.Name
		if isOneOf(name, lib) {
			continue
		}
		if bare, ok := strings.CutPrefix(name, hostCookiePrefix); ok && isOneOf(bare, lib) {
			name = bare
		}
		pairs = append(pairs, name+"="+ck.Value)
	}
	r2.Header.Set("Cookie", strings.Join(pairs, "; "))
	return r2
}

func isOneOf(s string, set []string) bool {
	for _, v := range set {
		if s == v {
			return true
		}
	}
	return false
}

// hostCookieWriter renames the library's Set-Cookie lines just before headers go out; it always sets Path=/ and Secure, which __Host- requires.
type hostCookieWriter struct {
	http.ResponseWriter
	names   []string
	written bool
}

func (w *hostCookieWriter) rewrite() {
	if w.written {
		return
	}
	w.written = true
	h := w.Header()
	lines := h.Values("Set-Cookie")
	h.Del("Set-Cookie")
	for _, line := range lines {
		for _, n := range w.names {
			if strings.HasPrefix(line, n+"=") {
				line = hostCookiePrefix + line
				break
			}
		}
		h.Add("Set-Cookie", line)
	}
}

func (w *hostCookieWriter) WriteHeader(code int) {
	w.rewrite()
	w.ResponseWriter.WriteHeader(code)
}

func (w *hostCookieWriter) Write(b []byte) (int, error) {
	w.rewrite()
	return w.ResponseWriter.Write(b) //nolint:wrapcheck
}

// Logout is Passkey.Logout under the host-cookie names.
func (a *Auth) Logout(w http.ResponseWriter, r *http.Request) {
	if !a.hostCookies() {
		a.Passkey.Logout(w, r)
		return
	}
	hw := &hostCookieWriter{ResponseWriter: w, names: a.libCookieNames()}
	a.Passkey.Logout(hw, a.toLibCookies(r))
	// Logout only sets headers; the caller's redirect writes them, so rename now.
	hw.rewrite()
}
