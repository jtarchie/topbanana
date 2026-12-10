package server_test

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jtarchie/topbanana/internal/build"
	"github.com/jtarchie/topbanana/internal/snapshot"
)

// wasmModule is the smallest valid module: the magic number and version 1.
const wasmModule = "\x00asm\x01\x00\x00\x00"

// siteFetch fetches a path off a site's platform host through the full handler chain.
func siteFetch(t *testing.T, h http.Handler, slug, path string, hdr map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Host = slug + ".localhost"
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// TestCrossOriginIsolation: an opted-in site carries the COOP/COEP pair on
// every response (the document, and the worker script a page would load),
// a site that didn't opt in carries neither, and the same-origin /s mount
// never does — its sandboxed document can't be isolated anyway.
func TestCrossOriginIsolation(t *testing.T) {
	st := minioStore(t)
	ctx := context.Background()
	snapSvc := snapshot.New(st, 0)

	iso := "iso-" + freshSlug(t)
	plain := "plain-" + freshSlug(t)
	for _, slug := range []string{iso, plain} {
		cleanupSlug(t, ctx, st, snapSvc, slug)
		mustWrite(t, ctx, st, slug, "index.html", "<h1>game</h1>", "text/html; charset=utf-8")
		mustWrite(t, ctx, st, slug, "assets/worker.js", "onmessage = () => {}", "text/javascript; charset=utf-8")
		writeMeta(t, ctx, st, slug, build.SiteMeta{Template: "blank", OwnerID: testAdminUser, CrossOriginIsolated: slug == iso})
	}
	handler := buildServer(t, st, snapSvc)

	for _, p := range []string{"/", "/assets/worker.js", "/missing"} {
		h := siteFetch(t, handler, iso, p, nil).Header()
		if h.Get("Cross-Origin-Opener-Policy") != "same-origin" || h.Get("Cross-Origin-Embedder-Policy") != "require-corp" {
			t.Errorf("isolated %s: COOP=%q COEP=%q", p, h.Get("Cross-Origin-Opener-Policy"), h.Get("Cross-Origin-Embedder-Policy"))
		}
	}
	if h := siteFetch(t, handler, plain, "/", nil).Header(); h.Get("Cross-Origin-Embedder-Policy") != "" {
		t.Errorf("site that did not opt in is isolated: %v", h)
	}

	req := httptest.NewRequest(http.MethodGet, "/s/"+iso+"/", nil)
	req.Host = "localhost"
	req.AddCookie(testSessionCookie)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("/s mount status %d", rec.Code)
	}
	if got := rec.Header().Get("Cross-Origin-Embedder-Policy"); got != "" {
		t.Errorf("/s mount carries COEP %q; the canvas could no longer frame it", got)
	}
}

// TestSettingsForm_TogglesIsolation: the Settings toggle reaches routing without a restart.
func TestSettingsForm_TogglesIsolation(t *testing.T) {
	st := minioStore(t)
	ctx := context.Background()
	snapSvc := snapshot.New(st, 0)
	slug := "isoform-" + freshSlug(t)
	cleanupSlug(t, ctx, st, snapSvc, slug)
	mustWrite(t, ctx, st, slug, "index.html", "<h1>game</h1>", "text/html; charset=utf-8")
	writeMeta(t, ctx, st, slug, build.SiteMeta{Template: "blank", OwnerID: testAdminUser})
	handler := buildServer(t, st, snapSvc)

	req := httptest.NewRequest(http.MethodPost, "/settings/"+slug, strings.NewReader("cross_origin_isolated=on"))
	req.Host = "localhost"
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(testSessionCookie)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("settings save: %d %s", rec.Code, rec.Body.String())
	}
	if got := siteFetch(t, handler, slug, "/", nil).Header().Get("Cross-Origin-Embedder-Policy"); got != "require-corp" {
		t.Errorf("COEP after turning isolation on = %q", got)
	}
}

