package server

import (
	"html/template"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"github.com/jtarchie/mailcatch/mailstore"
	"github.com/labstack/echo/v5"

	"github.com/jtarchie/topbanana/internal/build"
	"github.com/jtarchie/topbanana/internal/templates"
)

// manageSubmissionLimit caps how many submission rows we render inline on
// /manage/:slug. Beyond this, the page shows a "+ N more" note and the CSV
// download is the path to the full set. Pagination would add clicks and
// state to a screen most users skim; CSV in a spreadsheet is the better
// tool for bulk analysis anyway.
const manageSubmissionLimit = 25

// inboxData backs /inbox/:slug — the visitor-submitted side of a site: form
// rows and the photo-wall moderation queue. Split from manageData because the
// two answer different questions ("what came in?" versus "how is this site
// configured?") and reading one should never require scrolling the other.
type inboxData struct {
	Chrome
	Columns []string
	Rows    []dataRow // capped at manageSubmissionLimit
	// TotalRows is the unsliced count so the template can render
	// "+ N more, download CSV for all".
	TotalRows int
	// MoreCount is TotalRows - len(Rows), exposed pre-computed because
	// html/template has no arithmetic helpers.
	MoreCount int
	CSVURL    string
	JSONURL   string
	Flash     string
	// FormsEnabled distinguishes the two empty states: a site that accepts
	// visitor input and has had none yet ("nothing has arrived") versus one
	// where the feature is off ("turn it on in Settings"). Without it the
	// empty inbox reads as broken to an owner who never enabled forms.
	FormsEnabled bool
	// PhotoWall gates the event-photo-wall queue summary. When true,
	// PendingPhotos / ApprovedPhotos hold the counts and PhotoQueueURL links
	// the owner to the moderation queue.
	PhotoWall      bool
	PendingPhotos  int
	ApprovedPhotos int
	PhotoQueueURL  string
	// Mail* back the caught-mail section, shown only on a site a super admin
	// enabled mail for. MailFilter is the address (local part) the list is
	// narrowed to; MailInboxes are the ones that have mail.
	MailMessages []mailstore.Message
	MailInboxes  []string
	MailFilter   string
	MailAddress  string
}

// manageData backs the Settings tab at /manage/:slug: the one settings form,
// mail, the advanced links, sharing, and the danger zone. Site health (the
// checklist, link check, validate) is on Overview.
type manageData struct {
	Chrome
	Title            string
	Domains          string
	FunctionsEnabled bool
	FunctionsByTmpl  bool
	PublicAPIEnabled bool
	Private          bool
	Isolated         bool
	Flash            string
	// TemplateLabel + SetupNotes surface end-user "you picked this template,
	// here's what to set up" guidance. Notes are pre-rendered to HTML in the
	// handler so the manage template can drop them in without escaping logic.
	TemplateLabel string
	SetupNotes    template.HTML
	// DNSCNAMETarget is the hostname a custom-domain CNAME record should point
	// at: this site's own subdomain (or the CustomDomainCNAME override when
	// the deployment sets one). Rendered verbatim into the copy-paste DNS
	// instructions — see Server.cnameTarget for why it's per-site.
	DNSCNAMETarget string
	// PendingDomains are claimed hosts that do not route until their verification record exists.
	PendingDomains []pendingDomainView
	// Mail* back the mail card: the super-admin-only switch, retention, and
	// the addresses. The messages themselves are on the Inbox tab.
	MailEnabled   bool
	MailTTLHours  int
	MailTTLs      []mailTTLChoice
	MailAddresses []string
	MXHost        string
	// IsOwner gates the owner-only region: sharing, transfer, and delete.
	// A collaborator reaching this page sees everything else — the routes
	// behind those forms answer 403 either way, so this only keeps the page
	// from offering buttons that can't work.
	IsOwner bool
	// OwnerEmail + Collaborators back the sharing card. OwnerEmail is shown
	// to collaborators as "shared with you by"; the list is owner-only.
	OwnerEmail    string
	Collaborators []string
	// MaxCollaborators hides the add form once the list is full, rather than
	// letting the submit fail the length check server-side.
	MaxCollaborators int
	// Functions names the site's server-side handlers, each linking to its
	// editor. This is their only direct entry point outside the raw file
	// list — the canvas has nothing to point at for a backend handler.
	Functions []string
}

// urlPattern matches bare http/https URLs anywhere in setup-notes text. Kept
// liberal (no scheme other than http(s); no IDN niceties) because the input is
// authored by template maintainers, not untrusted users.
var urlPattern = regexp.MustCompile(`https?://[^\s<>"')]+`)

