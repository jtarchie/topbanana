package server

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/labstack/echo/v5"

	"github.com/jtarchie/topbanana/internal/build"
	"github.com/jtarchie/topbanana/internal/photowall"
	"github.com/jtarchie/topbanana/internal/state"
)

// dataRow is one submission row in the inline table on /manage/:slug and in
// the CSV export at /data/:slug?format=csv.
type dataRow struct {
	Key    string
	Values []string
}

// dataHandler serves the CSV download for a site's KV submissions. The HTML
// rendering of the same data lives inline on /inbox/:slug; legacy GETs to
// /data/:slug without the format query are redirected there.
func (s *sitesController) dataHandler(c *echo.Context) error {
	slug, err := slugParam(c)
	if err != nil {
		return err
	}

	format := c.QueryParam("format")
	if format != "csv" && format != "json" {
		return c.Redirect(http.StatusFound, "/inbox/"+slug) //nolint:wrapcheck
	}

	cols, rows, err := s.collectSubmissions(c.Request().Context(), slug)
	if err != nil {
		return httpErr(http.StatusInternalServerError, "load state", err)
	}
	if format == "json" {
		return writeSubmissionsJSON(c, slug, cols, rows)
	}
	return writeSubmissionsCSV(c, slug, cols, rows)
}

// collectSubmissions loads the slug's KV snapshot and returns the column list
// and rows ready for rendering. Returns an empty list (not an error) when the
// state backend is unconfigured or the site has no data yet.
func (s *Server) collectSubmissions(ctx context.Context, slug string) ([]string, []dataRow, error) {
	if s.state == nil {
		return nil, nil, nil
	}
	snap, err := s.state.Load(ctx, slug)
	if err != nil {
		return nil, nil, fmt.Errorf("state load: %w", err)
	}

	type entry struct {
		key  string
		data map[string]any
	}
	entries := make([]entry, 0, len(snap.Data))
	fieldSet := map[string]struct{}{}
	for k, v := range snap.Data {
		m, ok := isSubmissionRow(v)
		if !ok {
			continue
		}
		entries = append(entries, entry{key: k, data: m})
		for f := range m {
			fieldSet[f] = struct{}{}
		}
	}
	// Sort newest-first by key. Submission keys are monotonic ids
	// (`submission:NNNN`, `entry:NNNN`), so descending key = newest first. The
	// manage page truncates to the first N, and CSV exports preserve this
	// order so spreadsheet users see recent entries at the top.
	sort.SliceStable(entries, func(i, j int) bool {
		return entries[i].key > entries[j].key
	})

	// Stable column order: alphabetical, with `ts` pinned to the end so the
	// timestamp lives at the right edge of every table.
	cols := make([]string, 0, len(fieldSet))
	hasTs := false
	for f := range fieldSet {
		if f == "ts" {
			hasTs = true
			continue
		}
		cols = append(cols, f)
	}
	sort.Strings(cols)
	if hasTs {
		cols = append(cols, "ts")
	}

	rows := make([]dataRow, 0, len(entries))
	for _, e := range entries {
		values := make([]string, len(cols))
		for i, col := range cols {
			values[i] = formatCell(e.data[col], col)
		}
		rows = append(rows, dataRow{Key: e.key, Values: values})
	}
	return cols, rows, nil
}

// isSubmissionRow is the single definition of "this KV key is a stored row":
// object-valued. Scalars — the `submission_seq` / `order_seq` / `photo_seq`
// counters the site functions increment — are bookkeeping, not rows. The
// inbox table and its exports (collectSubmissions), the delete endpoint
// (deleteSubmissionKey), and the apps-list badge (submissionCount) all key on
// this one predicate, so the three surfaces cannot drift into disagreeing
// about what a submission is.
func isSubmissionRow(v any) (map[string]any, bool) {
	m, ok := v.(map[string]any)
	return m, ok
}

