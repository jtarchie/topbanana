package oauth

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/labstack/echo/v5"

	"github.com/jtarchie/topbanana/auth"
	"github.com/jtarchie/topbanana/auth/blob"
)

// newOAuthTestServer builds an authorization server whose human-auth step is a
// settable stub. That is the whole point of Config.CurrentUser: this package
// never learns what a passkey is, so its tests don't need one either. The
// real-session wiring is covered by an integration test in the host app.
func newOAuthTestServer(t *testing.T) *Server {
	t.Helper()
	return newOAuthTestServerOn(t, blob.NewMemory())
}

func newOAuthTestServerOn(t *testing.T, b blob.Blobs) *Server {
	t.Helper()
	s, err := New(Config{
		Blobs:   b,
		BaseURL: "https://app.example",
		Secret:  "test-oauth-secret",
		CurrentUser: func(*echo.Context) (string, bool) {
			return currentUser.Load().(userResult).email, currentUser.Load().(userResult).ok
		},
		Generation: func(context.Context, string) (string, error) {
			g := generation.Load().(genResult)
			return g.gen, g.err
		},
		Prefix: oauthTestPrefix(t),
	})
	if err != nil {
		t.Fatalf("oauth.New: %v", err)
	}
	t.Cleanup(func() { signOut(); setGeneration("", nil) })
	return s
}

type userResult struct {
	email string
	ok    bool
}

// currentUser backs the stub above. Package-level because the handler
// signature has nowhere to thread it; the tests using it don't run in
// parallel. Seeded signed-out so a test that never calls signIn sees the
// unauthenticated path.
var currentUser = func() *atomic.Value {
	v := &atomic.Value{}
	v.Store(userResult{})
	return v
}()

type genResult struct {
	gen string
	err error
}

// generation backs Config.Generation the way currentUser backs CurrentUser.
var generation = func() *atomic.Value {
	v := &atomic.Value{}
	v.Store(genResult{})
	return v
}()

func setGeneration(gen string, err error) { generation.Store(genResult{gen: gen, err: err}) }

func signIn(email string) { currentUser.Store(userResult{email: email, ok: true}) }
func signOut()            { currentUser.Store(userResult{}) }

func registerTestClient(t *testing.T, s *Server) string {
	t.Helper()
	id, err := s.st.registerClient(context.Background(), []string{"https://cb.example/done"}, "Test Client")
	if err != nil {
		t.Fatalf("registerClient: %v", err)
	}
	return id
}

func oauthGET(t *testing.T, s *Server, handler func(*echo.Context) error, rawQuery string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/oauth/authorize?"+rawQuery, nil)
	for _, ck := range cookies {
		req.AddCookie(ck)
	}
	rec := httptest.NewRecorder()
	c := echo.New().NewContext(req, rec)
	err := handler(c)
	if err != nil {
		t.Fatalf("handler returned error: %v", err)
	}
	return rec
}

func oauthPOSTForm(t *testing.T, s *Server, handler func(*echo.Context) error, form url.Values) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(form.Encode()))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationForm)
	rec := httptest.NewRecorder()
	c := echo.New().NewContext(req, rec)
	err := handler(c)
	if err != nil {
		t.Fatalf("handler returned error: %v", err)
	}
	return rec
}

func oauthErrField(t *testing.T, body []byte) string {
	t.Helper()
	var resp map[string]any
	err := json.Unmarshal(body, &resp)
	if err != nil {
		t.Fatalf("response is not JSON: %v (%s)", err, body)
	}
	e, _ := resp["error"].(string)
	return e
}

// pkcePair returns a verifier and its S256 challenge.
func pkcePair() (verifier, challenge string) {
	verifier = "test-verifier-0123456789-0123456789-0123456789"
	sum := sha256.Sum256([]byte(verifier))
	return verifier, base64.RawURLEncoding.EncodeToString(sum[:])
}

