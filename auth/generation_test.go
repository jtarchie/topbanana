package auth

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jtarchie/topbanana/auth/blob"
)

func generationRig(t *testing.T) (*Auth, string) {
	t.Helper()
	a, err := New(Config{
		Blobs:           blob.NewMemory(),
		Domain:          "localhost",
		SuperAdminEmail: "super+" + freshSuffix() + "@example.com",
		InsecureCookies: true,
	})
	if err != nil {
		t.Fatalf("auth.New: %v", err)
	}
	t.Cleanup(func() { _ = a.Close() })
	email := "gen+" + freshSuffix() + "@example.com"
	_, err = a.Users.CreateFromInvite(context.Background(), Invite{Email: email, Role: RoleAdmin})
	if err != nil {
		t.Fatalf("CreateFromInvite: %v", err)
	}
	return a, email
}

func mintFor(t *testing.T, a *Auth, email string) string {
	t.Helper()
	gen, err := a.Generation(context.Background(), email)
	if err != nil {
		t.Fatalf("Generation: %v", err)
	}
	token, err := MintMCPToken(testMCPSecret, email, gen, "", time.Hour)
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	return token
}

// A token minted for a deleted account must not act for a later account that
// happens to share the address.
func TestMCPVerifier_RejectsTokenFromDeletedAccount(t *testing.T) {
	a, email := generationRig(t)
	ctx := context.Background()
	token := mintFor(t, a, email)
	verify := a.MCPVerifier(testMCPSecret)

	_, err := verify(ctx, token, nil)
	if err != nil {
		t.Fatalf("fresh token refused: %v", err)
	}

	err = a.Users.Delete(ctx, email)
	if err != nil {
		t.Fatalf("Delete: %v", err)
	}
	_, err = a.Users.CreateFromInvite(ctx, Invite{Email: email, Role: RoleAdmin})
	if err != nil {
		t.Fatalf("re-invite: %v", err)
	}
	_, err = verify(ctx, token, nil)
	if err == nil {
		t.Fatal("the deleted account's token acted on the re-invited account")
	}
}

// Signing out everywhere ends every MCP credential, not just browser sessions.
func TestMCPVerifier_RevokeAllEndsAccessTokens(t *testing.T) {
	a, email := generationRig(t)
	ctx := context.Background()
	token := mintFor(t, a, email)

	err := a.Sessions.RevokeAllForUser(ctx, email)
	if err != nil {
		t.Fatalf("RevokeAllForUser: %v", err)
	}
	_, err = a.MCPVerifier(testMCPSecret)(ctx, token, nil)
	if err == nil {
		t.Fatal("an access token minted before 'sign out everywhere' still verified")
	}
	_, err = a.MCPVerifier(testMCPSecret)(ctx, mintFor(t, a, email), nil)
	if err != nil {
		t.Fatalf("a token minted after the revoke was refused: %v", err)
	}
}

// The admin revoke accepts any address; one with no record is not an error.
func TestRevokeAll_UnknownUserIsNotAnError(t *testing.T) {
	a, _ := generationRig(t)
	err := a.Sessions.RevokeAllForUser(context.Background(), "nobody+"+freshSuffix()+"@example.com")
	if err != nil {
		t.Fatalf("RevokeAllForUser(unknown) = %v", err)
	}
}

// Accounts and tokens from before generations existed both carry none, and
// must keep working: the deploy should log nobody out.
func TestMCPVerifier_LegacyEmptyGenerationStillVerifies(t *testing.T) {
	a, _ := generationRig(t)
	ctx := context.Background()
	email := "legacy+" + freshSuffix() + "@example.com"
	err := a.Users.Save(ctx, &User{Email: email, Role: RoleAdmin, Created: time.Now().UTC()})
	if err != nil {
		t.Fatalf("Save: %v", err)
	}
	token, err := MintMCPToken(testMCPSecret, email, "", "", time.Hour)
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	_, err = a.MCPVerifier(testMCPSecret)(ctx, token, nil)
	if err != nil {
		t.Fatalf("legacy token refused: %v", err)
	}
}

// The passkey library (sign-count bump on login) and every admin handler write
// back a copy read earlier. That copy must not restore a revoked generation.
func TestUpdate_DoesNotRestoreRevokedGeneration(t *testing.T) {
	a, email := generationRig(t)
	ctx := context.Background()
	stale, err := a.Users.Load(ctx, email)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	staleCopy := *stale
	err = a.Sessions.RevokeAllForUser(ctx, email)
	if err != nil {
		t.Fatalf("RevokeAllForUser: %v", err)
	}
	err = a.Users.Update(&staleCopy)
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	staleCopy = *stale
	err = a.Users.Save(ctx, &staleCopy)
	if err != nil {
		t.Fatalf("Save: %v", err)
	}
	fresh, err := a.Users.Load(ctx, email)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if fresh.Generation == stale.Generation {
		t.Fatal("a stale write-back restored the revoked generation")
	}
}

// While the account is gone the token passes here and the tools refuse it as
// an unknown caller; that is the pre-existing gate, kept so a deleted account
// reads the same as before.
func TestMCPVerifier_DeletedAccountDefersToTools(t *testing.T) {
	a, email := generationRig(t)
	ctx := context.Background()
	token := mintFor(t, a, email)
	err := a.Users.Delete(ctx, email)
	if err != nil {
		t.Fatalf("Delete: %v", err)
	}
	info, err := a.MCPVerifier(testMCPSecret)(ctx, token, nil)
	if err != nil || info.UserID != email {
		t.Fatalf("= %v, %v; want the token through for the tools to refuse", info, err)
	}
}

// A login saves a copy read before the passkey check; that copy must not undo an admin's disable.
func TestSave_DoesNotRestoreDisabled(t *testing.T) {
	a, email := generationRig(t)
	ctx := context.Background()
	stale, err := a.Users.Load(ctx, email)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	staleCopy := *stale
	err = a.Users.SetDisabled(ctx, email, true)
	if err != nil {
		t.Fatalf("SetDisabled: %v", err)
	}
	err = a.Users.Update(&staleCopy)
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	staleCopy = *stale
	err = a.Users.Save(ctx, &staleCopy)
	if err != nil {
		t.Fatalf("Save: %v", err)
	}
	fresh, err := a.Users.Load(ctx, email)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !fresh.Disabled {
		t.Fatal("a stale write-back re-enabled a disabled account")
	}
	err = a.Users.SetDisabled(ctx, email, false)
	if err != nil {
		t.Fatalf("SetDisabled(false): %v", err)
	}
	fresh, err = a.Users.Load(ctx, email)
	if err != nil || fresh.Disabled {
		t.Fatalf("re-enable did not stick: %v, %v", fresh, err)
	}
}

func TestSetDisabled_UnknownUser(t *testing.T) {
	a, _ := generationRig(t)
	err := a.Users.SetDisabled(context.Background(), "nobody+"+freshSuffix()+"@example.com", true)
	if !errors.Is(err, ErrUserNotFound) {
		t.Fatalf("SetDisabled(unknown) = %v, want ErrUserNotFound", err)
	}
}
