package server_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"html"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/jtarchie/topbanana/auth"
	"github.com/jtarchie/topbanana/internal/server"
)

// Audit: after an admin revoked an MCP client, the access token it already held still ran create_site.
func TestMCP_BearerRefusedAfterClientRevoked(t *testing.T) {
	ctx := context.Background()
	const email = "revoke-owner@example.com"
	var a *auth.Auth
	srv, _, _ := buildMCPTestServer(t, minioStore(t), freshSlug(t), email, func(d *server.Deps) { a = d.Auth })
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	do := func(method, path, contentType, body, cookie string, hdr map[string]string) (*http.Response, string) {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, method, srv.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatalf("request: %v", err)
		}
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		if cookie != "" {
			req.AddCookie(&http.Cookie{Name: a.SessionCookieName(), Value: cookie})
		}
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		raw, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp, string(raw)
	}
	sameOrigin := map[string]string{"Sec-Fetch-Site": "same-origin"}

	_, body := do(http.MethodPost, "/oauth/register", "application/json", `{"redirect_uris":["https://cb.example/done"]}`, "", nil)
	var reg struct {
		ClientID string `json:"client_id"`
	}
	if err := json.Unmarshal([]byte(body), &reg); err != nil || reg.ClientID == "" {
		t.Fatalf("register: %v %s", err, body)
	}
	session, err := a.InjectTestSession(ctx, email, auth.RoleAdmin)
	if err != nil {
		t.Fatalf("session: %v", err)
	}
	verifier := "revoke-verifier-0123456789-0123456789-0123"
	sum := sha256.Sum256([]byte(verifier))
	query := url.Values{
		"response_type": {"code"}, "code_challenge_method": {"S256"},
		"code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])},
		"client_id":      {reg.ClientID}, "redirect_uri": {"https://cb.example/done"},
	}.Encode()
	_, page := do(http.MethodGet, "/oauth/authorize?"+query, "", "", session, nil)
	approval := url.Values{}
	for _, m := range regexp.MustCompile(`name="([^"]+)" value="([^"]*)"`).FindAllStringSubmatch(page, -1) {
		approval.Set(m[1], html.UnescapeString(m[2]))
	}
	resp, _ := do(http.MethodPost, "/oauth/authorize", "application/x-www-form-urlencoded", approval.Encode(), session, sameOrigin)
	loc, err := url.Parse(resp.Header.Get("Location"))
	if err != nil || loc.Query().Get("code") == "" {
		t.Fatalf("no code: %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	_, body = do(http.MethodPost, "/oauth/token", "application/x-www-form-urlencoded", url.Values{
		"grant_type": {"authorization_code"}, "code": {loc.Query().Get("code")}, "client_id": {reg.ClientID},
		"redirect_uri": {"https://cb.example/done"}, "code_verifier": {verifier},
	}.Encode(), "", nil)
	var tok struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal([]byte(body), &tok); err != nil || tok.AccessToken == "" {
		t.Fatalf("token: %v %s", err, body)
	}
	mcpStatus := func() int {
		t.Helper()
		resp, _ := do(http.MethodPost, "/mcp", "application/json",
			`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"0"}}}`,
			"", map[string]string{"Authorization": "Bearer " + tok.AccessToken, "Accept": "application/json, text/event-stream"})
		return resp.StatusCode
	}
	if got := mcpStatus(); got == http.StatusUnauthorized {
		t.Fatal("a current token was refused")
	}

	admin, err := a.InjectTestSession(ctx, "super@example.com", auth.RoleSuperAdmin)
	if err != nil {
		t.Fatalf("admin session: %v", err)
	}
	resp, body = do(http.MethodPost, "/admin/mcp-clients/"+reg.ClientID+"/revoke", "", "", admin, sameOrigin)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("revoke = %d %s", resp.StatusCode, body)
	}
	if got := mcpStatus(); got != http.StatusUnauthorized {
		t.Fatalf("token of a revoked client = %d, want 401", got)
	}
}