// TestMCPTokenHandler_ErrorPaths pins the RFC 6749 error JSON for every
// rejection branch of the token endpoint — the security-critical lines of the
// whole OAuth flow, previously only covered at the state-machine level.
func TestMCPTokenHandler_ErrorPaths(t *testing.T) {
	s := newOAuthTestServer(t)
	verifier, challenge := pkcePair()
	clientID := registerTestClient(t, s)

	seedCode := func() string {
		code, err := s.st.newCode(context.Background(), "user@example.com", clientID, "https://cb.example/done", challenge, "")
		if err != nil {
			t.Fatalf("newCode: %v", err)
		}
		return code
	}

	cases := []struct {
		name    string
		form    url.Values
		wantErr string
	}{
		{
			name:    "wrong grant_type",
			form:    url.Values{"grant_type": {"client_credentials"}},
			wantErr: "unsupported_grant_type",
		},
		{
			name: "unknown code",
			form: url.Values{
				"grant_type": {"authorization_code"}, "code": {"no-such-code"},
				"client_id": {clientID}, "redirect_uri": {"https://cb.example/done"}, "code_verifier": {verifier},
			},
			wantErr: "invalid_grant",
		},
		{
			name: "client_id mismatch",
			form: url.Values{
				"grant_type": {"authorization_code"}, "code": {seedCode()},
				"client_id": {"someone-else"}, "redirect_uri": {"https://cb.example/done"}, "code_verifier": {verifier},
			},
			wantErr: "invalid_grant",
		},
		{
			name: "redirect_uri mismatch",
			form: url.Values{
				"grant_type": {"authorization_code"}, "code": {seedCode()},
				"client_id": {clientID}, "redirect_uri": {"https://evil.example/cb"}, "code_verifier": {verifier},
			},
			wantErr: "invalid_grant",
		},
		{
			name: "PKCE failure",
			form: url.Values{
				"grant_type": {"authorization_code"}, "code": {seedCode()},
				"client_id": {clientID}, "redirect_uri": {"https://cb.example/done"}, "code_verifier": {"wrong-verifier"},
			},
			wantErr: "invalid_grant",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := oauthPOSTForm(t, s, s.tokenHandler, tc.form)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400", rec.Code)
			}
			if got := oauthErrField(t, rec.Body.Bytes()); got != tc.wantErr {
				t.Errorf("error = %q, want %q", got, tc.wantErr)
			}
		})
	}
}

// TestMCPTokenHandler_SuccessAndReplay drives the happy path — a correct
// exchange returns a Bearer token the MCP verifier accepts — and then asserts
// the code cannot be replayed, even with otherwise-valid parameters.
func TestMCPTokenHandler_SuccessAndReplay(t *testing.T) {
	s := newOAuthTestServer(t)
	verifier, challenge := pkcePair()
	clientID := registerTestClient(t, s)
	code, err := s.st.newCode(context.Background(), "user@example.com", clientID, "https://cb.example/done", challenge, "")
	if err != nil {
		t.Fatalf("newCode: %v", err)
	}

	form := url.Values{
		"grant_type": {"authorization_code"}, "code": {code},
		"client_id": {clientID}, "redirect_uri": {"https://cb.example/done"}, "code_verifier": {verifier},
	}
	rec := oauthPOSTForm(t, s, s.tokenHandler, form)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (%s)", rec.Code, rec.Body.String())
	}
	var resp struct {
		AccessToken string `json:"access_token"`
		TokenType   string `json:"token_type"`
		ExpiresIn   int    `json:"expires_in"`
	}
	err = json.Unmarshal(rec.Body.Bytes(), &resp)
	if err != nil {
		t.Fatalf("decode token response: %v", err)
	}
	if resp.TokenType != "Bearer" || resp.AccessToken == "" || resp.ExpiresIn <= 0 {
		t.Fatalf("token response incomplete: %+v", resp)
	}

	// The minted token must verify with the same secret and carry the email.
	info, err := auth.MCPTokenVerifier(s.cfg.Secret)(context.Background(), resp.AccessToken, nil)
	if err != nil {
		t.Fatalf("minted token failed verification: %v", err)
	}
	if info.UserID != "user@example.com" {
		t.Fatalf("token subject = %q, want user@example.com", info.UserID)
	}

	// Replay: the code was consumed; an identical second exchange must fail.
	rec = oauthPOSTForm(t, s, s.tokenHandler, form)
	if rec.Code != http.StatusBadRequest || oauthErrField(t, rec.Body.Bytes()) != "invalid_grant" {
		t.Fatalf("code replay: status=%d body=%s, want 400 invalid_grant", rec.Code, rec.Body.String())
	}
}

