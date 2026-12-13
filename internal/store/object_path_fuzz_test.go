package store_test

import (
	"strings"
	"testing"

	"github.com/jtarchie/topbanana/internal/store"
)

// FuzzValidateObjectPath is the last-line cross-tenant escape guard: every
// Read/Write/Copy runs the path through it before joining it as `{slug}/{path}`.
// Property: a nil error implies the key can't escape the slug prefix (no "..",
// no leading "/", no backslash, no "." segment: one turns `./_state/` into a key the reserved-prefix checks miss).
func FuzzValidateObjectPath(f *testing.F) {
	for _, s := range []string{
		"index.html", "assets/logo.png", "", "..", "../etc/passwd", "a/../b",
		"/abs", `a\b`, "a..b", "\x00", "页.html", "_snapshots/x", "a/b/c.html", "./_state/data.json", "a/./b", ".",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, p string) {
		if store.ValidateObjectPath(p) != nil {
			return
		}
		if strings.Contains(p, "..") || strings.HasPrefix(p, "/") || strings.Contains(p, `\`) || strings.Contains("/"+p+"/", "/./") {
			t.Fatalf("ValidateObjectPath accepted an unsafe path %q", p)
		}
	})
}

// Audit (low): "/./_state/data.json" passed the proxy's HasPrefix("_state/") guard and reached the backend.
func TestValidateObjectPath_RejectsDotSegments(t *testing.T) {
	for _, p := range []string{".", "./_state/data.json", "a/./b", "a/."} {
		if store.ValidateObjectPath(p) == nil {
			t.Errorf("accepted %q", p)
		}
	}
	for _, p := range []string{".well-known/x", "a/.b", "a.b/c"} {
		err := store.ValidateObjectPath(p)
		if err != nil {
			t.Errorf("rejected %q: %v", p, err)
		}
	}
}
