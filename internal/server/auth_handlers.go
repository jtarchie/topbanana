package server

import (
	"context"
	"encoding/base64"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/labstack/echo/v5"

	"github.com/jtarchie/topbanana/auth"
)

// accountController serves identity: the unauthenticated passkey entry pages
// (login/register/logout) and the signed-in account-management surface
// (profile, sign-out-everywhere, delete account, remove passkey). Shared
// session helpers (currentSessionEmail) stay on Server.
type accountController struct{ *Server }

// registerAuthPages mounts the unauthenticated passkey entry pages on the root
// router (they can't sit behind requireUser). Called from the s.auth != nil
// block, alongside the passkey library's own /auth/* mux.
func (s *accountController) registerAuthPages(e *echo.Echo) {
	e.GET("/login", s.loginHandler)
	e.GET("/register", s.registerHandler)
	e.POST("/register/finish", s.registerFinishHandler)
	e.POST("/logout", s.logoutHandler)
}

// registerAccount mounts the signed-in account-management routes on the
// requireUser admin group.
func (s *accountController) registerAccount(g *echo.Group) {
	g.GET("/account", s.accountHandler)
	g.DELETE("/account/sessions", s.accountSignOutEverywhereHandler)
	g.POST("/account/delete", s.accountDeleteHandler)
	g.POST("/account/passkeys/delete", s.accountRemovePasskeyHandler)
	g.POST("/account/passkeys/enroll", s.accountEnrollHandler)
}

// loginData backs templates/login.html. The page itself doesn't yet know
// who the user is — the form posts to /auth/passkey/loginBegin which
// returns the challenge. Embeds Chrome so the shared brand + footer
// partials (which read .Year, .Active, …) render — without it the page
// 500s on the footer's `{{ if .Year }}`.
type loginData struct {
	Chrome
}

// registerData backs templates/register.html. Email + invite token are
// populated from the URL parameter; the page POSTs to /auth/passkey/* and
// then to /register/finish to consume the invite. Embeds Chrome for the
// same reason as loginData.
type registerData struct {
	Chrome
	Email       string
	InviteToken string
}

// accountCredential is one passkey row rendered on /account.
type accountCredential struct {
	// ID is the shortened, display-only fingerprint. RawID is the full
	// base64url credential id the remove form posts back so the handler can
	// match the exact credential (the shortened form is lossy / non-unique).
	ID      string
	RawID   string
	Created string
}

// accountData backs templates/account.html.
type accountData struct {
	Chrome
	Email       string
	Role        string
	Credentials []accountCredential
	// MCPCommand is the full `claude mcp add ...` line, prebuilt with this
	// server's public URL so the user can copy-paste verbatim. Empty when
	// MCP is disabled on this deploy (mcpSecret unset).
	//
	// The matching MCPEnabled / IsSuperAdmin flags this page reads come from
	// the embedded Chrome, which render() fills in. They used to be declared
	// here too, shadowing Chrome's copies with a second derivation of the
	// same fact — one field per fact, set in one place.
	MCPCommand string
	// MCPEndpoint is the bare `https://host/mcp` URL behind MCPCommand. The
	// connect flow is a plain streamable-HTTP MCP endpoint with OAuth
	// discovery, so a client other than Claude Code needs the URL rather than
	// the CLI line — the setup steps show one and the fallback shows the other.
	MCPEndpoint string
	// Flash / Error surface the outcome of a danger-zone POST (passkey removed,
	// or a refused self-delete) after the handler redirects back to /account.
	Flash string
	Error string
}

// loginHandler renders the email-entry form. Available unauthenticated;
// the form is self-driving via JS once the user submits.
func (s *accountController) loginHandler(c *echo.Context) error {
	return s.render(c, "login", loginData{Chrome: Chrome{Active: "login"}})
}