// TestMCPAuthorizeHandler_Rejections covers the authorize endpoint's guard
// rails, most importantly that a redirect_uri outside the client's registered
// set is refused — the open-redirect line that dynamic client registration
// leans on.
func TestMCPAuthorizeHandler_Rejections(t *testing.T) {
	s := newOAuthTestServer(t)
	_, challenge := pkcePair()
	clientID := registerTestClient(t, s)

	base := url.Values{
		"response_type": {"code"}, "code_challenge_method": {"S256"},
		"code_challenge": {challenge}, "client_id": {clientID},
		"redirect_uri": {"https://cb.example/done"},
	}
	mutate := func(k, v string) string {
		q := url.Values{}
		for key, vals := range base {
			q[key] = vals
		}
		q.Set(k, v)
		return q.Encode()
	}

	cases := []struct {
		name     string
		rawQuery string
		wantBody string
	}{
		{"wrong response_type", mutate("response_type", "token"), "unsupported response_type"},
		{"plain challenge method", mutate("code_challenge_method", "plain"), "must be S256"},
		{"missing challenge", mutate("code_challenge", ""), "code_challenge is required"},
		{"unknown client", mutate("client_id", "nope"), "unknown client_id"},
		{"unregistered redirect_uri", mutate("redirect_uri", "https://evil.example/cb"), "not registered"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := oauthGET(t, s, s.authorizeHandler, tc.rawQuery)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400 (%s)", rec.Code, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), tc.wantBody) {
				t.Errorf("body %q does not mention %q", rec.Body.String(), tc.wantBody)
			}
		})
	}
}

// TestMCPAuthorizeHandler_SessionFlow exercises both halves of the human-auth
// step: no session cookie bounces to /login with the original URL preserved,
// and a valid passkey session issues a code that the token endpoint redeems.
func TestMCPAuthorizeHandler_SessionFlow(t *testing.T) {
	s := newOAuthTestServer(t)
	verifier, challenge := pkcePair()
	clientID := registerTestClient(t, s)
	query := url.Values{
		"response_type": {"code"}, "code_challenge_method": {"S256"},
		"code_challenge": {challenge}, "client_id": {clientID},
		"redirect_uri": {"https://cb.example/done"}, "state": {"opaque-state"},
	}.Encode()

	// Unauthenticated: bounce to /login carrying the return URL.
	rec := oauthGET(t, s, s.authorizeHandler, query)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("unauthenticated status = %d, want 303", rec.Code)
	}
	if loc := rec.Header().Get("Location"); !strings.HasPrefix(loc, "/login?return=") {
		t.Fatalf("unauthenticated redirect = %q, want /login?return=...", loc)
	}

	// Authenticated: the GET only renders consent; the approval POST mints the code.
	signIn("owner@example.com")
	rec = oauthGET(t, s, s.authorizeHandler, query)
	if rec.Code != http.StatusOK || rec.Header().Get("Location") != "" {
		t.Fatalf("authenticated GET = %d (Location %q), want 200 consent page", rec.Code, rec.Header().Get("Location"))
	}
	rec = oauthConsentPOST(t, s, consentFields(t, rec.Body.String()), nil)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("approval status = %d, want 303 (%s)", rec.Code, rec.Body.String())
	}
	dest, err := url.Parse(rec.Header().Get("Location"))
	if err != nil {
		t.Fatalf("parse redirect: %v", err)
	}
	if dest.Scheme+"://"+dest.Host+dest.Path != "https://cb.example/done" {
		t.Fatalf("redirected to %q, want the registered redirect_uri", dest.String())
	}
	if dest.Query().Get("state") != "opaque-state" {
		t.Fatalf("state not round-tripped: %q", dest.RawQuery)
	}
	code := dest.Query().Get("code")
	if code == "" {
		t.Fatal("no code in redirect")
	}

	// The issued code redeems at the token endpoint with the matching verifier.
	tokenRec := oauthPOSTForm(t, s, s.tokenHandler, url.Values{
		"grant_type": {"authorization_code"}, "code": {code},
		"client_id": {clientID}, "redirect_uri": {"https://cb.example/done"}, "code_verifier": {verifier},
	})
	if tokenRec.Code != http.StatusOK {
		t.Fatalf("token exchange after authorize = %d (%s)", tokenRec.Code, tokenRec.Body.String())
	}
}

// FuzzVerifyPKCE asserts the S256 check never panics on arbitrary inputs and
// never passes unless the challenge is exactly base64url(sha256(verifier)).
func FuzzVerifyPKCE(f *testing.F) {
	verifier, challenge := pkcePair()
	f.Add(verifier, challenge)
	f.Add("", "")
	f.Add("a", "b")
	f.Fuzz(func(t *testing.T, v, c string) {
		got := verifyPKCE(v, c)
		sum := sha256.Sum256([]byte(v))
		want := v != "" && c != "" && base64.RawURLEncoding.EncodeToString(sum[:]) == c
		if got != want {
			t.Fatalf("verifyPKCE(%q, %q) = %v, want %v", v, c, got, want)
		}
	})
}

