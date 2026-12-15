package oauth

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"html/template"
	"log/slog"
	"net/http"
	"net/url"

	"github.com/labstack/echo/v5"
)

// authzRequest is a validated /oauth/authorize request, shared by the consent page (GET) and the approval (POST).
type authzRequest struct {
	clientID, clientName, redirectURI, challenge, state, email string
}

// parseAuthorize validates q; done=true means a response (error or login bounce) is already written.
func (s *Server) parseAuthorize(c *echo.Context, q url.Values) (authzRequest, bool, error) {
	if q.Get("response_type") != "code" {
		return authzRequest{}, true, mcpRespString(c, http.StatusBadRequest, "unsupported response_type (want code)")
	}
	if q.Get("code_challenge_method") != "S256" {
		return authzRequest{}, true, mcpRespString(c, http.StatusBadRequest, "code_challenge_method must be S256")
	}
	challenge := q.Get("code_challenge")
	if challenge == "" {
		return authzRequest{}, true, mcpRespString(c, http.StatusBadRequest, "code_challenge is required")
	}
	clientID := q.Get("client_id")
	client, ok, err := s.st.client(c.Request().Context(), clientID)
	if err != nil {
		slog.Warn("mcp.oauth.client_lookup_failed", "client_id", clientID, "err", err)
		return authzRequest{}, true, mcpRespString(c, http.StatusInternalServerError, "client lookup failed")
	}
	if !ok {
		// Logged because a client that cached an id from before registrations were stored is otherwise undiagnosable; client_id is public.
		slog.Warn("mcp.oauth.unknown_client",
			"client_id", clientID,
			"registered_clients", s.st.countClients(c.Request().Context()),
			"hint", "if this is nonzero but yours is missing, the client cached an id from before registrations were stored; re-add the MCP server to force it to register again")
		return authzRequest{}, true, mcpRespString(c, http.StatusBadRequest, "unknown client_id")
	}
	redirectURI := q.Get("redirect_uri")
	if !client.allows(redirectURI) {
		return authzRequest{}, true, mcpRespString(c, http.StatusBadRequest, "redirect_uri not registered for this client")
	}
	email, ok := s.cfg.CurrentUser(c)
	if !ok {
		back := url.URL{Path: "/oauth/authorize", RawQuery: q.Encode()}
		return authzRequest{}, true, mcpRedirect(c, s.cfg.LoginPath+"?return="+url.QueryEscape(back.String()))
	}
	return authzRequest{
		clientID: clientID, clientName: client.ClientName, redirectURI: redirectURI,
		challenge: challenge, state: q.Get("state"), email: email,
	}, false, nil
}

// consentToken binds an approval to this user and this exact request; only the same-origin consent page can read it.
func (s *Server) consentToken(r authzRequest) string {
	mac := hmac.New(sha256.New, []byte(s.cfg.Secret))
	for _, part := range []string{"oauth-consent", r.email, r.clientID, r.redirectURI, r.challenge, r.state} {
		mac.Write([]byte(part))
		mac.Write([]byte{0})
	}
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

var consentPage = template.Must(template.New("consent").Parse(`<!DOCTYPE html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>Connect {{.Name}}?</title></head>
<body style="font-family:system-ui,sans-serif;max-width:32rem;margin:4rem auto;padding:0 1rem">
<h1>Connect {{.Name}}?</h1>
<p>An application wants to act on your sites as <strong>{{.Email}}</strong>. It will be sent to <strong>{{.Host}}</strong>.</p>
<p>Only allow this if you just started connecting a tool yourself.</p>
<form method="post" action="/oauth/authorize">
{{range $k, $v := .Fields}}<input type="hidden" name="{{$k}}" value="{{$v}}">
{{end}}<button type="submit">Allow</button> <a href="/">Cancel</a>
</form></body></html>`))

// authorizeHandler (GET) only shows the consent page: a top-level cross-site navigation carries the Lax session cookie, so a GET must never mint a code.
func (s *Server) authorizeHandler(c *echo.Context) error {
	q := c.Request().URL.Query()
	req, done, err := s.parseAuthorize(c, q)
	if done {
		return err
	}
	name := req.clientName
	if name == "" {
		name = "an application"
	}
	host := req.redirectURI
	u, perr := url.Parse(req.redirectURI)
	if perr == nil && u.Host != "" {
		host = u.Host
	}
	fields := map[string]string{"consent": s.consentToken(req)}
	for _, k := range []string{"response_type", "code_challenge_method", "code_challenge", "client_id", "redirect_uri", "state"} {
		if v := q.Get(k); v != "" {
			fields[k] = v
		}
	}
	h := c.Response().Header()
	// A sibling tenant could frame this and clickjack Allow with the genuine origin; no framing at all.
	h.Set("Content-Security-Policy", "frame-ancestors 'none'")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Type", "text/html; charset=utf-8")
	c.Response().WriteHeader(http.StatusOK)
	return consentPage.Execute(c.Response(), map[string]any{ //nolint:wrapcheck
		"Name": name, "Email": req.email, "Host": host, "Fields": fields,
	})
}

// consentHandler (POST) mints the code once the signed-in user approved on our own page: Origin must be ours and the HMAC must match.
func (s *Server) consentHandler(c *echo.Context) error {
	r := c.Request()
	if !s.sameOrigin(r) {
		return mcpRespString(c, http.StatusForbidden, "cross-origin approval refused")
	}
	err := r.ParseForm()
	if err != nil {
		return mcpRespString(c, http.StatusBadRequest, "invalid form")
	}
	req, done, err := s.parseAuthorize(c, r.PostForm)
	if done {
		return err
	}
	if !hmac.Equal([]byte(r.PostForm.Get("consent")), []byte(s.consentToken(req))) {
		return mcpRespString(c, http.StatusForbidden, "approval expired or not from this page; start connecting again")
	}
	gen, err := s.cfg.Generation(r.Context(), req.email)
	if err != nil {
		return mcpRespString(c, http.StatusServiceUnavailable, "could not issue authorization code")
	}
	code, err := s.st.newCode(r.Context(), req.email, req.clientID, req.redirectURI, req.challenge, gen)
	if err != nil {
		// Failing now beats redirecting with a code the token endpoint can never resolve.
		return mcpRespString(c, http.StatusInternalServerError, "could not issue authorization code")
	}
	dest, err := url.Parse(req.redirectURI)
	if err != nil {
		return mcpRespString(c, http.StatusBadRequest, "invalid redirect_uri")
	}
	rq := dest.Query()
	rq.Set("code", code)
	if req.state != "" {
		rq.Set("state", req.state)
	}
	dest.RawQuery = rq.Encode()
	return mcpRedirect(c, dest.String())
}

// sameOrigin trusts only what a browser asserts; a header-less POST still needs the HMAC, which only our page can supply.
func (s *Server) sameOrigin(r *http.Request) bool {
	switch r.Header.Get("Sec-Fetch-Site") {
	case "cross-site", "same-site":
		return false
	case "same-origin":
		return true
	}
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	o, err := url.Parse(origin)
	if err != nil {
		return false
	}
	base, err := url.Parse(s.cfg.BaseURL)
	if err != nil {
		return false
	}
	return o.Host == base.Host || o.Host == r.Host
}