// submissionCount is the at-a-glance "does this site have entries waiting"
// number on the apps list. It counts exactly the rows /inbox/:slug lists —
// same predicate, so the badge and the inbox can never disagree. On a
// photo-wall site that means the `photo:` rows too, which is why the badge
// says "entries" rather than "form entries": the inbox shows them the same
// way.
//
// The read is the site's single state blob, so it is one S3 GET rather than a
// per-entry listing — but it is the whole dataset, not a cheap scalar. There
// is no cheaper object to read: the monotonic counters live inside this same
// blob, so "just read the counter" would cost the identical GET and would
// additionally overcount, since a delete removes the row without rewinding the
// sequence. What does buy the savings is the capability gate below.
//
// Only a site that can write KV can have rows: server functions (the
// EnablesFunctions gate in apiHandler) and the photo wall (EnablesPhotoWall in
// photowallEnabled) are the only writers. Every brochure site — the common
// case on the list — skips the GET entirely. The trade-off is a site whose
// owner collected entries and then switched functions off in settings: its
// badge disappears while the inbox still lists the rows. Losing the badge on a
// site the owner has explicitly turned off beats a round-trip per static site
// on what is now the default landing page.
//
// A load failure is a zero, not an error: a missing badge is a better apps
// page than a 500 because one site's state blob is unreadable. It does mean an
// S3 blip reads as "no entries" rather than "unknown".
//
// The second result is the photo-wall moderation queue, tallied from the same
// blob so the apps list pays one GET for both badges.
func (s *Server) submissionCount(ctx context.Context, slug string, meta build.SiteMeta) (entries, pendingPhotos int) {
	if s.state == nil {
		return 0, 0
	}
	tmpl := build.EffectiveTemplate(meta)
	if tmpl == nil || (!tmpl.EnablesFunctions && !tmpl.EnablesPhotoWall) {
		return 0, 0
	}
	snap, err := s.state.Load(ctx, slug)
	if err != nil {
		// Debug, not Warn: this runs once per listed site, so a flaky backend
		// (or a viewer navigating away, which cancels ctx mid-fan-out) would
		// otherwise emit one warning per app per page load.
		slog.Debug("apps.submission_count", "slug", slug, "error", err)
		return 0, 0
	}
	count := 0
	for _, v := range snap.Data {
		if _, ok := isSubmissionRow(v); ok {
			count++
		}
	}
	return count, len(photowall.Collect(snap.Data, photowall.StatusPending))
}

var (
	errSubmissionNotFound = errors.New("submission not found")
	errNotSubmissionKey   = errors.New("key is not a form submission")
)

// deleteSubmissionKey removes one submission from the slug's KV blob. What
// counts as a submission mirrors the row filter in collectSubmissions — any
// object-valued key — so the delete surface matches exactly what the manage
// table displays, and scalar state (counters like submission_seq) stays out
// of reach. Save is ETag-CAS and visitor-facing functions write submissions
// concurrently, so a conflict reloads and retries like invokeWithCAS.
func (s *Server) deleteSubmissionKey(ctx context.Context, slug, key string) error {
	if s.state == nil {
		return errSubmissionNotFound
	}
	for attempt := 0; attempt <= maxCASRetries; attempt++ {
		snap, err := s.state.Load(ctx, slug)
		if err != nil {
			return fmt.Errorf("state load: %w", err)
		}
		v, ok := snap.Data[key]
		if !ok {
			return errSubmissionNotFound
		}
		_, ok = isSubmissionRow(v)
		if !ok {
			return errNotSubmissionKey
		}
		delete(snap.Data, key)
		err = s.state.Save(ctx, slug, snap)
		if err == nil {
			return nil
		}
		if errors.Is(err, state.ErrConflict) {
			slog.Info("submission.delete_cas_retry", "slug", slug, "key", key, "attempt", attempt+1)
			continue
		}
		return fmt.Errorf("state save: %w", err)
	}
	return state.ErrConflict
}

// deleteSubmissionHandler removes a single row from the submissions table on
// /manage/:slug. Belt-and-suspenders confirmation mirrors deleteFileHandler:
// the form must echo the key back in `confirm` so a stray request that
// bypasses the JS modal still can't delete the wrong entry.
func (s *sitesController) deleteSubmissionHandler(c *echo.Context) error {
	slug, err := slugParam(c)
	if err != nil {
		return err
	}
	key := c.FormValue("key")
	if key == "" {
		return echo.NewHTTPError(http.StatusBadRequest, "missing submission key")
	}
	if c.FormValue("confirm") != key {
		return echo.NewHTTPError(http.StatusBadRequest, "confirmation does not match key")
	}

	err = s.deleteSubmissionKey(c.Request().Context(), slug, key)
	switch {
	case errors.Is(err, errSubmissionNotFound):
		return echo.NewHTTPError(http.StatusNotFound, "submission "+key+" not found")
	case errors.Is(err, errNotSubmissionKey):
		return echo.NewHTTPError(http.StatusBadRequest, key+" is not a form submission")
	case errors.Is(err, state.ErrConflict):
		return echo.NewHTTPError(http.StatusServiceUnavailable, "state contention — retry shortly")
	case err != nil:
		return httpErr(http.StatusInternalServerError, "delete submission", err)
	}

	caller := userFromContext(c)
	email := ""
	if caller != nil {
		email = caller.Email
	}
	slog.Info("submission.delete", "slug", slug, "key", key, "user", email)

	return c.Redirect(http.StatusSeeOther, "/inbox/"+slug+"?flash="+urlEscape("Deleted "+key)+"#submissions-heading") //nolint:wrapcheck
}

