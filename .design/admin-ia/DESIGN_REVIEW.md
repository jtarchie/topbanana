# Design Review: Admin UI information architecture

Reviewed against: no `DESIGN_BRIEF.md`; the rationale comments in the templates were treated as the brief.
Date: 2026-12-09
Scope: `/apps`, `/workspace/:slug`, `/inbox/:slug`, `/mail/:slug`, `/manage/:slug` and the pages hanging off them.

## Screenshots Captured

None. No browser tool was connected in this session (the chrome-devtools MCP was not available), and prod sits behind a passkey. Everything below is from templates, handlers, and MCP reads of `abide-and-notarize`.

Not assessed for that reason: responsive behaviour, contrast, dark mode, typography rendering, tab/content edge alignment as actually painted.

## Summary

The three reported problems share one cause: per-site navigation is declared three times (`site_subnav`, the canvas `⋯` menu, the `/apps` row menu) and the `Chrome` struct that feeds it is hand-built in six handlers instead of going through `siteChrome`. The copies have drifted: Mail is missing from two of the three, and four pages highlight the wrong tab or none. Separately, `/apps` is a launcher rather than a dashboard: it reports one number per site (total entries) and nothing that is waiting on the owner.

## Must Fix

1. **Site nav has three definitions that disagree.**
   - `layout.html:170` `site_subnav`: Edit, Inbox, Mail (conditional), Settings, View site.
   - `canvas.html:108` tools menu: Inbox, Settings. No Mail.
   - `apps.html:97` row menu: Edit, Inbox, Settings. No Mail.
   _Fix: one partial (`site_nav_items`) rendered as tabs in the sub-nav and as menu items in the other two._

2. **`Chrome` is hand-built in six places, so `MailTab` is dropped and `Active` is wrong.** Only `manage`, `inbox`, and `mail` use `siteChrome` (`manage.go:159`). The rest:

   | Page | File | `Active` | Result |
   | --- | --- | --- | --- |
   | Canvas | `canvas.go:234` | `workspace` | No `MailTab`, so Mail can never be offered |
   | Files | `files.go:89` | `files` | No tab highlighted; Mail tab vanishes |
   | Build transcripts (x2) | `debug.go:168,196` | `debug` | Same |
   | Function editor | `api.go:431` | `workspace` | Highlights Edit, but is reached only from Settings |
   | Photo queue | `photowall_admin.go:81` | `manage` | Highlights Settings, while the page says "Back to Inbox" |

   On a mail-enabled site the Mail tab appears and disappears as you move between tabs.
   _Fix: every per-site handler calls `siteChrome`; Files, transcripts, and the function editor use `manage`; the photo queue uses `inbox`._

3. **The editor hides the site's navigation.** `canvas.html:97-107` argues the canvas is full-bleed with no room for the sub-nav, so Inbox and Settings sit under `⋯ > Go to`. The top bar is 48px and its centre slot shows only the hostname at rest. Since the row click on `/apps` lands here, the first screen a user sees for any site is the one with the least wayfinding.
   _Fix: put Edit / Inbox / Mail / Settings in the top bar as compact links at `sm` and up; keep the `⋯` copy for phones. The hostname can go, since "View site" is already there._

4. **`/apps` shows nothing actionable.** Per row: title, description, slug, domain, "Edited", and a total entry count.
   - The count is a lifetime total (`data.go:153`), not what is new. The template comment (`apps.html:62`) concedes there is no read marker.
   - No mail signal at all.
   - No pending-photo count, though that is the one thing documented as "waiting on the owner" (`inbox.html:21`).
   - No Private/Live state, no failed or running build, no custom-domain certificate failure.
   _Fix, cheapest first:_
   - Pending photos: `photoCounts` reads the same state blob `submissionCount` already loads. No extra read.
   - Mail: `registry.mailTTL` is an in-memory lookup, so only mail-enabled sites pay one LIST. Show count plus newest-message time.
   - Replace the total with "latest entry 2h ago". A timestamp is honest without a read marker.
   - Private badge: already in the sidecar the row reads.
   - Sort rows with something waiting to the top.

5. **Row click goes to the editor.** `apps.html:55` links the whole row to `/workspace/:slug`. The brand breadcrumb (`layout.html:50`) does the same. For a live site the common visit is "what came in" or "change a setting", not "prompt the agent".
   _Fix: see Open Decisions. Independent of that, make the badges real links. The comment at `apps.html:66` rules that out because they sit inside the row anchor; make only the title the anchor and the badges become siblings._

## Should Fix

1. **Two inboxes.** "Inbox" (form entries, photos) and "Mail" (caught email) are separate tabs that both answer "what did visitors send me". The Mail page then has its own filter called inbox and its own "Settings" card, colliding with the Settings tab. Mail is also listed again under Settings > Advanced tools (`manage.html:224`), which is the only way a super admin reaches it while it is off.