// registerHandler validates an invite token and materialises (or finds)
// the user record so the subsequent WebAuthn ceremony succeeds. Renders
// the enrollment page. Returns 404 for missing/used/expired invites so
// the existence of the token isn't probeable.
func (s *accountController) registerHandler(c *echo.Context) error {
	if s.auth == nil {
		return notFound()
	}
	token := strings.TrimSpace(c.QueryParam("invite"))
	if token == "" {
		return notFound()
	}
	ctx := c.Request().Context()
	inv, err := s.auth.Invites.Get(ctx, token)
	if err != nil {
		if errors.Is(err, auth.ErrInviteExpired) {
			return echo.NewHTTPError(http.StatusGone, "invite expired")
		}
		return notFound()
	}
	// Pre-create the user record so passkey.UserStore.Create can return it
	// when the browser hits /auth/passkey/registerBegin. Safe to call
	// repeatedly because CreateFromInvite is idempotent. For a recovery invite
	// the record already exists and comes back untouched.
	_, err = s.auth.Users.CreateFromInvite(ctx, *inv)
	if err != nil {
		return httpErr(http.StatusInternalServerError, "create user", err)
	}
	// Opening the enrollment window is what a valid invite actually buys: the
	// ceremony endpoints are unauthenticated, so without a grant registerBegin
	// refuses and the invite would be decorative. Granting on the GET is safe
	// because reaching here required a token that Get has just validated.
	err = s.auth.SetEnrollmentCookie(c.Response(), c.Request(), inv.Email)
	if err != nil {
		return httpErr(http.StatusInternalServerError, "grant enrollment", err)
	}
	return s.render(c, "register", registerData{
		Chrome:      Chrome{Active: "register"},
		Email:       inv.Email,
		InviteToken: inv.Token,
	})
}

// registerFinishHandler is called by the browser after the WebAuthn
// ceremony completes. It marks the invite consumed so it can't be reused.
// The session cookie was already set by the library's loginFinish-style
// handoff inside registerFinish; this is purely the invite bookkeeping.
//
// Idempotent: re-consuming an already-consumed-by-the-same-email invite
// is a no-op.
func (s *accountController) registerFinishHandler(c *echo.Context) error {
	if s.auth == nil {
		return notFound()
	}
	token := strings.TrimSpace(c.QueryParam("invite"))
	if token == "" {
		return notFound()
	}
	ctx := c.Request().Context()
	inv, err := s.auth.Invites.Get(ctx, token)
	if err != nil {
		// Already consumed or expired — treat as success so a duplicate
		// browser POST doesn't error the user out.
		if errors.Is(err, auth.ErrInviteNotFound) {
			return c.NoContent(http.StatusNoContent) //nolint:wrapcheck //nolint:wrapcheck
		}
		return notFound()
	}
	err = s.auth.Invites.Consume(ctx, token, inv.Email)
	if err != nil {
		return httpErr(http.StatusInternalServerError, "consume invite", err)
	}
	return c.NoContent(http.StatusNoContent) //nolint:wrapcheck
}

// logoutHandler clears the user-session cookie and the underlying S3
// record. Redirects to /login on success.
func (s *accountController) logoutHandler(c *echo.Context) error {
	if s.auth == nil {
		return notFound()
	}
	s.auth.Logout(c.Response(), c.Request())
	return c.Redirect(http.StatusSeeOther, "/login") //nolint:wrapcheck
}

// accountHandler renders the logged-in user's passkey list and the "add
// another" UI. Mounted under the admin group so requireUser handles the
// session lookup + disabled-user check before we get here.
func (s *accountController) accountHandler(c *echo.Context) error {
	user := userFromContext(c)
	if user == nil {
		// Defensive: requireUser should have redirected, but if a future
		// route change moves /account back outside the gate we'd rather
		// 404 than panic on a nil deref below.
		return notFound()
	}
	creds := make([]accountCredential, 0, len(user.Credentials))
	for _, cred := range user.Credentials {
		creds = append(creds, accountCredential{
			ID:    shortenCredID(cred.ID),
			RawID: base64.RawURLEncoding.EncodeToString(cred.ID),
			// The library doesn't track per-credential created-time; show
			// today's date as a placeholder until User grows the field.
			Created: time.Now().UTC().Format("2006-01-02"),
		})
	}
	mcpCmd, mcpEndpoint := "", ""
	if s.mcpSecret != "" {
		mcpEndpoint = s.adminURL(c, "/mcp")
		// --scope user, not the `claude mcp add` default of project-local:
		// Top Banana hosts your sites, not one checkout, so the connection
		// should follow you into every directory instead of needing a re-add
		// per project.
		mcpCmd = "claude mcp add --scope user --transport http topbanana " + mcpEndpoint
	}
	flash, errMsg := notice(c)
	return s.render(c, "account", accountData{
		Chrome:      Chrome{Active: "account"},
		Email:       user.Email,
		Role:        string(user.Role),
		Credentials: creds,
		MCPCommand:  mcpCmd,
		MCPEndpoint: mcpEndpoint,
		Flash:       flash,
		Error:       errMsg,
	})
}

