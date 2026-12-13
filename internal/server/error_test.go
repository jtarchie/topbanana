package server

import (
	"errors"
	"net/http"
	"strings"
	"testing"
)

// TestErrorCopyForStatus guards the per-status-family copy on the error
// page. Catches the kind of drift the impeccable critique surfaced (a
// monkey-themed tagline applied uniformly to every status code, regardless
// of family).
func TestErrorCopyForStatus(t *testing.T) {
	cases := []struct {
		name             string
		code             int
		wantTitleContain string
		bannedInTagline  []string
	}{
		{"401 says sign in", http.StatusUnauthorized, "Sign in", []string{"banana", "peel", "vine"}},
		{"403 says no access", http.StatusForbidden, "access", []string{"vine"}},
		{"404 keeps the banana joke", http.StatusNotFound, "banana", []string{"vine"}},
		{"500 lands sober", http.StatusInternalServerError, "peel", []string{"banana"}},
		{"502 also 5xx-shaped", http.StatusBadGateway, "peel", []string{"vine"}},
		{"418 (rare 4xx) hits the generic 4xx branch", http.StatusTeapot, "process", []string{"vine"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			title, tagline := errorCopyForStatus(tc.code)
			if title == "" || tagline == "" {
				t.Fatalf("empty copy for %d: title=%q tagline=%q", tc.code, title, tagline)
			}
			if !strings.Contains(strings.ToLower(title), strings.ToLower(tc.wantTitleContain)) {
				t.Errorf("title for %d = %q; want it to contain %q", tc.code, title, tc.wantTitleContain)
			}
			for _, banned := range tc.bannedInTagline {
				if strings.Contains(strings.ToLower(tagline), strings.ToLower(banned)) {
					t.Errorf("tagline for %d = %q; should not contain %q (cross-family leakage)", tc.code, tagline, banned)
				}
			}
		})
	}
}

// Audit (low): a 5xx built by httpErr carried the wrapped chain (S3 key, backend error, request ids) in Message, which the JSON branch returns verbatim.
func TestHTTPErr_5xxKeepsCauseOutOfMessage(t *testing.T) {
	cause := errors.New("get probesite/./_state/data.json: XMinioInvalidResourceName RequestID=abc")
	he := httpErr(http.StatusInternalServerError, "read object", cause)
	if he.Message != "read object" {
		t.Errorf("5xx message = %q, want the static prefix only", he.Message)
	}
	if !errors.Is(he, cause) {
		t.Error("cause must stay wrapped for the request log")
	}
	if got := httpErr(http.StatusBadRequest, "pick one", errors.New("bad ttl")).Message; got != "pick one: bad ttl" {
		t.Errorf("4xx message = %q, want the actionable detail kept", got)
	}
}