// TestMCPRegisterHandler_RateLimited pins the cap on the unauthenticated
// registration endpoint: without it an anonymous loop writes a bucket object
// per call, forever. Burst is 5, so the sixth immediate attempt must be
// refused rather than persisted.
func TestMCPRegisterHandler_RateLimited(t *testing.T) {
	s := newOAuthTestServer(t)

	post := func() *httptest.ResponseRecorder {
		body := strings.NewReader(`{"redirect_uris":["https://cb.example/done"]}`)
		req := httptest.NewRequest(http.MethodPost, "/oauth/register", body)
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		rec := httptest.NewRecorder()
		err := s.registerHandler(echo.New().NewContext(req, rec))
		if err != nil {
			t.Fatalf("register handler: %v", err)
		}
		return rec
	}

	for i := range 5 {
		if rec := post(); rec.Code != http.StatusCreated {
			t.Fatalf("registration %d: status = %d, want 201 (%s)", i+1, rec.Code, rec.Body.String())
		}
	}
	rec := post()
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("over-burst status = %d, want 429 (%s)", rec.Code, rec.Body.String())
	}

	// The refused attempt must not have created a registration.
	keys, err := s.st.store.List(context.Background(), s.st.clientsPrefix())
	if err != nil {
		t.Fatalf("list registrations: %v", err)
	}
	if len(keys) != 5 {
		t.Fatalf("stored registrations = %d, want 5 (the 429 must not persist)", len(keys))
	}
}

// A strict client derives the resource from the metadata URL the challenge
// names and refuses a mismatch, so the two must agree (RFC 9728 §3.1, §3.3).
func TestProtectedResourceMetadata_MatchesAdvertisedURL(t *testing.T) {
	s := newOAuthTestServer(t)
	e := echo.New()
	s.Mount(e)

	advertised, err := url.Parse(s.ResourceMetadataURL())
	if err != nil {
		t.Fatal(err)
	}
	const wellKnown = "/.well-known/oauth-protected-resource"
	if !strings.HasPrefix(advertised.Path, wellKnown) {
		t.Fatalf("advertised path %q", advertised.Path)
	}
	want := "https://app.example" + strings.TrimPrefix(advertised.Path, wellKnown)

	for _, p := range []string{advertised.Path, wellKnown} {
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: %d", p, rec.Code)
		}
		var meta struct {
			Resource string `json:"resource"`
		}
		err = json.Unmarshal(rec.Body.Bytes(), &meta)
		if err != nil {
			t.Fatal(err)
		}
		if meta.Resource != want {
			t.Fatalf("GET %s: resource %q, want %q", p, meta.Resource, want)
		}
	}
}

// Go's oauth2 client presents a public client's id in a Basic header first,
// and the code is single-use, so that first form has to work.
func TestMCPTokenHandler_ClientIDInBasicHeader(t *testing.T) {
	s := newOAuthTestServer(t)
	verifier, challenge := pkcePair()
	clientID := registerTestClient(t, s)
	code, err := s.st.newCode(context.Background(), "user@example.com", clientID, "https://cb.example/done", challenge, "")
	if err != nil {
		t.Fatalf("newCode: %v", err)
	}

	form := url.Values{
		"grant_type": {"authorization_code"}, "code": {code},
		"redirect_uri": {"https://cb.example/done"}, "code_verifier": {verifier},
	}
	req := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth(url.QueryEscape(clientID), "")
	rec := httptest.NewRecorder()
	e := echo.New()
	s.Mount(e)
	e.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (%s)", rec.Code, rec.Body.String())
	}
}

// consentFields pulls the hidden inputs off the consent page, i.e. exactly what the Allow button submits.
func consentFields(t *testing.T, page string) url.Values {
	t.Helper()
	form := url.Values{}
	for _, m := range regexp.MustCompile(`name="([^"]+)" value="([^"]*)"`).FindAllStringSubmatch(page, -1) {
		form.Set(m[1], html.UnescapeString(m[2]))
	}
	if form.Get("consent") == "" {
		t.Fatalf("consent page carries no consent token:\n%s", page)
	}
	return form
}