// renderSetupNotes converts plain-text setup notes into a small bundle of
// <p>...</p> blocks with bare URLs auto-linked. Blank lines split paragraphs;
// single newlines within a paragraph become <br>. Everything else is
// HTML-escaped. Returns "" when there's nothing to render so the caller can
// branch on truthiness in the template.
func renderSetupNotes(notes string) template.HTML {
	notes = strings.TrimSpace(notes)
	if notes == "" {
		return ""
	}
	var b strings.Builder
	for _, para := range strings.Split(notes, "\n\n") {
		para = strings.TrimSpace(para)
		if para == "" {
			continue
		}
		b.WriteString("<p>")
		for i, line := range strings.Split(para, "\n") {
			if i > 0 {
				b.WriteString("<br>")
			}
			cursor := 0
			for _, match := range urlPattern.FindAllStringIndex(line, -1) {
				b.WriteString(template.HTMLEscapeString(line[cursor:match[0]]))
				url := line[match[0]:match[1]]
				b.WriteString(`<a href="`)
				b.WriteString(template.HTMLEscapeString(url))
				b.WriteString(`" target="_blank" rel="noopener" class="link link-primary">`)
				b.WriteString(template.HTMLEscapeString(url))
				b.WriteString(`</a>`)
				cursor = match[1]
			}
			b.WriteString(template.HTMLEscapeString(line[cursor:]))
		}
		b.WriteString("</p>")
	}
	// Every interpolated rune above went through template.HTMLEscapeString;
	// the surrounding tags are literals. template.HTML is safe here.
	return template.HTML(b.String()) //nolint:gosec // G203: see comment.
}

// siteChrome builds the per-site nav chrome (breadcrumb name, slug, live
// URL) shared by every tab of one site. Kept here rather than duplicated per
// handler so the breadcrumb can't say one thing on Settings and another on
// Inbox.
func (s *Server) siteChrome(c *echo.Context, slug, title, active string) Chrome {
	siteName := title
	if siteName == "" {
		siteName = slug
	}

	_, mailOn := s.registry.mailTTL(slug)
	return Chrome{
		Slug:     slug,
		SiteName: siteName,
		SiteURL:  s.siteURL(c, slug, "/"),
		Active:   active,
		MailTab:  s.mail != nil && mailOn,

		MailAvailable: s.mail != nil,
	}
}

// manageHandler renders the Settings tab: how the site behaves, where it
// can be reached, and the destructive actions. Visitor-submitted data lives on the Inbox tab instead — mixing an
// inbox into a settings page meant the owner scrolled a submissions table to
// reach a toggle, and read "delete this app permanently" on the way.
func (s *sitesController) manageHandler(c *echo.Context) error {
	slug, err := slugParam(c)
	if err != nil {
		return err
	}

	ctx := c.Request().Context()
	meta := s.build.ReadMeta(ctx, slug)
	base := templates.Get(meta.Template)
	byTmpl := base != nil && base.EnablesFunctions
	tmpl := build.EffectiveTemplate(meta)

	var tmplLabel string
	var setupNotes template.HTML
	if base != nil {
		tmplLabel = base.Label
		setupNotes = renderSetupNotes(base.SetupNotes)
	}

	// Same predicate the requireSlugOwner gate enforces — deriving it from the
	// sidecar here instead would let the page and the gate disagree.
	isOwner := s.isOwner(slug, userFromContext(c))

	// A listing failure hides the functions rows rather than failing the page:
	// they're one entry point among several, and Settings must still render
	// its toggles and danger zone.
	var functions []string
	all, err := s.store.List(ctx, slug)
	if err != nil {
		slog.Warn("manage.list_files", "slug", slug, "err", err)
	} else {
		functions = collectFunctionNames(all)
	}

	return s.render(c, "manage", manageData{
		Chrome:           s.siteChrome(c, slug, meta.Title, "manage"),
		Title:            meta.Title,
		Domains:          strings.Join(append(slices.Clone(meta.Domains), meta.PendingDomains...), "\n"),
		PendingDomains:   s.pendingDomainViews(slug, meta),
		FunctionsEnabled: tmpl != nil && tmpl.EnablesFunctions,
		FunctionsByTmpl:  byTmpl,
		PublicAPIEnabled: meta.EnablesPublicAPI,
		Private:          meta.Private,
		Isolated:         meta.CrossOriginIsolated,
		Flash:            flashNotice(c),
		TemplateLabel:    tmplLabel,
		SetupNotes:       setupNotes,
		DNSCNAMETarget:   s.cnameTarget(slug),
		MailEnabled:      meta.MailEnabled,
		MailTTLHours:     int(meta.MailTTL().Hours()),
		MailTTLs:         mailTTLChoices,
		MailAddresses:    s.mailAddresses(slug, meta),
		MXHost:           s.mailHost,
		IsOwner:          isOwner,
		OwnerEmail:       meta.OwnerID,
		Collaborators:    meta.Collaborators,
		MaxCollaborators: maxCollaborators,
		Functions:        functions,
	})
}

