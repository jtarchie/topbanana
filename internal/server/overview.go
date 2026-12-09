package server

import (
	"context"
	"log/slog"

	"github.com/labstack/echo/v5"

	"github.com/jtarchie/topbanana/internal/build"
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

	lastEdited, _ := s.lastEditedFor(ctx, slug)

	return s.render(c, "overview", overviewData{
		Chrome:        s.siteChrome(c, slug, meta.Title, "overview"),
		Title:         meta.Title,
		Private:       meta.Private,
		TemplateLabel: tmplLabel,
		Flash:         c.QueryParam("flash"),
		LastEdited:    lastEdited,
		siteActivity:  s.activityFor(ctx, slug, meta),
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