// formatCell turns a KV value into a display string. Numeric `ts` is parsed as
// Unix milliseconds and rendered RFC3339; integer-valued floats drop their
// trailing `.0`; everything else falls through to JSON for unambiguous nesting.
func formatCell(v any, col string) string {
	if v == nil {
		return ""
	}
	if col == "ts" {
		ms, ok := asInt64(v)
		if ok {
			return time.UnixMilli(ms).UTC().Format(time.RFC3339)
		}
	}
	switch x := v.(type) {
	case string:
		return x
	case bool:
		return strconv.FormatBool(x)
	case float64:
		if x == float64(int64(x)) {
			return strconv.FormatInt(int64(x), 10)
		}
		return strconv.FormatFloat(x, 'f', -1, 64)
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return fmt.Sprintf("%v", v)
		}
		return string(b)
	}
}

// asInt64 coerces the JSON-decoded numeric forms we might see in snapshot
// data. encoding/json defaults to float64; json.Number arises if a caller ever
// switches the decoder to UseNumber.
func asInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case float64:
		return int64(n), true
	case int64:
		return n, true
	case int:
		return int64(n), true
	case json.Number:
		i, err := n.Int64()
		if err == nil {
			return i, true
		}
	}
	return 0, false
}

func writeSubmissionsCSV(c *echo.Context, slug string, cols []string, rows []dataRow) error {
	resp := c.Response()
	resp.Header().Set("Content-Type", "text/csv; charset=utf-8")
	resp.Header().Set("Content-Disposition", `attachment; filename="`+slug+`-submissions.csv"`)
	resp.WriteHeader(http.StatusOK)

	w := csv.NewWriter(resp)
	header := csvSafe(append([]string{"key"}, cols...))
	err := w.Write(header)
	if err != nil {
		return fmt.Errorf("write csv header: %w", err)
	}
	for _, row := range rows {
		record := csvSafe(append([]string{row.Key}, row.Values...))
		err = w.Write(record)
		if err != nil {
			return fmt.Errorf("write csv row: %w", err)
		}
	}
	w.Flush()
	err = w.Error()
	if err != nil {
		return fmt.Errorf("flush csv: %w", err)
	}
	return nil
}

// csvSafe quotes cells a spreadsheet would run as a formula (OWASP CSV injection); every cell, field names included, is visitor-supplied.
func csvSafe(cells []string) []string {
	for i, v := range cells {
		if v != "" && strings.ContainsRune("=+-@\t\r", rune(v[0])) {
			cells[i] = "'" + v
		}
	}
	return cells
}

// writeSubmissionsJSON streams the same rows as the CSV export as a JSON
// array, each entry an object keyed by column name plus a "key" field for
// the submission id. Values are the same display strings the CSV uses —
// preserves column ordering across both formats so users can swap exporters
// without their downstream scripts noticing.
func writeSubmissionsJSON(c *echo.Context, slug string, cols []string, rows []dataRow) error {
	resp := c.Response()
	resp.Header().Set("Content-Type", "application/json; charset=utf-8")
	resp.Header().Set("Content-Disposition", `attachment; filename="`+slug+`-submissions.json"`)
	resp.WriteHeader(http.StatusOK)

	out := make([]map[string]string, 0, len(rows))
	for _, row := range rows {
		obj := make(map[string]string, len(cols)+1)
		obj["key"] = row.Key
		for i, col := range cols {
			if i >= len(row.Values) {
				break
			}
			obj[col] = row.Values[i]
		}
		out = append(out, obj)
	}

	enc := json.NewEncoder(resp)
	enc.SetIndent("", "  ")
	err := enc.Encode(out)
	if err != nil {
		return fmt.Errorf("write json: %w", err)
	}
	return nil
}