// inboxHandler renders the Inbox tab: everything visitors sent this site.
// Form submissions and the photo-wall moderation queue are the same job
// ("something arrived, deal with it"), so they share one destination.
func (s *sitesController) inboxHandler(c *echo.Context) error {
	slug, err := slugParam(c)
	if err != nil {
		return err
	}

	ctx := c.Request().Context()
	meta := s.build.ReadMeta(ctx, slug)
	base := templates.Get(meta.Template)
	tmpl := build.EffectiveTemplate(meta)

	cols, rows, err := s.collectSubmissions(ctx, slug)
	if err != nil {
		return httpErr(http.StatusInternalServerError, "load submissions", err)
	}
	total := len(rows)
	// Slice cap is bounded by the if: total = len(rows), so
	// total > manageSubmissionLimit implies len(rows) > manageSubmissionLimit
	// and rows can't be nil at that point.
	if total > manageSubmissionLimit {
		rows = rows[:manageSubmissionLimit] //nolint:nilaway // see comment.
	}

	// Event-photo-wall summary. base==nil falls back to no wall; the counts come
	// from the same state blob as submissions, tallied once.
	photoWall := base != nil && base.EnablesPhotoWall
	pendingPhotos, approvedPhotos := 0, 0
	if photoWall {
		pending, approved := s.photoCounts(ctx, slug)
		pendingPhotos, approvedPhotos = len(pending), approved
	}

	chrome := s.siteChrome(c, slug, meta.Title, "inbox")
	var messages []mailstore.Message
	var inboxes []string
	filter := ""
	if chrome.MailTab {
		// A mail failure costs the mail section, not the form entries above it.
		all, err := s.mail.List(ctx, slug, "", mailListLimit)
		if err != nil {
			slog.Warn("inbox.list_mail", "slug", slug, "err", err)
		}
		seen := map[string]bool{}
		for _, m := range all {
			if !seen[m.Inbox] {
				seen[m.Inbox] = true
				inboxes = append(inboxes, m.Inbox)
			}
		}
		messages = all
		if want, ok := mailstore.NormalizeInbox(c.QueryParam("address")); ok {
			filter = want
			messages = nil
			for _, m := range all {
				if m.Inbox == want {
					messages = append(messages, m)
				}
			}
		}
	}

	return s.render(c, "inbox", inboxData{
		Chrome:         chrome,
		MailMessages:   messages,
		MailInboxes:    inboxes,
		MailFilter:     filter,
		MailAddress:    s.mailAddresses(slug, meta)[0],
		Columns:        cols,
		Rows:           rows,
		TotalRows:      total,
		MoreCount:      total - len(rows),
		CSVURL:         "/data/" + slug + "?format=csv",
		JSONURL:        "/data/" + slug + "?format=json",
		Flash:          flashNotice(c),
		FormsEnabled:   tmpl != nil && tmpl.EnablesFunctions,
		PhotoWall:      photoWall,
		PendingPhotos:  pendingPhotos,
		ApprovedPhotos: approvedPhotos,
		PhotoQueueURL:  "/photos/" + slug,
	})
}

type pendingDomainView struct {
	Host        string
	Record      dnsRecord
	CNAMEProves bool
}

func (s *Server) pendingDomainViews(slug string, meta build.SiteMeta) []pendingDomainView {
	out := make([]pendingDomainView, 0, len(meta.PendingDomains))
	for _, h := range meta.PendingDomains {
		host := canonicalHost(h)
		out = append(out, pendingDomainView{Host: h, Record: s.verifyRecord(slug, meta.OwnerID, host), CNAMEProves: s.cnameProvesFor(host)})
	}
	return out
}

// mailAddresses lists the catch-all address at each of the site's hosts, the
// platform subdomain first.
func (s *Server) mailAddresses(slug string, meta build.SiteMeta) []string {
	addrs := make([]string, 0, 1+len(meta.Domains))
	addrs = append(addrs, "anything@"+slug+"."+s.domain)
	for _, d := range meta.Domains {
		addrs = append(addrs, "anything@"+d)
	}
	return addrs
}
