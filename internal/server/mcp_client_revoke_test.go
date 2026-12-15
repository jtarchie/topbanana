package server_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"html"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/jtarchie/topbanana/auth"
	"github.com/jtarchie/topbanana/internal/server"
)

type revokeRig struct {
	t   *testing.T
	srv *httptest.Server
	a   *auth.Auth
}

// do sends one request without following redirects and returns status, Location and body.
func (r revokeRig) do(method, path, contentType, body, session string, hdr map[string]string) (int, string, string) {
	r.t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), method, r.srv.URL+path, strings.NewReader(body))
	if err != nil {
		r.t.Fatalf("request: %v", err)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if session != "" {
		req.AddCookie(&http.Cookie{Name: r.a.SessionCookieName(), Value: session})
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		r.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header.Get("Location"), string(raw)
}

var sameOriginHdr = map[string]string{"Sec-Fetch-Site": "same-origin"}

// connect runs registration, consent and the code exchange over HTTP, as a real MCP client does.
func (r revokeRig) connect(email string) (clientID, accessToken string) {
	r.t.Helper()
	_, _, body := r.do(http.MethodPost, "/oauth/register", "application/json", `{"redirect_uris":["https://cb.example/done"]}`, "", nil)
	var reg struct {
		ClientID string `json:"client_id"`
	}
	err := json.Unmarshal([]byte(body), &reg)
	if err != nil || reg.ClientID == "" {
		r.t.Fatalf("register: %v %s", err, body)
	}
	session, err := r.a.InjectTestSession(context.Background(), email, auth.RoleAdmin)
	if err != nil {
		r.t.Fatalf("session: %v", err)
	}
	verifier := "revoke-verifier-0123456789-0123456789-0123"
	sum := sha256.Sum256([]byte(verifier))
	query := url.Values{
		"response_type": {"code"}, "code_challenge_method": {"S256"},
		"code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])},
		"client_id":      {reg.ClientID}, "redirect_uri": {"https://cb.example/done"},
	}.Encode()
	_, _, page := r.do(http.MethodGet, "/oauth/authorize?"+query, "", "", session, nil)
	approval := url.Values{}
	for _, m := range regexp.MustCompile(`name="([^"]+)" value="([^"]*)"`).FindAllStringSubmatch(page, -1) {
		approval.Set(m[1], html.UnescapeString(m[2]))
	}
	status, location, _ := r.do(http.MethodPost, "/oauth/authorize", "application/x-www-form-urlencoded", approval.Encode(), session, sameOriginHdr)
	loc, err := url.Parse(location)
	if err != nil || loc.Query().Get("code") == "" {
		r.t.Fatalf("no code: %d %q", status, location)
	}
	_, _, body = r.do(http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded", url.Values{
		"grant_type": {"authorization_code"}, "code": {loc.Query().Get("code")}, "client_id": {reg.ClientID},
		"redirect_uri": {"https://cb.example/done"}, "code_verifier": {verifier},
	}.Encode(), "", nil)
	var tok struct {
		AccessToken string `json:"access_token"`
	}
	err = json.Unmarshal([]byte(body), &tok)
	if err != nil || tok.AccessToken == "" {
		r.t.Fatalf("token: %v %s", err, body)
	}
	return reg.ClientID, tok.AccessToken
}

// Audit: after an admin revoked an MCP client, the access token it already held still ran create_site.
func TestMCP_BearerRefusedAfterClientRevoked(t *testing.T) {
	const email = "revoke-owner@example.com"
	rig := revokeRig{t: t}
	rig.srv, _, _ = buildMCPTestServer(t, minioStore(t), freshSlug(t), email, func(d *server.Deps) { rig.a = d.Auth })
	clientID, token := rig.connect(email)
	mcpStatus := func() int {
		t.Helper()
		status, _, _ := rig.do(http.MethodPost, "/mcp", "application/json",
			`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"0"}}}`,
			"", map[string]string{"Authorization": "Bearer " + token, "Accept": "application/json, text/event-stream"})
		return status
	}
	if got := mcpStatus(); got == http.StatusUnauthorized {
		t.Fatal("a current token was refused")
	}

	admin, err := rig.a.InjectTestSession(context.Background(), "super@example.com", auth.RoleSuperAdmin)
	if err != nil {
		t.Fatalf("admin session: %v", err)
	}
	status, _, body := rig.do(http.MethodPost, "/admin/mcp-clients/"+clientID+"/revoke", "", "", admin, sameOriginHdr)
	if status != http.StatusSeeOther {
		t.Fatalf("revoke = %d %s", status, body)
	}
	if got := mcpStatus(); got != http.StatusUnauthorized {
		t.Fatalf("token of a revoked client = %d, want 401", got)
	}
}
