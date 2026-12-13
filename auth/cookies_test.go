package auth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jtarchie/topbanana/auth/blob"
)

func secureRig(t *testing.T) (*Auth, string) {
	t.Helper()
	probe := "probe+" + freshSuffix() + "@example.com"
	a, err := New(Config{Blobs: blob.NewMemory(), Domain: "example.com", SuperAdminEmail: "super+" + freshSuffix() + "@example.com"})
	if err != nil {
		t.Fatalf("auth.New: %v", err)
	}
	t.Cleanup(func() { _ = a.Close() })
	err = a.Users.Save(context.Background(), &User{Email: probe, Role: RoleAdmin, Created: time.Now().UTC()})
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	return a, probe
}

// Audit: bare host-only cookies read first-match let a sibling tenant plant a Domain=parent copy that the browser sends first.
func TestHostCookies_CeremonyAndSessionUseHostPrefix(t *testing.T) {
	t.Parallel()
	a, probe := secureRig(t)
	if got := a.SessionCookieName(); got != "__Host-bhUsid" {
		t.Fatalf("SessionCookieName = %q, want __Host-bhUsid", got)
	}
	mux := http.NewServeMux()
	a.MountRoutes(mux, "/auth/")

	rec := httptest.NewRecorder()
	err := a.SetEnrollmentCookie(rec, httptest.NewRequest(http.MethodPost, "/", nil), probe)
	if err != nil {
		t.Fatalf("grant: %v", err)
	}
	grant := rec.Result().Cookies()[0]
	if !strings.HasPrefix(grant.Name, "__Host-") || !grant.Secure || grant.Path != "/" || grant.Domain != "" {
		t.Fatalf("grant cookie not __Host-: %+v", grant)
	}

	begin := gatedBegin(t, mux, probe, grant)
	if begin.Code != http.StatusOK {
		t.Fatalf("registerBegin: %d %s", begin.Code, begin.Body.String())
	}
	var ceremony *http.Cookie
	for _, ck := range begin.Result().Cookies() {
		if strings.HasSuffix(ck.Name, "Asid") {
			ceremony = ck
		}
	}
	if ceremony == nil || ceremony.Name != "__Host-bhAsid" || !ceremony.Secure || ceremony.Path != "/" {
		t.Fatalf("ceremony cookie not __Host-: %+v", ceremony)
	}
}

// A planted bare copy must never reach the library, whatever order the browser sends them in.
func TestHostCookies_PlantedBareCookieDropped(t *testing.T) {
	t.Parallel()
	a, _ := secureRig(t)
	req := httptest.NewRequest(http.MethodPost, "/auth/passkey/registerFinish", nil)
	req.Header.Set("Cookie", "bhAsid=planted; __Host-bhAsid=real; bhUsid=planted")
	lib := a.toLibCookies(req)
	ck, err := lib.Cookie("bhAsid")
	if err != nil || ck.Value != "real" {
		t.Errorf("library sees ceremony cookie %v (%v), want the __Host- value", ck, err)
	}
	_, err = lib.Cookie("bhUsid")
	if err == nil {
		t.Error("a planted bare session cookie reached the library")
	}
}