2. **Settings is a junk drawer.** `manage.html` holds the completeness checklist, link checker, template setup, site settings, Advanced tools (mail, files, functions, transcripts, validate, export), duplicate, collaborators, and irreversible actions. The header comment in `layout.html:172` says the old Manage page was split because it mixed jobs; it is mixed again. The checklist and "Validate site" are health, not settings.

3. **"Validate site" lives in Settings but reports in the editor.** `manage.html:272` posts to `/apps/:slug/lint`, which redirects to the canvas with a flash. The user leaves the page they acted on.

4. **Flash text is caller-controlled on most pages.** `canvas.html:142` treats `?flash=` as a sentinel on purpose. `apps`, `manage`, `inbox`, `mail`, `photo_queue`, `account`, and the admin pages print the query string in a success banner. It is escaped, so this is text spoofing in trusted chrome, not XSS. `manageFlash` (`collaborators.go:274`) carries free text including email addresses, so the fix is a sentinel plus a parameter, not a one-liner.

5. **Tabs are not tabs.** `site_subnav` and `admin_subnav` put `role="tablist"`/`role="tab"` on plain links with no `tabpanel` and no `aria-selected`. In `admin_subnav` the role is on the `<nav>` itself, replacing the landmark. Nothing in the templates sets `aria-current`, so the active page is conveyed by colour alone.
   _Fix: drop the roles, add `aria-current="page"` to the active link (also in `brand`)._

6. **"Your apps" is not your apps for a super admin.** `server.go:612` lists every site on the instance under that heading with no owner shown. `appLink` has no owner field. Only collaborator rows get a badge.

7. **Stale links and names.** `function_edit.html:41` says "back to editor" and links `/edit/:slug` (a redirect), from a page reached via Settings. `Chrome`'s comment (`chrome.go:23`) lists `Active` keys that omit `mail`, `files`, `debug`.

## Could Improve

1. **Content width changes per tab.** Sub-nav is `max-w-6xl`; Settings is `3xl`, Inbox and Mail `4xl`, Files `5xl`, photo queue `2xl`. The tab strip and the page body will not share a left edge. Needs a browser to confirm how bad it looks.
2. **Heading scale.** Files, transcripts, photo queue use `text-2xl sm:text-3xl`; Settings, Inbox, Mail use `text-2xl`.
3. **Page title.** Canvas is "Canvas: {name} · Top Banana"; everything else is "{page} — Top Banana". Inbox/Mail/Settings do not carry the site name in a way that distinguishes tabs across sites.
4. **`abide-and-notarize` reports `enables_functions: false`** while shipping `functions/submit.js` and `_state/data.json` on the `contact-form` template. `submissionCount` gates the badge on the template, so it probably still counts, but confirm the badge appears for this site.

## What Works Well

- `siteChrome` and `adminActive` are the right pattern; the fix is to use them everywhere.
- Owner-only actions are hidden on shared rows instead of rendering a button that 403s.
- The `/apps` fan-out is bounded and already loads the state blob the extra counts need.
- Destructive actions share one heading and one confirm dialog across `/manage` and `/account`.
- The template comments record why each choice was made, which is what made this review possible without a brief.

## Open Decisions

1. **What is a site's home?** Recommend a per-site Overview as the first tab and the row-click target: address, live/private, latest entries, latest mail, checklist, last build. Edit stays one click away as a row button. This also gives the checklist and Validate a home outside Settings.
2. **Fold Mail into Inbox?** Recommend yes: one Inbox tab with Entries / Photos / Mail sections, mail retention moved to Settings. Removes the conditional fourth tab, which is the source of most of the drift above.

## Status (2026-12-09, later the same day)

Implemented: Must Fix 1-5, Should Fix 1, 5, 6, 7, both Open Decisions as recommended. Screenshots were then taken with the repo's headless-Chrome test harness (seeded site with entries and mail) at 375 / 768 / 1024 / 1280 for `/apps`, `/overview`, `/inbox`, `/manage`, `/workspace`; they were scratch files and are not kept here.

Should Fix 4 followed: notices are now signed on redirect and verified on render (`notice.go`). README screenshots were refreshed.

Third pass: `/apps` and Overview now show a failed last change, certificate problems and a build in progress, and rows waiting on the owner sort first. Validate reports on Overview. Site tabs share one width (`max-w-4xl`) and one heading size.

Still open: entry timestamps (submissions carry no reliable time), the transcript viewer and photo queue keep their own widths, and `live-build.png` in the README is still an old capture (needs a real agent run mid-stream).
