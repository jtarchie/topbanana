package build

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jtarchie/topbanana/internal/editrec"
	"github.com/jtarchie/topbanana/internal/events"
)

// TestRetire_CancelsInFlightRunBeforeSweep: a run on a deleted site must stop and leave nothing behind for the slug's next owner.
func TestRetire_CancelsInFlightRunBeforeSweep(t *testing.T) {
	t.Parallel()
	st := minioStoreForBuild(t)
	tracker := events.NewTracker()
	t.Cleanup(tracker.Close)
	runner := &scriptedRunner{runDelay: time.Minute}
	svc := NewWithConfig(Config{Store: st, Events: tracker, Runner: runner, RecordEdit: true})
	slug := buildSlug(t)
	cleanupSlug(t, st, slug)
	ctx := context.Background()

	err := svc.Start(Params{Slug: slug, Prompt: "edit", LogKey: "edit"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for runner.calls.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}

	svc.Retire(slug)

	files, err := st.List(ctx, slug)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(files) != 0 {
		t.Errorf("retired run wrote %v", files)
	}
	rows, err := editrec.List(ctx, st, slug)
	if err != nil {
		t.Fatalf("list transcripts: %v", err)
	}
	if len(rows) != 0 {
		t.Errorf("retired run recorded %d transcripts", len(rows))
	}
	// The slug is free for its next owner's first build.
	runner.runDelay = 0
	err = svc.Start(Params{Slug: slug, Prompt: "new", LogKey: "edit"})
	if err != nil {
		t.Fatalf("start after retire: %v", err)
	}
	waitForTerminal(t, tracker, slug, 30*time.Second)
}

// TestStart_OneRunPerSiteUnderConcurrency: the in-flight gate must be atomic, not a status read raced by a burst.
func TestStart_OneRunPerSiteUnderConcurrency(t *testing.T) {
	t.Parallel()
	st := minioStoreForBuild(t)
	tracker := events.NewTracker()
	t.Cleanup(tracker.Close)
	svc := NewWithConfig(Config{Store: st, Events: tracker, Runner: &scriptedRunner{runDelay: time.Minute}})
	slug := buildSlug(t)
	cleanupSlug(t, st, slug)

	const n = 8
	errs := make([]error, n)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			errs[i] = svc.Start(Params{Slug: slug, Prompt: "edit", LogKey: "edit"})
		}()
	}
	close(start)
	wg.Wait()
	t.Cleanup(func() { svc.Retire(slug) })

	ok := 0
	for _, err := range errs {
		switch {
		case err == nil:
			ok++
		case !errors.Is(err, ErrBusy):
			t.Errorf("unexpected error: %v", err)
		}
	}
	if ok != 1 {
		t.Fatalf("%d runs started, want 1", ok)
	}
}

// TestOptimizeCSS_QueuedCompileSkipsDeletedSite: pages read before a delete must not be written into the slug's next incarnation.
func TestOptimizeCSS_QueuedCompileSkipsDeletedSite(t *testing.T) {
	t.Parallel()
	st := minioStoreForBuild(t)
	ctx := context.Background()
	slug := buildSlug(t)
	cleanupSlug(t, st, slug)

	dir := t.TempDir()
	started := filepath.Join(dir, "started")
	gate := filepath.Join(dir, "gate")
	cli := filepath.Join(dir, "tailwindcss")
	script := "#!/bin/sh\ntouch '" + started + "'\nwhile [ ! -f '" + gate + "' ]; do sleep 0.01; done\n" +
		"out=\"\"\nwhile [ $# -gt 0 ]; do\n  if [ \"$1\" = \"-o\" ]; then out=\"$2\"; shift 2; else shift; fi\ndone\nprintf '%s' '.old{}' > \"$out\"\n"
	err := os.WriteFile(cli, []byte(script), 0o755)
	if err != nil {
		t.Fatalf("write cli: %v", err)
	}

	err = st.Write(ctx, slug, "index.html", pageWithCDNSubstrate, "text/html; charset=utf-8", nil)
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	svc := NewWithConfig(Config{Store: st, TailwindCLI: cli})
	done := make(chan struct{})
	go func() {
		defer close(done)
		svc.OptimizeCSS(ctx, slug)
	}()
	deadline := time.Now().Add(30 * time.Second)
	for {
		_, serr := os.Stat(started)
		if serr == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("compile never started")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Delete, then the next owner claims the slug.
	svc.Retire(slug)
	err = st.Delete(ctx, slug, "index.html")
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	const fresh = "<!DOCTYPE html><html><head></head><body>NEW-OWNER</body></html>"
	err = st.Write(ctx, slug, "index.html", fresh, "text/html; charset=utf-8", nil)
	if err != nil {
		t.Fatalf("reseed: %v", err)
	}

	err = os.WriteFile(gate, nil, 0o644)
	if err != nil {
		t.Fatalf("open gate: %v", err)
	}
	<-done

	got, err := st.Read(ctx, slug, "index.html")
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if got.Content != fresh {
		t.Errorf("stale compile overwrote the new owner's page:\n%s", got.Content)
	}
	css, err := st.Read(ctx, slug, "app.css")
	if err != nil {
		t.Fatalf("read css: %v", err)
	}
	if strings.Contains(css.Content, ".old") {
		t.Error("stale compile wrote app.css into the new owner's site")
	}
}
