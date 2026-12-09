package server

import (
	"context"
	"log/slog"

	"github.com/labstack/echo/v5"

	"github.com/jtarchie/topbanana/internal/build"
	"github.com/jtarchie/topbanana/internal/editrec"
	"github.com/jtarchie/topbanana/internal/events"
	"github.com/jtarchie/topbanana/internal/guide"
	"github.com/jtarchie/topbanana/internal/linkcheck"
	"github.com/jtarchie/topbanana/internal/templates"
)

// overviewData backs /overview/:slug, the site's home: what it is, what is
// waiting on the owner, and whether it is healthy. It is where a row on the
// apps list lands, because "what came in" and "is it fine" are the questions
// behind most visits to a site that already exists.
type overviewData struct {
	Chrome
	Title         string
	Private       bool
	TemplateLabel string
	// Flash is a SENTINEL mapped to copy in the template, never echoed.
	Flash      string
	LastEdited string
	siteActivity
	siteHealth
	// PhotoWall and FormsEnabled say which activity rows can ever be non-zero,
	// so a brochure site doesn't list three permanent zeroes.
	PhotoWall    bool
	FormsEnabled bool
	// Guide* back the "Is my site complete?" card, a deterministic per-type
	// content checklist (internal/guide). GuideTotal == 0 hides the card.
	GuideResults  []guide.Result
	GuidePresent  int
	GuideTotal    int
	GuideComplete bool
	// Links* back the "Links to other sites" card; LinksEnabled is false when the server runs no checker.
	LinksEnabled  bool
	LinksTotal    int
	LinksOK       int
	LinksProblems []linkcheck.Result
	LinksStale    bool
}

// siteHealth is what is wrong with a site right now, for the apps list and
// the Overview. Everything in it is something the owner has to act on, which
// is what separates it from siteActivity: a count of entries is news, a
// failed certificate is a site visitors cannot open.
type siteHealth struct {
	// Building is an agent run in flight (this process's tracker; free).
	Building bool
	// RunFailed is the newest recorded change having ended in failure. A later
	// successful run, text edit, or restore is a newer record and clears it.
	RunFailed  bool
	RunMessage string
	// CertProblems lists custom domains whose certificate failed to issue or
	// has expired. Pending (nobody has asked yet) is not a problem.
	CertProblems []certProblem
}

type certProblem struct {
	Host    string
	Expired bool
	// Error is the ACME error verbatim; it names the cause (DNS, CAA, rate limit).
	Error string
}

// NeedsAttention is the predicate behind the apps-list ordering and the
// Overview's "Needs attention" list.
func (h siteHealth) NeedsAttention() bool {
	return h.RunFailed || len(h.CertProblems) > 0
}

// healthFor reads a site's health. newest is the site's latest transcript
// row, which the caller already listed for "Edited …".
//
// ponytail: the run summary is an uncached GET per listed site, and each
// custom domain costs two cache reads. Fine at tens of sites; if /apps gets
// slow for a super admin, write the last run's status into the sidecar at
// Finish and read it from the meta the row already holds.
func (s *Server) healthFor(ctx context.Context, slug string, meta build.SiteMeta, newest *editrec.Listing) siteHealth {
	h := siteHealth{Building: s.buildInFlight(slug)}
	if newest != nil && !h.Building {
		if sum, ok := editrec.ReadSummary(ctx, s.store, newest.Key); ok && sum.Status == events.StatusFailed {
			h.RunFailed = true
			h.RunMessage = sum.FinalMessage
		}
	}
	if s.certs == nil {
		return h
	}
	for _, host := range meta.Domains {
		switch c := s.checkCert(ctx, host); c.Status {
		case certFailed:
			h.CertProblems = append(h.CertProblems, certProblem{Host: host, Error: c.LastError})
		case certExpired:
			h.CertProblems = append(h.CertProblems, certProblem{Host: host, Expired: true, Error: c.LastError})
		}
	}
	return h
}

// siteActivity is what visitors sent a site, counted. The apps list and the
// Overview both render it, so the two can't disagree about what is waiting.
type siteActivity struct {
	// Entries counts the rows the Inbox lists (see submissionCount).
	Entries int
	// PendingPhotos is the photo-wall moderation queue: the one count that is
	// waiting on the owner rather than already recorded.
	PendingPhotos int
	// Mail counts caught messages still within retention, capped at
	// mailListLimit; MailLatest is the newest one's age, "" when there are none.
	Mail       int
	MailLatest string
}

// activityFor tallies a site's activity. Each read is gated on the site being
// able to hold that kind of thing, so a brochure site costs nothing.
func (s *Server) activityFor(ctx context.Context, slug string, meta build.SiteMeta) siteActivity {
	var act siteActivity
	act.Entries, act.PendingPhotos = s.submissionCount(ctx, slug, meta)
	if _, on := s.registry.mailTTL(slug); on && s.mail != nil {
		msgs, err := s.mail.List(ctx, slug, "", mailListLimit)
		if err != nil {
			// Debug for the same reason as submissionCount: once per listed site.
			slog.Debug("activity.mail", "slug", slug, "error", err)
		} else if len(msgs) > 0 {
			act.Mail = len(msgs)
			act.MailLatest = humanizeAge(msgs[0].ReceivedAt)
		}
	}
	return act
}

func (s *sitesController) overviewHandler(c *echo.Context) error {
	slug, err := slugParam(c)
	if err != nil {
		return err
	}

	ctx := c.Request().Context()
	meta := s.build.ReadMeta(ctx, slug)
	base := templates.Get(meta.Template)
	tmpl := build.EffectiveTemplate(meta)

	tmplLabel := ""
	if base != nil {
		tmplLabel = base.Label
	}

	// Deterministic per-type completeness checklist. Pass the base (type)
	// template, not the functions-override EffectiveTemplate — guide items
	// describe the site type, not its runtime capabilities.
	report := guide.Evaluate(ctx, s.store, slug, base)

	// Cache-only so the page never waits on third-party hosts; a stale answer kicks a background re-check, which is how link rot surfaces without a scheduler.
	var links linkcheck.Report
	if s.linkChecker != nil {
		links, err = s.linkChecker.Cached(ctx, slug)
		if err != nil {
			slog.Warn("overview.linkcheck", "slug", slug, "err", err)
		} else if links.Stale {
			s.linkChecker.RefreshAsync(slug)
		}
	}
	var linkProblems []linkcheck.Result
	for _, r := range links.Results {
		if r.Status != linkcheck.StatusOK {
			linkProblems = append(linkProblems, r)
		}
	}

	lastEdited, _, newest := s.lastEditedFor(ctx, slug)

	return s.render(c, "overview", overviewData{
		Chrome:        s.siteChrome(c, slug, meta.Title, "overview"),
		Title:         meta.Title,
		Private:       meta.Private,
		TemplateLabel: tmplLabel,
		Flash:         c.QueryParam("flash"),
		LastEdited:    lastEdited,
		siteActivity:  s.activityFor(ctx, slug, meta),
		siteHealth:    s.healthFor(ctx, slug, meta, newest),
		PhotoWall:     base != nil && base.EnablesPhotoWall,
		FormsEnabled:  tmpl != nil && tmpl.EnablesFunctions,
		GuideResults:  report.Results,
		GuidePresent:  report.Present,
		GuideTotal:    report.Total,
		GuideComplete: report.Complete(),
		LinksEnabled:  s.linkChecker != nil,
		LinksTotal:    len(links.Results),
		LinksOK:       links.Count(linkcheck.StatusOK),
		LinksProblems: linkProblems,
		LinksStale:    links.Stale,
	})
}
