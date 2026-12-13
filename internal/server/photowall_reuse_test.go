package server

import (
	"bytes"
	"context"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jtarchie/topbanana/internal/build"
)

// TestPhotoUpload_HeldAcrossDeleteDoesNotLand: an anonymous upload paced across a delete must not write into the slug's next owner.
func TestPhotoUpload_HeldAcrossDeleteDoesNotLand(t *testing.T) {
	t.Parallel()
	r := newReuseRig(t, 0)
	ctx := context.Background()
	const slug = "pwrace"
	r.seedSite(t, slug, build.SiteMeta{OwnerID: "a@reuse.test", Template: "photowall"})
	if !r.s.photoWallEnabled(ctx, slug) {
		t.Skip("event-photo-wall template not registered under that id")
	}

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, _ := mw.CreateFormFile("photo", "p.png")
	_, _ = fw.Write(append([]byte("\x89PNG\r\n\x1a\n"), make([]byte, 64)...))
	_ = mw.Close()
	raw := body.Bytes()

	pr, pw := io.Pipe()
	req := httptest.NewRequest(http.MethodPost, "/_photos", pr)
	req.Host = slug + ".localhost"
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.e.ServeHTTP(rec, req)
	}()
	// Half the body arrives, which means the handler is past its entry checks.
	_, _ = pw.Write(raw[:len(raw)/2])

	_, err := r.s.deleteApp(ctx, slug)
	if err != nil {
		t.Fatalf("deleteApp: %v", err)
	}
	r.s.build.Revive(slug) // the next owner's claimSlug
	r.seedSite(t, slug, build.SiteMeta{OwnerID: "b@reuse.test", Template: "photowall"})

	_, _ = pw.Write(raw[len(raw)/2:])
	_ = pw.Close()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("upload never finished")
	}
	if rec.Code == http.StatusSeeOther {
		t.Fatalf("upload across a delete succeeded: %d", rec.Code)
	}
	files, err := r.store.List(ctx, slug)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	for _, f := range files {
		if strings.HasPrefix(f, "_pending/") {
			t.Fatalf("stale upload landed in the new owner's site: %s", f)
		}
	}
	snap, err := r.state.Load(ctx, slug)
	if err != nil {
		t.Fatalf("state: %v", err)
	}
	if len(snap.Data) != 0 {
		t.Fatalf("stale upload recorded a row: %v", snap.Data)
	}
}
