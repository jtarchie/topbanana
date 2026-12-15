package server

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jtarchie/topbanana/auth"
	"github.com/jtarchie/topbanana/internal/build"
	"github.com/jtarchie/topbanana/internal/events"
)

// TestEventsStream_EndsOnSessionRevokeAndDisable: a stream opened before sign-out-everywhere or an admin disable must not deliver another frame.
func TestEventsStream_EndsOnSessionRevokeAndDisable(t *testing.T) {
	t.Parallel()
	cases := map[string]func(t *testing.T, r *reuseRig, email string){
		"sign out everywhere": func(t *testing.T, r *reuseRig, email string) {
			t.Helper()
			err := r.auth.Sessions.RevokeAllForUser(context.Background(), email)
			if err != nil {
				t.Fatalf("revoke: %v", err)
			}
		},
		"admin disable": func(t *testing.T, r *reuseRig, email string) {
			t.Helper()
			ctx := context.Background()
			u, err := r.auth.Users.Load(ctx, email)
			if err != nil {
				t.Fatalf("load: %v", err)
			}
			u.Disabled = true
			err = r.auth.Users.Save(ctx, u)
			if err != nil {
				t.Fatalf("save: %v", err)
			}
		},
	}
	for name, revoke := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newReuseRig(t, 0)
			const email = "viewer@reuse.test"
			const slug = "sse-revoke"
			r.seedSite(t, slug, build.SiteMeta{OwnerID: email})
			token, err := r.auth.InjectTestSession(context.Background(), email, auth.RoleAdmin)
			if err != nil {
				t.Fatalf("session: %v", err)
			}
			r.s.events.Start(slug)

			srv := httptest.NewServer(r.e)
			t.Cleanup(srv.Close)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/events/"+slug, nil)
			req.Host = "localhost:8080"
			req.AddCookie(&http.Cookie{Name: r.auth.SessionCookieName(), Value: token})
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("GET: %v", err)
			}
			defer func() { _ = resp.Body.Close() }()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status = %d", resp.StatusCode)
			}

			frames := sseFrames(resp.Body)
			r.s.events.Emit(slug, events.Event{Type: events.TypeFunction, Message: "BEFORE"})
			waitFrame(t, frames, "BEFORE")

			revoke(t, r, email)
			r.s.events.Emit(slug, events.Event{Type: events.TypeFunction, Message: "AFTER"})
			for f := range frames {
				if strings.Contains(f, "AFTER") {
					t.Fatalf("frame delivered after revocation: %s", f)
				}
			}
		})
	}
}

func sseFrames(body io.Reader) <-chan string {
	frames := make(chan string, 16)
	go func() {
		defer close(frames)
		sc := bufio.NewScanner(body)
		for sc.Scan() {
			if strings.HasPrefix(sc.Text(), "data:") {
				frames <- sc.Text()
			}
		}
	}()
	return frames
}

func waitFrame(t *testing.T, frames <-chan string, want string) {
	t.Helper()
	for f := range frames {
		if strings.Contains(f, want) {
			return
		}
	}
	t.Fatalf("stream closed before %q", want)
}
