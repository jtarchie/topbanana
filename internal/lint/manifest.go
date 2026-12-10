package lint

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"path"
	"strings"

	"golang.org/x/net/html"

	"github.com/jtarchie/topbanana/internal/store"
)

// A web app manifest is the one site file that names other site files from
// outside HTML and CSS, so nothing else here would notice it pointing at an
// icon that was never uploaded. The browser doesn't say either: a manifest
// that fails to parse, or whose icons 404, just quietly makes the site
// uninstallable.

// KindManifest is a web app manifest that does not parse, or that names an icon, screenshot, or start page the site does not have.
const KindManifest Kind = "manifest"

// manifestExt is the registered extension; a manifest may also be any .json a page links with rel="manifest".
const manifestExt = ".webmanifest"

// webManifest is the slice of the manifest that names files. Every other member is the browser's business.
type webManifest struct {
	StartURL    string             `json:"start_url"`
	Icons       []manifestResource `json:"icons"`
	Screenshots []manifestResource `json:"screenshots"`
	Shortcuts   []struct {
		URL   string             `json:"url"`
		Icons []manifestResource `json:"icons"`
	} `json:"shortcuts"`
}

type manifestResource struct {
	Src string `json:"src"`
}

// manifestLinks returns the site files a page declares as its manifest, resolved the way the proxy would serve them.
func manifestLinks(pi pageInfo, lc linkCheckContext) []string {
	var out []string
	for _, n := range pi.elements {
		if n.Type != html.ElementNode || n.Data != "link" || !hasRelToken(attrVal(n, "rel"), "manifest") {
			continue
		}
		if resolved, ok, skip := resolveSiteTarget(pi.dir, attrVal(n, "href"), lc); ok && !skip {
			out = append(out, resolved)
		}
	}
	return out
}

func hasRelToken(rel, want string) bool {
	for _, tok := range strings.Fields(rel) {
		if strings.EqualFold(tok, want) {
			return true
		}
	}
	return false
}

// checkManifests validates every manifest the site carries: each .webmanifest
// file plus whatever the pages link as one. A broken page→manifest link is
// already the page-link check's finding, so only manifests that exist get here.
func checkManifests(ctx context.Context, s *store.Store, slug string, files, linked []string, lc linkCheckContext) []Error {
	seen := map[string]bool{}
	var errs []Error
	check := func(file string) {
		if seen[file] {
			return
		}
		seen[file] = true
		obj, err := s.Read(ctx, slug, file)
		if err != nil || obj.Content == "" {
			return
		}
		errs = append(errs, checkManifest(file, obj.Content, lc)...)
	}
	for _, f := range files {
		if strings.HasSuffix(f, manifestExt) {
			check(f)
		}
	}
	for _, f := range linked {
		check(f)
	}
	return errs
}

func checkManifest(file, content string, lc linkCheckContext) []Error {
	var m webManifest
	err := json.Unmarshal([]byte(content), &m)
	if err != nil {
		return []Error{{File: file, Kind: KindManifest, Message: fmt.Sprintf("web app manifest is not valid JSON (%s) — browsers ignore the whole file, so the site cannot be installed", err)}}
	}
	refs := []string{m.StartURL}
	for _, r := range m.Icons {
		refs = append(refs, r.Src)
	}
	for _, r := range m.Screenshots {
		refs = append(refs, r.Src)
	}
	for _, sc := range m.Shortcuts {
		refs = append(refs, sc.URL)
		for _, r := range sc.Icons {
			refs = append(refs, r.Src)
		}
	}
	// Members resolve against the manifest's own URL, like url() in a stylesheet — not against the page that links it.
	dir := path.Dir(file)
	var errs []Error
	for _, ref := range refs {
		for _, e := range checkLink(file, dir, manifestRef(dir, ref), lc) {
			e.Kind = KindManifest
			errs = append(errs, e)
		}
	}
	return errs
}

// manifestRef roots a relative member so the /api/ exemption in resolveSiteTarget, which only knows the rooted form, sees `api/play` too.
func manifestRef(dir, ref string) string {
	ref = strings.TrimSpace(ref)
	if ref == "" || IsExternalLink(ref) || strings.HasPrefix(ref, "/") {
		return ref
	}
	return "/" + path.Join(dir, ref)
}

// KindIsolatedEmbed is a cross-origin resource on a site that turned on cross-origin isolation, which the browser will refuse to load.
const KindIsolatedEmbed Kind = "isolated_embed"

// isolatedEmbedAttrs are the elements whose cross-origin load COEP require-corp blocks, and the attribute that names it.
var isolatedEmbedAttrs = map[string]string{
	"script": "src", "img": "src", "iframe": "src", "video": "src", "audio": "src", "source": "src", "embed": "src",
}

// isolationSafeHosts are third parties checked to work inside an isolated page: the script is served with
// Cross-Origin-Resource-Policy: cross-origin and the widget still issues a token. Stripe is unchecked, so it still warns.
var isolationSafeHosts = map[string]bool{"challenges.cloudflare.com": true}

func isolationSafeHost(src string) bool {
	u, err := url.Parse(src)
	return err == nil && isolationSafeHosts[strings.ToLower(u.Hostname())]
}

// IsolatedEmbeds reports the cross-origin resources on a site served with
// Cross-Origin-Embedder-Policy: require-corp. Separate from App because only
// the caller knows the site's settings; a warning, never a gate, because the
// other host may well send the CORP/CORS header that makes the load legal and
// nothing here can see that.
func IsolatedEmbeds(ctx context.Context, s *store.Store, slug string) []Error {
	files, err := s.List(ctx, slug)
	if err != nil {
		return nil
	}
	var errs []Error
	for _, file := range files {
		if !strings.HasSuffix(file, ".html") {
			continue
		}
		obj, err := s.Read(ctx, slug, file)
		if err != nil || obj.Content == "" {
			continue
		}
		doc, err := html.Parse(strings.NewReader(obj.Content))
		if err != nil {
			continue
		}
		WalkDOM(doc, func(n *html.Node) {
			attr, ok := isolatedEmbedAttrs[n.Data]
			if n.Type != html.ElementNode || !ok {
				return
			}
			src := strings.TrimSpace(attrVal(n, attr))
			if !isExternalResource(src) || isolationSafeHost(src) {
				return
			}
			errs = append(errs, Error{File: file, Kind: KindIsolatedEmbed, Message: fmt.Sprintf(
				"<%s %s=%q> loads from another website, and this site has cross-origin isolation on (cross_origin_isolated), so the browser blocks it unless that host opts in with a Cross-Origin-Resource-Policy or CORS header — host the file on this site, or turn isolation off if the site does not need threads",
				n.Data, attr, src)})
		})
	}
	return errs
}
