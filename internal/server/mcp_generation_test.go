package server_test

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/jtarchie/topbanana/auth"
	"github.com/jtarchie/topbanana/internal/server"
)

// The /mcp bearer gate must refuse a token minted under an account generation
// that has since been replaced: by "sign out everywhere" (or any revoke-all),
// or by the address being deleted and re-invited.
func TestMCP_BearerRefusedAfterGenerationChanges(t *testing.T) {
	ctx := context.Background()
	const email = "gen-owner@example.com"
	var a *auth.Auth
	srv, _, _ := buildMCPTestServer(t, minioStore(t), freshSlug(t), email, func(d *server.Deps) { a = d.Auth })

	mint := func() string {
		t.Helper()
		gen, err := a.Generation(ctx, email)
		if err != nil {
			t.Fatalf("Generation: %v", err)
		}
		token, err := auth.MintMCPToken(mcpTestSecret, email, gen, "", auth.MCPTokenTTL)
		if err != nil {
			t.Fatalf("mint: %v", err)
		}
		return token
	}
	status := func(token string) int {
		t.Helper()
		body := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"0"}}}`
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/mcp", strings.NewReader(body))
		if err != nil {
			t.Fatalf("request: %v", err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST /mcp: %v", err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}

	_, err := a.Users.CreateFromInvite(ctx, auth.Invite{Email: email, Role: auth.RoleAdmin})
	if err != nil {
		t.Fatalf("CreateFromInvite: %v", err)
	}
	beforeRevoke := mint()
	if got := status(beforeRevoke); got == http.StatusUnauthorized {
		t.Fatal("a current token was refused")
	}
	err = a.Sessions.RevokeAllForUser(ctx, email)
	if err != nil {
		t.Fatalf("RevokeAllForUser: %v", err)
	}
	if got := status(beforeRevoke); got != http.StatusUnauthorized {
		t.Fatalf("token from before sign-out-everywhere = %d, want 401", got)
	}

	beforeDelete := mint()
	err = a.Users.Delete(ctx, email)
	if err != nil {
		t.Fatalf("Delete: %v", err)
	}
	_, err = a.Users.CreateFromInvite(ctx, auth.Invite{Email: email, Role: auth.RoleAdmin})
	if err != nil {
		t.Fatalf("re-invite: %v", err)
	}
	if got := status(beforeDelete); got != http.StatusUnauthorized {
		t.Fatalf("deleted account's token on the re-invited account = %d, want 401", got)
	}
}

// Audit: an upload ticket minted before "sign out everywhere" still stored an asset afterwards.
func TestUploadTicket_RefusedAfterGenerationChanges(t *testing.T) {
	ctx := context.Background()
	const email = "ticket-owner@example.com"
	slug := freshSlug(t)
	var a *auth.Auth
	srv, _, _ := buildMCPTestServer(t, minioStore(t), slug, email, func(d *server.Deps) { a = d.Auth })
	_, err := a.Users.CreateFromInvite(ctx, auth.Invite{Email: email, Role: auth.RoleAdmin})
	if err != nil {
		t.Fatalf("CreateFromInvite: %v", err)
	}
	mint := func() string {
		t.Helper()
		gen, err := a.Generation(ctx, email)
		if err != nil {
			t.Fatalf("Generation: %v", err)
		}
		token, err := auth.MintUploadTicket(mcpTestSecret, email, slug, gen, auth.UploadTicketTTL, 1<<20)
		if err != nil {
			t.Fatalf("mint: %v", err)
		}
		return token
	}
	upload := func(token string) int {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/upload/ticket/"+token+"?filename=post.txt", strings.NewReader("hello"))
		if err != nil {
			t.Fatalf("request: %v", err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST upload: %v", err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}

	if got := upload(mint()); got != http.StatusOK {
		t.Fatalf("current ticket = %d, want 200", got)
	}
	before := mint()
	err = a.Sessions.RevokeAllForUser(ctx, email)
	if err != nil {
		t.Fatalf("RevokeAllForUser: %v", err)
	}
	if got := upload(before); got == http.StatusOK {
		t.Fatal("a ticket from before sign-out-everywhere still uploaded")
	}
}