// accountSignOutEverywhereHandler revokes every session for the logged-in
// user — this device included — so a lost or stolen device loses access
// immediately. Reversible (sign back in with a passkey), so the client-side
// modal confirmation is enough; no typed confirmation server-side.
func (s *accountController) accountSignOutEverywhereHandler(c *echo.Context) error {
	if s.auth == nil {
		return notFound()
	}
	user := userFromContext(c)
	if user == nil {
		return notFound()
	}
	email := auth.NormalizeEmail(user.Email)
	ctx := c.Request().Context()
	err := s.revokeAllFor(ctx, email)
	if err != nil {
		return httpErr(http.StatusInternalServerError, "revoke sessions", err)
	}
	// RevokeAllForUser drops the server-side records (and, since the cache
	// hardening, the in-memory entries too); Logout additionally clears this
	// browser's cookie on the response so the redirect lands on a clean slate.
	s.auth.Logout(c.Response(), c.Request())
	slog.Info("account.signout_all", "email", email)
	return c.Redirect(http.StatusSeeOther, "/login") //nolint:wrapcheck
}

// accountDeleteHandler permanently deletes the logged-in user's account and
// cascade-deletes every site they own, then revokes their sessions and clears
// the cookie. Super admins are refused outright — an operator self-deleting
// (especially the last one) could leave the platform with no administrator and
// no in-app recovery path; another super admin must remove them instead.
// Requires the typed-email confirmation as the irreversible-action guard.
func (s *accountController) accountDeleteHandler(c *echo.Context) error {
	if s.auth == nil {
		return notFound()
	}
	user := userFromContext(c)
	if user == nil {
		return notFound()
	}
	email := auth.NormalizeEmail(user.Email)

	if user.Role == auth.RoleSuperAdmin {
		return c.Redirect(http.StatusSeeOther, "/account?error="+urlEscape("Super-admin accounts can't be self-deleted. Ask another operator to remove you.")) //nolint:wrapcheck
	}
	if auth.NormalizeEmail(c.FormValue("confirm")) != email {
		return echo.NewHTTPError(http.StatusBadRequest, "confirmation does not match your email")
	}

	ctx := c.Request().Context()
	// Sites first, user record last: deleting the record first would strand the
	// sites under a now-userless owner that no retry could cascade.
	apps, err := s.deleteAppsOwnedBy(ctx, email)
	if err != nil {
		return httpErr(http.StatusInternalServerError, "delete sites", err)
	}
	// Sites this user only collaborated on stay put — they belong to someone
	// else — but the grant itself must go, or re-registering this address
	// would silently restore access to them. Best-effort, like the session
	// revoke below: the sites are already gone by this point, so failing the
	// request here would leave the account alive with none of its data and
	// every retry re-running the same sweep. The residual grant is logged loud
	// enough to be swept by hand.
	shared, sweepErr := s.removeCollaboratorEverywhere(ctx, email)
	if sweepErr != nil {
		slog.Error("account.delete.share_revoke_failed", "email", email, "err", sweepErr)
	}
	revokeErr := s.revokeAllFor(ctx, email)
	if revokeErr != nil {
		// The account is going away regardless; a failed revoke just means a
		// stale cookie that the deleted user record will reject on next use.
		slog.Warn("account.delete.session_revoke_failed", "email", email, "err", revokeErr)
	}
	err = s.auth.Users.Delete(ctx, email)
	if err != nil {
		return httpErr(http.StatusInternalServerError, "delete user", err)
	}
	s.revokePendingInvitesFor(ctx, email)
	s.registry.rebuildIndexesLogging(ctx)
	s.auth.Logout(c.Response(), c.Request())

	slog.Info("account.delete", "email", email, "apps", apps, "shared_revoked", shared)
	return c.Redirect(http.StatusSeeOther, "/login?flash="+urlEscape("Account deleted")) //nolint:wrapcheck
}

// accountEnrollHandler opens the enrollment window for the signed-in user, so
// the account page's "add a passkey" button can complete the ceremony. It is
// the session-holder half of the two ways to earn a grant; the other is
// redeeming an invite.
//
// The email comes from the session, never from the request body: a parameter
// here would be the same hole the grant exists to close, letting any signed-in
// user open an enrollment window on somebody else's account.
func (s *accountController) accountEnrollHandler(c *echo.Context) error {
	if s.auth == nil {
		return notFound()
	}
	user := userFromContext(c)
	if user == nil {
		return notFound()
	}
	err := s.auth.SetEnrollmentCookie(c.Response(), c.Request(), user.Email)
	if err != nil {
		return httpErr(http.StatusInternalServerError, "grant enrollment", err)
	}
	return c.NoContent(http.StatusNoContent) //nolint:wrapcheck
}

