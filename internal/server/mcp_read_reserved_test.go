package server_test

import (
	"context"
	"strings"
	"testing"
)

// TestMCP_ReadFileRefusesReservedPaths: read_file must not hand back the sidecar (write-only Turnstile secret) or other platform-managed paths, under any sidecar name.
func TestMCP_ReadFileRefusesReservedPaths(t *testing.T) {
	st := minioStore(t)
	ctx := context.Background()
	slug := freshSlug(t)
	const owner = "owner@example.com"
	const secret = "0x4AAAAAAA-SIDECAR-SECRET"

	srv, authBlobs, _ := buildMCPTestServer(t, st, slug, owner)
	seedUser(t, authBlobs, owner)
	for _, p := range []string{".bloomhollow.json", ".buildabear.json", "_state/data.json"} {
		mustWrite(t, ctx, st, slug, p, `{"turnstile_secret":"`+secret+`"}`, "application/json")
	}
	session := connectMCP(t, srv, owner)
	res := callTool(t, session, "configure_site", map[string]any{"slug": slug, "turnstile_secret": secret})
	if res.IsError {
		t.Fatalf("configure_site: %s", toolText(res))
	}

	for _, p := range []string{".topbanana.json", ".bloomhollow.json", ".buildabear.json", "_state/data.json", "./.topbanana.json", "a/../.topbanana.json", "/.topbanana.json", "functions/../.topbanana.json"} {
		res := callTool(t, session, "read_file", map[string]any{"slug": slug, "path": p})
		if !res.IsError || strings.Contains(toolText(res), secret) {
			t.Errorf("read_file %s = %s, want a refusal", p, toolText(res))
		}
	}
	res = callTool(t, session, "read_file", map[string]any{"slug": slug, "path": "index.html"})
	if res.IsError {
		t.Fatalf("read_file index.html: %s", toolText(res))
	}
}
