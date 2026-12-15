package auth

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
)

// enrollBodyLimit caps every ceremony body: begin wants {"username": "..."}, finish a "none"-attestation credential, and all four are anonymous.
const enrollBodyLimit = 4 << 10

// SetEnrollmentCookie opens a grant for email and hands its secret to this browser only; registerBegin from anywhere else is refused.
func (a *Auth) SetEnrollmentCookie(w http.ResponseWriter, r *http.Request, email string) error {
	secret, err := a.Users.OpenEnrollment(r.Context(), email)
	if err != nil {
		return err
	}
	//nolint:gosec // Secure is off only under InsecureCookies (plain-HTTP dev), like the library's own cookies.
	http.SetCookie(w, &http.Cookie{
		Name:     a.enrollCookieName,
		Value:    secret,
		Path:     "/",
		MaxAge:   int(EnrollmentGrantTTL.Seconds()),
		Secure:   !a.cfg.InsecureCookies,
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
	})
	return nil
}

// MountRoutes mounts the passkey ceremony behind the enrollment gate; mounting a.Passkey directly would make the grant email-keyed again.
func (a *Auth) MountRoutes(mux *http.ServeMux, path string) {
	inner := http.NewServeMux()
	a.Passkey.MountRoutes(inner, path)
	mux.Handle(path, a.withHostCookies(scrubErrors(a.enrollmentGate(path, inner))))
}

func (a *Auth) enrollmentGate(path string, next http.Handler) http.Handler {
	begin := path + "passkey/registerBegin"
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, enrollBodyLimit)
		if r.URL.Path != begin {
			next.ServeHTTP(w, r)
			return
		}
		raw, err := io.ReadAll(io.LimitReader(r.Body, enrollBodyLimit))
		if err != nil {
			refuseEnrollment(w)
			return
		}
		var body struct {
			Username string `json:"username"`
		}
		_ = json.Unmarshal(raw, &body)
		ck, cerr := r.Cookie(a.enrollCookieName)
		if cerr != nil || !a.Users.enrollmentBoundTo(r.Context(), strings.TrimSpace(body.Username), ck.Value) {
			refuseEnrollment(w)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(raw))
		next.ServeHTTP(w, r)
	})
}

// refuseEnrollment's body is replaced by scrubErrors like every other refusal, so the gate adds no oracle for who holds a grant.
func refuseEnrollment(w http.ResponseWriter) {
	w.WriteHeader(http.StatusBadRequest)
}

// ceremonyFailed is every ceremony refusal's body: the library writes its raw error chain (storage keys, request ids, "no credentials" vs "not found") to anonymous callers.
const ceremonyFailed = "passkey request failed"

// scrubErrors buffers the ceremony's response and swaps any non-2xx body for ceremonyFailed.
func scrubErrors(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sw := &scrubWriter{ResponseWriter: w}
		next.ServeHTTP(sw, r)
		if sw.status == 0 {
			sw.status = http.StatusOK
		}
		if sw.status < 300 {
			w.WriteHeader(sw.status)
			_, _ = w.Write(sw.buf.Bytes())
			return
		}
		// Set-Cookie goes too: the library deletes the ceremony cookie only for an existing account, which would be the same oracle in a header.
		w.Header().Del("Set-Cookie")
		w.Header().Del("Content-Length")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(sw.status)
		_, _ = w.Write([]byte(`"` + ceremonyFailed + `"` + "\n"))
	})
}

type scrubWriter struct {
	http.ResponseWriter
	status int
	buf    bytes.Buffer
}

func (w *scrubWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
}

func (w *scrubWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.buf.Write(b) //nolint:wrapcheck
}
