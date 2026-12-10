package lint

import (
	"context"
	"strings"
	"testing"

	"github.com/jtarchie/topbanana/internal/storetest"
)

const manifestPage = `<link rel="manifest" href="app.webmanifest"><h1>Game</h1><p>Play.</p>`

func TestManifest_ResolvesWhatItNames(t *testing.T) {
	t.Parallel()

	t.Run("clean when every member exists", func(t *testing.T) {
		t.Parallel()
		errs := lintSite(t, map[string]string{
			"index.html":          a11yPage(manifestPage),
			"assets/icon.svg":     "<svg/>",
			"functions/play.js":   "module.exports = function () { return 'ok' }",
			"app.webmanifest":     `{"name":"g","start_url":"./?source=pwa","icons":[{"src":"assets/icon.svg"}],"shortcuts":[{"url":"api/play"}]}`,
			"pwa/nested.json":     `{"start_url":"/","icons":[{"src":"../assets/icon.svg"}]}`,
			"about/index.html":    a11yPage(`<link rel="manifest" href="/pwa/nested.json"><h1>About</h1><a href="/">home</a>`),
			"unrelated/data.json": `{"icons":[{"src":"nope.png"}]}`,
		})
		if n := kinds(errs)[KindManifest]; n != 0 {
			t.Fatalf("expected no manifest findings, got %+v", errs)
		}
	})

	t.Run("missing icon and start page", func(t *testing.T) {
		t.Parallel()
		errs := lintSite(t, map[string]string{
			"index.html":      a11yPage(manifestPage),
			"app.webmanifest": `{"start_url":"play.html","icons":[{"src":"assets/icon-192.png"}]}`,
		})
		if n := kinds(errs)[KindManifest]; n != 2 {
			t.Fatalf("want 2 manifest findings (icon, start_url), got %d: %+v", n, errs)
		}
		if len(Blocking(errs)) == 0 {
			t.Error("a manifest naming files the site lacks should gate")
		}
	})

	t.Run("invalid JSON", func(t *testing.T) {
		t.Parallel()
		errs := lintSite(t, map[string]string{
			"index.html":      a11yPage(manifestPage),
			"app.webmanifest": `{"name": "g",}`,
		})
		e := onlyKind(t, errs, KindManifest)
		if !strings.Contains(e.Message, "not valid JSON") {
			t.Errorf("message = %q", e.Message)
		}
	})
}

// TestSiteScriptIsNotAFunction: a script the site serves to browsers (an
// uploaded WebAssembly loader) uses exactly what the function sandbox forbids
// and exports no handler. It is not a function and must not be judged as one.
func TestSiteScriptIsNotAFunction(t *testing.T) {
	t.Parallel()
	errs := lintSite(t, map[string]string{
		"index.html":      a11yPage(`<h1>Game</h1><script src="assets/index.js"></script>`),
		"assets/index.js": `var w = new Worker("assets/index.js"); var m = new SharedArrayBuffer(8); Atomics.wait;`,
	})
	if len(errs) != 0 {
		t.Fatalf("site script should lint clean, got %+v", errs)
	}
	// A page only the site's own script navigates to is still referenced.
	errs = lintSite(t, map[string]string{
		"index.html":   a11yPage(`<h1>Game</h1><script src="app.js"></script>`),
		"credits.html": a11yPage(`<h1>Credits</h1><a href="/">home</a>`),
		"app.js":       `document.body.onclick = function () { location.href = "credits.html" }`,
	})
	for _, e := range errs {
		if strings.Contains(e.Message, "unreachable page") {
			t.Fatalf("page linked from a site script should not be unreferenced: %+v", e)
		}
	}
	// The sandbox rules still apply where they belong.
	errs = lintSite(t, map[string]string{
		"index.html":     a11yPage(`<h1>Game</h1>`),
		"functions/x.js": `var w = new Worker("x"); module.exports = function () {}`,
	})
	if len(errs) == 0 {
		t.Fatal("a function using Worker should still be flagged")
	}
}

func TestIsolatedEmbeds(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := storetest.New(t, 0)
	slug := storetest.FreshSlug(t, "lintiso")
	page := a11yPage(`<h1>Shop</h1>
<script async src="https://js.stripe.com/v3/buy-button.js"></script>
<script src="https://challenges.cloudflare.com/turnstile/v0/api.js" async defer></script>
<img src="https://example.com/a.png" alt="a">
<img src="assets/local.png" alt="b">
<a href="https://example.com/">a plain link is not an embed</a>`)
	err := s.Write(ctx, slug, "index.html", page, "text/html; charset=utf-8", nil)
	if err != nil {
		t.Fatal(err)
	}
	errs := IsolatedEmbeds(ctx, s, slug)
	if len(errs) != 2 {
		t.Fatalf("want 2 findings (stripe script, remote img), got %+v", errs)
	}
	if len(Blocking(errs)) != 0 {
		t.Error("isolated-embed findings are warnings: the other host may send CORP")
	}
}
