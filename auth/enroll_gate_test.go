package auth

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-webauthn/webauthn/webauthn"
)

func gatedBegin(t *testing.T, mux *http.ServeMux, username string, ck *http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/auth/passkey/registerBegin", strings.NewReader(`{"username":"`+username+`"}`))
	req.Header.Set("Content-Type", "application/json")
	if ck != nil {
		req.AddCookie(ck)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

// Audit: while a victim's window is open, a cookie-less client that knows the address ran registerBegin/registerFinish and bound its own authenticator.
func TestEnrollmentGate_GrantIsBoundToOpeningBrowser(t *testing.T) {
	t.Parallel()
	a, _, probe := enrollRig(t)
	mux := http.NewServeMux()
	a.MountRoutes(mux, "/auth/")

	noGrant := gatedBegin(t, mux, probe, nil)

	rec := httptest.NewRecorder()
	err := a.SetEnrollmentCookie(rec, httptest.NewRequest(http.MethodPost, "/account/passkeys/enroll", nil), probe)
	if err != nil {
		t.Fatalf("SetEnrollmentCookie: %v", err)
	}
	var mine *http.Cookie
	for _, ck := range rec.Result().Cookies() {
		if ck.Name == a.enrollCookieName {
			mine = ck
		}
	}
	if mine == nil || !mine.HttpOnly || mine.SameSite != http.SameSiteStrictMode {
		t.Fatalf("enroll cookie missing or weak: %+v", mine)
	}

	attacker := gatedBegin(t, mux, probe, nil)
	if attacker.Code == http.StatusOK {
		t.Fatalf("cookie-less registerBegin passed during an open window: %s", attacker.Body.String())
	}
	if attacker.Body.String() != noGrant.Body.String() {
		t.Errorf("refusal reveals an open window:\n open: %s\n none: %s", attacker.Body.String(), noGrant.Body.String())
	}
	if rec := gatedBegin(t, mux, probe, &http.Cookie{Name: mine.Name, Value: "guess"}); rec.Code == http.StatusOK {
		t.Errorf("a guessed secret passed: %s", rec.Body.String())
	}
	if rec := gatedBegin(t, mux, probe, mine); rec.Code != http.StatusOK {
		t.Fatalf("opening browser refused: %d %s", rec.Code, rec.Body.String())
	}
}

// Audit: revoking an invite left the grant its link had opened live for the rest of the TTL.
func TestEnrollmentGate_RevokeInviteClosesGrant(t *testing.T) {
	t.Parallel()
	a, _, probe := enrollRig(t)
	ctx := context.Background()
	mux := http.NewServeMux()
	a.MountRoutes(mux, "/auth/")

	inv, err := a.Invites.Issue(ctx, probe, RoleAdmin, nil, DefaultInviteTTL)
	if err != nil {
		t.Fatalf("issue: %v", err)
	}
	rec := httptest.NewRecorder()
	err = a.SetEnrollmentCookie(rec, httptest.NewRequest(http.MethodGet, "/register", nil), probe)
	if err != nil {
		t.Fatalf("grant: %v", err)
	}
	ck := rec.Result().Cookies()[0]

	err = a.RevokeInvite(ctx, inv.Token)
	if err != nil {
		t.Fatalf("RevokeInvite: %v", err)
	}
	if rec := gatedBegin(t, mux, probe, ck); rec.Code == http.StatusOK {
		t.Fatalf("registerBegin passed after the invite was revoked: %s", rec.Body.String())
	}
}

// registerFinish skips Create, so a ceremony begun before the revoke must still be refused at Update.
func TestEnrollmentGate_FinishAfterRevokeRefused(t *testing.T) {
	t.Parallel()
	a, _, probe := enrollRig(t)
	ctx := context.Background()
	_, err := a.Users.OpenEnrollment(ctx, probe)
	if err != nil {
		t.Fatalf("grant: %v", err)
	}
	user, err := a.Users.Load(ctx, probe)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	err = a.Users.CloseEnrollment(ctx, probe)
	if err != nil {
		t.Fatalf("close: %v", err)
	}
	user.PutCredential(webauthn.Credential{ID: []byte("attacker-cred")})
	err = a.Users.Update(user)
	if err == nil {
		t.Fatal("a new credential was saved after the grant was closed")
	}
	after, _ := a.Users.Load(ctx, probe)
	if len(after.Credentials) != 0 {
		t.Fatalf("credential persisted: %d", len(after.Credentials))
	}
}

// Audit: the ceremony mux wrote raw storage errors and told "no such account" apart from "account with no passkey" to anonymous callers.
func TestCeremonyErrorsAreScrubbed(t *testing.T) {
	t.Parallel()
	a, _, probe := enrollRig(t)
	mux := http.NewServeMux()
	a.MountRoutes(mux, "/auth/")
	login := func(username string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/auth/passkey/loginBegin", strings.NewReader(`{"username":"`+username+`"}`))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}
	pending := login(probe)
	unknown := login("nobody+" + freshSuffix() + "@example.com")
	traversal := login(`../../x\u0000y`)
	for _, rec := range []*httptest.ResponseRecorder{pending, unknown, traversal} {
		if rec.Code == http.StatusOK {
			t.Fatalf("loginBegin succeeded for an account with no passkey: %s", rec.Body.String())
		}
		if rec.Header().Get("Set-Cookie") != unknown.Header().Get("Set-Cookie") {
			t.Errorf("Set-Cookie differs by account state: %q vs %q", rec.Header().Get("Set-Cookie"), unknown.Header().Get("Set-Cookie"))
		}
		if rec.Body.String() != unknown.Body.String() {
			t.Errorf("bodies differ by account state:\n %s\n %s", rec.Body.String(), unknown.Body.String())
		}
		if strings.Contains(rec.Body.String(), "_auth") || strings.Contains(rec.Body.String(), "user") {
			t.Errorf("raw error leaked: %s", rec.Body.String())
		}
	}
}

// countingBody is a 1 MiB body of JSON whitespace that records how much a handler pulled.
type countingBody struct{ n int64 }

func (b *countingBody) Read(p []byte) (int, error) {
	if b.n >= 1<<20 {
		return 0, io.EOF
	}
	p = p[:min(int64(len(p)), 1<<20-b.n)]
	for i := range p {
		p[i] = ' '
	}
	b.n += int64(len(p))
	return len(p), nil
}

func (b *countingBody) Close() error { return nil }

// Audit: an anonymous 32 MiB POST to loginBegin was read in full while registerBegin stopped at the gate's cap.
func TestCeremonyRoutesCapTheBody(t *testing.T) {
	t.Parallel()
	a, _, _ := enrollRig(t)
	mux := http.NewServeMux()
	a.MountRoutes(mux, "/auth/")

	for _, route := range []string{"loginBegin", "loginFinish", "registerBegin", "registerFinish"} {
		body := &countingBody{}
		req := httptest.NewRequest(http.MethodPost, "/auth/passkey/"+route, nil)
		req.Body = body
		req.ContentLength = -1
		req.Header.Set("Content-Type", "application/json")
		mux.ServeHTTP(httptest.NewRecorder(), req)
		if body.n > 2*enrollBodyLimit {
			t.Errorf("%s read %d bytes of a 1 MiB anonymous body, want at most ~%d", route, body.n, enrollBodyLimit)
		}
	}
}