// accountRemovePasskeyHandler unbinds one passkey from the logged-in user's
// account, identified by its full base64url credential id. Refuses to remove
// the last passkey — that would lock the user out for good (passkey-only auth,
// no password fallback). Reloads the record before mutating so it doesn't alias
// the cached pointer other in-flight requests may be reading.
func (s *accountController) accountRemovePasskeyHandler(c *echo.Context) error {
	if s.auth == nil {
		return notFound()
	}
	ctxUser := userFromContext(c)
	if ctxUser == nil {
		return notFound()
	}
	email := auth.NormalizeEmail(ctxUser.Email)
	ctx := c.Request().Context()

	user, err := s.auth.Users.Load(ctx, email)
	if err != nil {
		if errors.Is(err, auth.ErrUserNotFound) {
			return notFound()
		}
		return httpErr(http.StatusInternalServerError, "load user", err)
	}
	if len(user.Credentials) <= 1 {
		return c.Redirect(http.StatusSeeOther, "/account?error="+urlEscape("You can't remove your only passkey — add another first.")) //nolint:wrapcheck
	}

	id, decErr := base64.RawURLEncoding.DecodeString(strings.TrimSpace(c.FormValue("id")))
	if decErr != nil || len(id) == 0 {
		return echo.NewHTTPError(http.StatusBadRequest, "invalid credential id")
	}
	if !user.RemoveCredential(id) {
		return notFound()
	}
	err = s.auth.Users.Save(ctx, user)
	if err != nil {
		return httpErr(http.StatusInternalServerError, "save user", err)
	}
	slog.Info("account.passkey.removed", "email", email)
	return c.Redirect(http.StatusSeeOther, "/account?flash="+urlEscape("Passkey removed")) //nolint:wrapcheck
}

// revokeAllFor is every sign-out-everywhere: sessions and MCP tokens go, and so do the user's in-flight build/edit runs, which otherwise keep calling the model and writing the site.
// Sessions first: cancelling waits on each run, and a still-valid cookie could start a new one in that gap.
func (s *Server) revokeAllFor(ctx context.Context, email string) error {
	err := s.auth.Sessions.RevokeAllForUser(ctx, email)
	s.build.CancelUserRuns(auth.NormalizeEmail(email))
	return err //nolint:wrapcheck // callers wrap
}

// revokePendingInvitesFor best-effort revokes every unconsumed invite for the
// address. Run during account/user deletion so a still-open invite can't be
// used to re-register the just-deleted address and resurrect the account.
func (s *Server) revokePendingInvitesFor(ctx context.Context, email string) {
	email = auth.NormalizeEmail(email)
	invites, err := s.auth.Invites.List(ctx)
	if err != nil {
		slog.Warn("invite.cleanup.list_failed", "email", email, "err", err)
		return
	}
	for _, inv := range invites {
		if inv.UsedBy == "" && auth.NormalizeEmail(inv.Email) == email {
			revErr := s.auth.RevokeInvite(ctx, inv.Token)
			if revErr != nil {
				slog.Warn("invite.cleanup.revoke_failed", "token", inv.Token, "err", revErr)
			}
		}
	}
}

// currentSessionEmail extracts the email from the passkey library's user
// cookie. Returns ("", false) when the cookie is missing, malformed, or
// points at a session that's been deleted/expired.
//
// The cookie name is derived from the configured prefix on the auth
// instance (see auth.Auth.SessionCookieName) rather than a hand-coded
// constant — the library's camelCase concat means a renamed prefix
// silently changes the cookie name on the write side.
func (s *Server) currentSessionEmail(c *echo.Context) (string, bool) {
	if s.auth == nil {
		return "", false
	}
	ck, err := c.Request().Cookie(s.auth.SessionCookieName())
	if err != nil {
		return "", false
	}
	data, ok := s.auth.Sessions.Get(ck.Value)
	if !ok {
		return "", false
	}
	return string(data.UserID), true
}

// shortenCredID renders a credential ID as a short fingerprint suitable
// for a list UI. Returns the raw base64url for now; commit 6 can swap in
// a friendlier display name once we capture one at registration time.
func shortenCredID(id []byte) string {
	const maxLen = 24
	s := base64.RawURLEncoding.EncodeToString(id)
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "…"
}