// TestUpload_WasmAndScript drives what a WebAssembly build needs end to end:
// the module and its loader upload beside each other under their own names,
// come back with the types a browser insists on, compress on the wire, and
// revalidate instead of downloading again.
func TestUpload_WasmAndScript(t *testing.T) {
	st := minioStore(t)
	ctx := context.Background()
	slug := freshSlug(t)
	snapSvc := snapshot.New(st, 0)
	cleanupSlug(t, ctx, st, snapSvc, slug)
	writeMeta(t, ctx, st, slug, build.SiteMeta{Template: "blank", OwnerID: testAdminUser})
	handler := buildServer(t, st, snapSvc)

	// Big enough to clear the compression floor, and compressible like real wasm/js.
	module := wasmModule + strings.Repeat("\x00\x01\x02\x03", 2048)
	script := strings.Repeat("var Module = Module || {};\n", 400)

	for name, tc := range map[string]struct{ body, wantType string }{
		"index.wasm": {module, "application/wasm"},
		"index.js":   {script, "text/javascript; charset=utf-8"},
	} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, multipartUpload(t, "/upload/"+slug, "file", map[string][]byte{name: []byte(tc.body)}, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("upload %s: %d %s", name, rec.Code, rec.Body.String())
		}
		var resp struct {
			Path string `json:"path"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &resp)
		if resp.Path != "assets/"+name {
			t.Fatalf("upload %s stored at %q", name, resp.Path)
		}

		got := siteFetch(t, handler, slug, "/"+resp.Path, map[string]string{"Accept-Encoding": "gzip"})
		if got.Code != http.StatusOK || got.Header().Get("Content-Type") != tc.wantType {
			t.Fatalf("%s: status %d type %q, want %q", name, got.Code, got.Header().Get("Content-Type"), tc.wantType)
		}
		if got.Header().Get("Content-Encoding") != "gzip" {
			t.Fatalf("%s not compressed: %v", name, got.Header())
		}
		if got.Body.Len() >= len(tc.body) {
			t.Errorf("%s: %d bytes on the wire for a %d byte file", name, got.Body.Len(), len(tc.body))
		}
		zr, err := gzip.NewReader(got.Body)
		if err != nil {
			t.Fatalf("%s gzip: %v", name, err)
		}
		plain, _ := io.ReadAll(zr)
		if string(plain) != tc.body {
			t.Errorf("%s: served bytes differ from the upload", name)
		}

		if cc := got.Header().Get("Cache-Control"); cc != "private, no-cache" {
			t.Errorf("%s Cache-Control = %q", name, cc)
		}
		// A weakened validator (what a compressing hop sends back) still matches.
		again := siteFetch(t, handler, slug, "/"+resp.Path, map[string]string{"If-None-Match": "W/" + got.Header().Get("ETag")})
		if again.Code != http.StatusNotModified {
			t.Errorf("%s revalidation = %d, want 304", name, again.Code)
		}
	}

	// An image is already compressed; gzipping it again is wasted work.
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, multipartUpload(t, "/upload/"+slug, "file", map[string][]byte{"dot.png": mustTinyPNG(t)}, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("upload png: %d", rec.Code)
	}
	if enc := siteFetch(t, handler, slug, "/assets/dot.png", map[string]string{"Accept-Encoding": "gzip"}).Header().Get("Content-Encoding"); enc != "" {
		t.Errorf("png served with Content-Encoding %q", enc)
	}
}

// TestUpload_RefusesMislabelledBinary: text is admitted on its extension, so
// the extension must not be enough to get arbitrary bytes stored as a script.
func TestUpload_RefusesMislabelledBinary(t *testing.T) {
	st := minioStore(t)
	ctx := context.Background()
	slug := freshSlug(t)
	snapSvc := snapshot.New(st, 0)
	cleanupSlug(t, ctx, st, snapSvc, slug)
	handler := buildServer(t, st, snapSvc)

	for name, body := range map[string]string{
		"payload.js":  "MZ\x90\x00\x03\x00\x00\x00\xff\xfe",
		"archive.zip": "PK\x03\x04 not a type we store",
		"noext":       "plain text with no extension to vouch for it",
	} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, multipartUpload(t, "/upload/"+slug, "file", map[string][]byte{name: []byte(body)}, nil))
		if rec.Code != http.StatusUnsupportedMediaType {
			t.Errorf("%s: status %d, want 415", name, rec.Code)
		}
	}
}
