package server

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jtarchie/topbanana/internal/build"
	"github.com/jtarchie/topbanana/internal/editrec"
	"github.com/jtarchie/topbanana/internal/events"
	"github.com/jtarchie/topbanana/internal/store"
)

// A site's health reports the newest run's failure and a failed certificate,
// and stays quiet for a domain nobody has requested a certificate for yet.
func TestHealthFor(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, err := store.NewInMemory(16)
	if err != nil {
		t.Fatal(err)
	}
	const slug = "health-site"

	editrec.New(slug, "edit", "make it blue", "index.html").Finish(ctx, st, events.StatusFailed, errors.New("boom"))
	rows, err := editrec.List(ctx, st, slug)
	if err != nil || len(rows) != 1 {
		t.Fatalf("list: %v %v", rows, err)
	}
	meta := build.SiteMeta{Domains: []string{"shop.example"}}

	failing := &Server{store: st, certs: stubProber{attempt: CertAttempt{At: time.Now(), Err: "acme: CAA record forbids issuance"}, haveAtt: true}}
	h := failing.healthFor(ctx, slug, meta, &rows[0])
	if !h.RunFailed || len(h.CertProblems) != 1 || h.CertProblems[0].Error != "acme: CAA record forbids issuance" || !h.NeedsAttention() {
		t.Errorf("failed run + failed cert: got %+v", h)
	}

	pending := &Server{store: st, certs: stubProber{}}
	if h := pending.healthFor(ctx, slug, meta, nil); h.NeedsAttention() {
		t.Errorf("no run and a pending cert should be healthy: got %+v", h)
	}
}
