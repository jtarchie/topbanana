package auth

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
)

// enrollBodyLimit caps the registerBegin body the gate buffers; the library only wants {"username": "..."}.
const enrollBodyLimit = 4 << 10

// SetEnrollmentCookie opens a grant for email and hands its secret to this browser only; registerBegin from anywhere else is refused.
func (a *Auth) SetEnrollmentCookie(w http.ResponseWriter, r *http.Request, email string) error {
	secret, err := a.Users.OpenEnrollment(r.Context(), email)
	if err != nil {
		return err
	}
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
	mux.Handle(path, a.withHostCookies(a.enrollmentGate(path, inner)))
}

func (a *Auth) enrollmentGate(path string, next http.Handler) http.Handler {
	begin := path + "passkey/registerBegin"
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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

// refuseEnrollment answers exactly as Create's refusal does, so the gate adds no oracle for who holds a grant.
func refuseEnrollment(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	_ = json.NewEncoder(w).Encode("can't create user: " + ErrEnrollmentNotAllowed.Error())
}