func oauthConsentPOST(t *testing.T, s *Server, form url.Values, hdr map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/oauth/authorize", strings.NewReader(form.Encode()))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationForm)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	err := s.consentHandler(echo.New().NewContext(req, rec))
	if err != nil {
		t.Fatalf("consent handler: %v", err)
	}
	return rec
}

// The audit's attack: a cross-site navigation to /oauth/authorize with the victim's Lax cookie must not yield a code, and neither may a forged approval.
func TestMCPAuthorize_NoCodeWithoutConsent(t *testing.T) {
	s := newOAuthTestServer(t)
	_, challenge := pkcePair()
	clientID := registerTestClient(t, s)
	query := url.Values{
		"response_type": {"code"}, "code_challenge_method": {"S256"},
		"code_challenge": {challenge}, "client_id": {clientID},
		"redirect_uri": {"https://cb.example/done"},
	}
	signIn("victim@example.com")

	rec := oauthGET(t, s, s.authorizeHandler, query.Encode())
	if strings.Contains(rec.Header().Get("Location"), "code=") {
		t.Fatalf("GET minted a code: %s", rec.Header().Get("Location"))
	}
	if csp := rec.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "frame-ancestors 'none'") {
		t.Errorf("consent page is frameable (CSP %q); a sibling could clickjack Allow", csp)
	}
	good := consentFields(t, rec.Body.String())

	// Attacker auto-submits the approval without the page's token.
	if rec := oauthConsentPOST(t, s, query, nil); rec.Code != http.StatusForbidden {
		t.Errorf("approval without token = %d, want 403", rec.Code)
	}
	// Token for another challenge does not transfer to the attacker's.
	swapped := url.Values{}
	for k, v := range good {
		swapped[k] = v
	}
	swapped.Set("code_challenge", "attacker-chosen-challenge")
	if rec := oauthConsentPOST(t, s, swapped, nil); rec.Code != http.StatusForbidden {
		t.Errorf("token replayed onto another challenge = %d, want 403", rec.Code)
	}
	if rec := oauthConsentPOST(t, s, good, map[string]string{"Origin": "https://evil.app.example"}); rec.Code != http.StatusForbidden {
		t.Errorf("approval from a sibling origin = %d, want 403", rec.Code)
	}
	if rec := oauthConsentPOST(t, s, good, map[string]string{"Origin": "https://app.example", "Sec-Fetch-Site": "same-origin"}); rec.Code != http.StatusSeeOther {
		t.Errorf("genuine approval = %d, want 303 (%s)", rec.Code, rec.Body.String())
	}
}

// Audit: an anonymous 60 MB registration returned 201 and was stored verbatim.
func TestMCPRegisterHandler_BoundsTheMetadata(t *testing.T) {
	s := newOAuthTestServer(t)
	e := echo.New()
	s.Mount(e)
	post := func(name, uri string) int {
		body, _ := json.Marshal(map[string]any{"redirect_uris": []string{uri}, "client_name": name})
		req := httptest.NewRequest(http.MethodPost, "/oauth/register", strings.NewReader(string(body)))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		return rec.Code
	}
	if code := post(strings.Repeat("n", 1<<20), "https://cb.example/done"); code == http.StatusCreated {
		t.Errorf("1 MiB body registered")
	}
	if code := post(strings.Repeat("n", 1000), "https://cb.example/done"); code != http.StatusBadRequest {
		t.Errorf("1000-byte client_name = %d, want 400", code)
	}
	if code := post("ok", "https://cb.example/"+strings.Repeat("p", 4000)); code != http.StatusBadRequest {
		t.Errorf("4 KB redirect_uri = %d, want 400", code)
	}
	keys, err := s.st.store.List(context.Background(), s.st.clientsPrefix())
	if err != nil {
		t.Fatalf("list registrations: %v", err)
	}
	if len(keys) != 0 {
		t.Fatalf("stored %d oversized registrations, want 0", len(keys))
	}
	if code := post("Claude Code", "http://localhost:5555/callback"); code != http.StatusCreated {
		t.Fatalf("ordinary registration = %d, want 201", code)
	}
}

// Audit: a 60 MB multipart body to /oauth/token was parsed in full, spooling to a temp file.
func TestMCPTokenHandler_OnlySmallFormBodies(t *testing.T) {
	s := newOAuthTestServer(t)
	e := echo.New()
	s.Mount(e)
	verifier, challenge := pkcePair()
	clientID := registerTestClient(t, s)
	validForm := func() url.Values {
		code, err := s.st.newCode(context.Background(), "user@example.com", clientID, "https://cb.example/done", challenge, "")
		if err != nil {
			t.Fatalf("newCode: %v", err)
		}
		return url.Values{
			"grant_type": {"authorization_code"}, "code": {code},
			"client_id": {clientID}, "redirect_uri": {"https://cb.example/done"}, "code_verifier": {verifier},
		}
	}
	post := func(body, contentType string) int {
		req := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(body))
		req.Header.Set(echo.HeaderContentType, contentType)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		return rec.Code
	}

	var mp strings.Builder
	w := multipart.NewWriter(&mp)
	for k, v := range validForm() {
		_ = w.WriteField(k, v[0])
	}
	_ = w.Close()
	if code := post(mp.String(), w.FormDataContentType()); code == http.StatusOK {
		t.Errorf("multipart token request was honoured")
	}

	padded := validForm()
	padded.Set("pad", strings.Repeat("x", 1<<20))
	if code := post(padded.Encode(), echo.MIMEApplicationForm); code == http.StatusOK {
		t.Errorf("1 MiB token request was honoured")
	}

	if code := post(validForm().Encode(), "application/x-www-form-urlencoded; charset=utf-8"); code != http.StatusOK {
		t.Errorf("ordinary token request with a charset = %d, want 200", code)
	}
}

// Audit: a code minted before sign-out-everywhere redeemed afterwards for live tokens.
func TestMCPAuthCode_RefusedAfterGenerationRotates(t *testing.T) {
	s := newOAuthTestServer(t)
	verifier, challenge := pkcePair()
	clientID := registerTestClient(t, s)
	query := url.Values{
		"response_type": {"code"}, "code_challenge_method": {"S256"},
		"code_challenge": {challenge}, "client_id": {clientID},
		"redirect_uri": {"https://cb.example/done"},
	}
	mint := func() string {
		signIn("user@example.com")
		fields := consentFields(t, oauthGET(t, s, s.authorizeHandler, query.Encode()).Body.String())
		rec := oauthConsentPOST(t, s, fields, map[string]string{"Origin": "https://app.example", "Sec-Fetch-Site": "same-origin"})
		loc, err := url.Parse(rec.Header().Get("Location"))
		if err != nil || loc.Query().Get("code") == "" {
			t.Fatalf("consent gave no code: %d %s", rec.Code, rec.Header().Get("Location"))
		}
		return loc.Query().Get("code")
	}
	redeem := func(code string) int {
		return oauthPOSTForm(t, s, s.tokenHandler, url.Values{
			"grant_type": {"authorization_code"}, "code": {code},
			"client_id": {clientID}, "redirect_uri": {"https://cb.example/done"}, "code_verifier": {verifier},
		}).Code
	}

	setGeneration("gen-1", nil)
	if got := redeem(mint()); got != http.StatusOK {
		t.Fatalf("same-generation redemption = %d, want 200", got)
	}
	code := mint()
	setGeneration("gen-2", nil)
	if got := redeem(code); got != http.StatusBadRequest {
		t.Fatalf("redemption after the generation rotated = %d, want 400", got)
	}
}

// Audit: every address got its own burst, so one IPv6 /64 meant unlimited registrations.
func TestMCPRegisterHandler_RateLimitsAnIPv6Prefix(t *testing.T) {
	s := newOAuthTestServer(t)
	e := echo.New()
	s.Mount(e)
	post := func(remote string) int {
		req := httptest.NewRequest(http.MethodPost, "/oauth/register", strings.NewReader(`{"redirect_uris":["https://cb.example/done"]}`))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		req.RemoteAddr = remote
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		return rec.Code
	}
	for i := 1; i <= 5; i++ {
		if code := post(fmt.Sprintf("[2001:db8::%x]:4000", i)); code != http.StatusCreated {
			t.Fatalf("registration %d = %d, want 201", i, code)
		}
	}
	if code := post("[2001:db8::beef]:4000"); code != http.StatusTooManyRequests {
		t.Errorf("sixth address in the same /64 = %d, want 429", code)
	}
	if code := post("[2001:db8:0:1::1]:4000"); code != http.StatusCreated {
		t.Errorf("another /64 = %d, want 201", code)
	}
	if code := post("192.0.2.7:4000"); code != http.StatusCreated {
		t.Errorf("an IPv4 client = %d, want 201", code)
	}
}
